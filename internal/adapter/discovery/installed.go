package discovery

import (
	"encoding/json"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/domain"
)

// installedQuery asks a Saguaro for all the models it could load. An older one ignores it.
const installedQuery = "installed"

// askInstalled adds the question to the URL of a Saguaro's model list.
func askInstalled(endpoint *domain.Endpoint, listURL string) string {
	if endpoint.LoadedModelsFormat != domain.LoadedModelsSaguaro {
		return listURL
	}
	parsed, err := url.Parse(listURL)
	if err != nil {
		return listURL
	}
	query := parsed.Query()
	query.Set(installedQuery, "1")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// learnInstalled keeps what a Saguaro's list says about its models. One without any "loaded"
// comes from an older version, which lists only what it runs.
//
// It returns models with the names that the list has inside other entries.
func learnInstalled(endpoint *domain.Endpoint, models []*domain.ModelInfo, body []byte, clock hostClock) []*domain.ModelInfo {
	if endpoint.LoadedModelsFormat != domain.LoadedModelsSaguaro {
		return models
	}
	installed := parseInstalled(body, clock)
	endpoint.Availability.SetInstalled(installed)
	return withAliases(namesOfModels(models, body), installed)
}

// standsForAny reports whether a Saguaro means no certain model by an alias, but whatever it has
// loaded. Listed here such a name would hide what it means at this Olla, and ask for no model.
func standsForAny(alias string) bool {
	return strings.Contains(alias, "*") || strings.EqualFold(alias, "default")
}

// namesOfModels leaves out those of models whose entries in the list are such aliases.
func namesOfModels(models []*domain.ModelInfo, body []byte) []*domain.ModelInfo {
	var listing struct {
		Data []struct {
			ID      string `json:"id"`
			AliasOf string `json:"alias_of"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &listing) != nil {
		return models
	}
	extra := make(map[string]struct{})
	for _, entry := range listing.Data {
		if entry.AliasOf != "" && entry.AliasOf != entry.ID && standsForAny(entry.ID) {
			extra[entry.ID] = struct{}{}
		}
	}
	return slices.DeleteFunc(slices.Clone(models), func(model *domain.ModelInfo) bool { _, ok := extra[model.Name]; return ok })
}

// keepWhileAway returns models with those of last that they lack, if endpoint is a Saguaro that
// does not list what it has installed. One before 1.4.5 lists nothing while its engine starts,
// but still has the models. Any other list is believed, also from one that is unloaded or held:
// it answers a name that it does not have with whatever model it has.
func keepWhileAway(endpoint *domain.Endpoint, last, models []*domain.ModelInfo) []*domain.ModelInfo {
	if endpoint.LoadedModelsFormat != domain.LoadedModelsSaguaro || endpoint.Availability.ListsInstalled() {
		return models
	}
	report := endpoint.Availability.Report()
	if len(models) > 0 && (report == nil || report.Paused != saguaroLoading) {
		return models
	}
	kept := slices.Clone(models)
	for _, model := range last {
		if !slices.ContainsFunc(models, func(m *domain.ModelInfo) bool { return strings.EqualFold(m.Name, model.Name) }) {
			kept = append(kept, model)
		}
	}
	if len(kept) == 0 && report != nil && report.Runs != "" {
		// It was loading already when Olla first asked.
		kept = append(kept, &domain.ModelInfo{Name: report.Runs, LastSeen: time.Now()})
	}
	return kept
}

// paramCount is a number of parameters, sent as a count or as text such as "35B". Anything
// else counts as not sent, since a label must not cost the rest of the answer.
type paramCount string

func (p *paramCount) UnmarshalJSON(data []byte) error {
	value := gjson.ParseBytes(data)
	if value.Type == gjson.String {
		*p = paramCount(strings.TrimSpace(value.Str))
		return nil
	}
	count := value.Num // 0 for anything but a number
	if count < 1 {
		return nil
	}
	for _, unit := range []struct {
		name string
		size float64
	}{{"B", 1e9}, {"M", 1e6}} {
		if count >= unit.size {
			*p = paramCount(strconv.FormatFloat(math.Round(count/unit.size*10)/10, 'f', -1, 64) + unit.name)
			return nil
		}
	}
	*p = paramCount(strconv.FormatFloat(count, 'f', 0, 64))
	return nil
}

func parseInstalled(body []byte, clock hostClock) []domain.InstalledModel {
	var listing struct {
		Data []struct {
			reportedTraits
			Loaded  *bool              `json:"loaded"`
			ID      string             `json:"id"`
			Aliases optional[[]string] `json:"aliases"`
			LoadS   float64            `json:"load_s"`
			Length  int64              `json:"context_length"`
			Advised int64              `json:"context_advised"`
			Slots   int64              `json:"slots"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &listing) != nil {
		return nil
	}
	var models []domain.InstalledModel
	for i := range listing.Data {
		entry := &listing.Data[i]
		if entry.Loaded == nil || entry.ID == "" {
			continue
		}
		model := domain.InstalledModel{
			ModelTraits: entry.traits(), Name: entry.ID, Loaded: *entry.Loaded,
			Context: max(0, entry.Advised), Slots: max(0, entry.Slots), LoadTime: reportedDuration(entry.LoadS),
		}
		model.Error = entry.loadError(clock)
		for _, alias := range entry.Aliases.or(nil) {
			if alias != "" && !standsForAny(alias) && len(model.Aliases) < maxReportedNames {
				model.Aliases = append(model.Aliases, alias)
			}
		}
		if model.Context == 0 {
			model.Context, model.Untried = max(0, entry.Length), true
		}
		models = append(models, model)
	}
	return models
}
