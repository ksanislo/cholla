package config

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// What to do when no healthy endpoint serves a model at or above the requested tier.
const (
	QualityDegradeMarker   = "marker"
	QualityDegradeReject   = "reject"
	QualityDegradeFallback = "fallback"
)

// QualityClassPrefix marks a request for any model of at least the tier that follows,
// as in "min:agent".
const QualityClassPrefix = "min:"

// QualityTier is one level of the model ranking.
type QualityTier struct {
	Name string `yaml:"name"`
	// Models are the names backends list, most preferred first.
	Models []string `yaml:"models"`
}

// QualityConfig controls requests that ask for a minimum tier instead of a model.
type QualityConfig struct {
	// Degrade is marker, reject or fallback. Empty means marker.
	Degrade string `yaml:"degrade"`
	// FallbackModel is the alias or model that answers when Degrade is fallback.
	FallbackModel string `yaml:"fallback_model"`
	// DowngradeAfter lets a request replace a better model than it needs with the one it
	// names, once nothing has needed the better one for this long. 0 never does.
	DowngradeAfter time.Duration `yaml:"downgrade_after,omitempty"`
	// RecentNeed is how far back a host looks for what a request needed when its better model
	// has to make room: the model that would do for the best of those takes its place. 0 is the
	// default model alone.
	RecentNeed time.Duration `yaml:"recent_need,omitempty"`
}

// ValidateQuality checks the model ranking. Tier names match without regard to case,
// and a model has one rank, so anything ambiguous is an error rather than a guess.
func (c *Config) ValidateQuality() error {
	if err := c.Quality.validate(); err != nil {
		return err
	}

	tiers := make(map[string]struct{}, len(c.QualityTiers))
	models := make(map[string]string)
	for i, tier := range c.QualityTiers {
		if tier.Name == "" || strings.TrimSpace(tier.Name) != tier.Name {
			return fmt.Errorf("quality_tiers[%d]: name %q must not be empty or have surrounding whitespace", i, tier.Name)
		}
		key := strings.ToLower(tier.Name)
		if _, dup := tiers[key]; dup {
			return fmt.Errorf("quality_tiers: duplicate tier name %q", tier.Name)
		}
		tiers[key] = struct{}{}

		if len(tier.Models) == 0 {
			return fmt.Errorf("quality_tiers: tier %q lists no models", tier.Name)
		}
		for _, model := range tier.Models {
			if strings.TrimSpace(model) == "" {
				return fmt.Errorf("quality_tiers: tier %q has an empty model name", tier.Name)
			}
			modelKey := QualityModelKey(model)
			if other, dup := models[modelKey]; dup {
				return fmt.Errorf("quality_tiers: model %q is listed twice (tiers %q and %q)", model, other, tier.Name)
			}
			models[modelKey] = tier.Name
		}
	}
	if err := c.loadRanking(); err != nil {
		return err
	}
	c.warnQualityClashes(models)
	return nil
}

func (q QualityConfig) validate() error {
	switch q.Degrade {
	case "", QualityDegradeMarker, QualityDegradeReject:
	case QualityDegradeFallback:
		if strings.TrimSpace(q.FallbackModel) == "" {
			return errors.New("quality.fallback_model is required when quality.degrade is \"fallback\"")
		}
		if _, isClass := CutQualityClass(q.FallbackModel); isClass {
			return fmt.Errorf("quality.fallback_model must be an alias or model, not the class %q", q.FallbackModel)
		}
	default:
		return fmt.Errorf("quality.degrade must be %q, %q or %q, got %q",
			QualityDegradeMarker, QualityDegradeReject, QualityDegradeFallback, q.Degrade)
	}
	switch {
	case q.RecentNeed < 0:
		return fmt.Errorf("quality.recent_need must be >= 0, got %v", q.RecentNeed)
	case q.DowngradeAfter > 0 && q.RecentNeed > q.DowngradeAfter:
		// The model would have gone before anything could have been needed again.
		return fmt.Errorf("quality.recent_need %v is longer than quality.downgrade_after %v; a need older than that has gone by the time the model makes room",
			q.RecentNeed, q.DowngradeAfter)
	}
	return nil
}

// warnQualityClashes points out names that work but probably not as intended.
func (c *Config) warnQualityClashes(models map[string]string) {
	for _, tier := range c.QualityTiers {
		if _, isModel := models[QualityModelKey(tier.Name)]; isModel {
			slog.Warn("Quality tier has the name of a ranked model; requests for that name get the model, not the tier", "tier", tier.Name)
		}
		if _, isAlias := c.ModelAliases[tier.Name]; isAlias {
			slog.Warn("Quality tier has the name of a model alias; requests for that name get the alias, not the tier", "tier", tier.Name)
		}
		for _, model := range tier.Models {
			if c.onlyAlias(model) {
				slog.Warn("Quality tier lists a model alias; list the model names the backends report instead", "tier", tier.Name, "alias", model)
			}
		}
	}
	if len(c.QualityTiers) == 0 {
		return
	}
	for alias := range c.ModelAliases {
		if _, isClass := CutQualityClass(alias); isClass {
			slog.Warn("Model alias is unreachable because names starting with \"min:\" ask for a quality tier", "alias", alias)
		}
	}
}

// onlyAlias reports whether name is an alias that is not also the name of a model, as it is if
// it lists itself.
func (c *Config) onlyAlias(name string) bool {
	members, isAlias := c.ModelAliases[name]
	return isAlias && !slices.ContainsFunc(members, func(member string) bool { return strings.EqualFold(member, name) })
}

// CutQualityClass splits "min:<tier>" and reports whether model has that form.
func CutQualityClass(model string) (tier string, ok bool) {
	n := len(QualityClassPrefix)
	if len(model) < n || !strings.EqualFold(model[:n], QualityClassPrefix) {
		return "", false
	}
	return model[n:], true
}

// QualityModelKey is the form model names are compared in when ranking them: request
// names are lowercased before routing, and Ollama treats "foo" and "foo:latest" alike.
func QualityModelKey(model string) string {
	return strings.TrimSuffix(strings.ToLower(model), ":latest")
}
