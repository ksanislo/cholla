package registry

import (
	"context"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// AliasResolver resolves model aliases to actual model names and their endpoints.
// It sits between the handler and the model registry to transparently expand aliases
// into the concrete model names that backends recognise.
type AliasResolver struct {
	// aliases maps a virtual model name to a list of actual model names
	aliases   map[string][]string
	nameIndex map[string]string
	// yielding are aliases that nobody has written, which mean nothing while isModel says that
	// a model has the name.
	yielding map[string]struct{}
	isModel  func(name string) bool
	// derive gives names that are not in aliases a meaning. They yield like those in yielding.
	derive func(name string) (canonical string, models []string)
	logger logger.StyledLogger
}

// Derive has derive say what a name stands for that is no alias, with an empty canonical name for
// nothing. It is for before the first use of r.
func (r *AliasResolver) Derive(derive func(name string) (canonical string, models []string)) {
	if r != nil {
		r.derive = derive
	}
}

// YieldTo has the aliases in names give way to models of the same name. It is for before the first
// use of r.
func (r *AliasResolver) YieldTo(isModel func(name string) bool, names map[string]struct{}) {
	if r != nil {
		r.isModel, r.yielding = isModel, names
	}
}

// NewAliasResolver creates a new AliasResolver from the configured alias map.
// Returns nil if no aliases are configured, allowing callers to skip alias logic entirely.
func NewAliasResolver(aliases map[string][]string, logger logger.StyledLogger) *AliasResolver {
	if len(aliases) == 0 {
		return nil
	}

	return &AliasResolver{
		aliases: aliases,
		logger:  logger,
	}
}

// NewAliasResolverWithUnification also matches alias names without regard to case
// when model unification is enabled. Exact names retain their configured targets.
func NewAliasResolverWithUnification(aliases map[string][]string, logger logger.StyledLogger, enabled bool) *AliasResolver {
	r := NewAliasResolver(aliases, logger)
	if r == nil || !enabled {
		return r
	}
	r.nameIndex = make(map[string]string, len(aliases))
	for name := range aliases {
		key := strings.ToLower(name)
		if _, exists := r.nameIndex[key]; exists {
			// A non-exact spelling must not choose between different aliases.
			r.nameIndex[key] = ""
		} else {
			r.nameIndex[key] = name
		}
	}
	return r
}

// PreserveModelNameCase keeps the inspector from collapsing distinct configured
// aliases before lookup. Ambiguous spellings must reach lookup unchanged too.
func (r *AliasResolver) PreserveModelNameCase(name string) bool {
	_, exists := r.nameIndex[strings.ToLower(name)]
	return exists
}

// CanonicalAliasName returns the configured spelling of an unambiguous alias.
func (r *AliasResolver) CanonicalAliasName(name string) (string, bool) {
	canonical, _, ok := r.resolve(name)
	return canonical, ok
}

// ListedAliasName is CanonicalAliasName without the names that Derive gives a meaning.
func (r *AliasResolver) ListedAliasName(name string) (string, bool) {
	original := name
	if _, exists := r.aliases[name]; !exists {
		original = r.nameIndex[strings.ToLower(name)]
	}
	if _, yields := r.yielding[original]; original == "" || yields && r.isModel(name) {
		return "", false
	}
	return original, true
}

// resolve is the one place that says what name stands for, so lookup and endpoint resolution agree.
func (r *AliasResolver) resolve(name string) (canonical string, models []string, ok bool) {
	if canonical, ok = r.ListedAliasName(name); ok {
		return canonical, r.aliases[canonical], true
	}
	_, listed := r.aliases[name]
	if r.derive == nil || listed || r.PreserveModelNameCase(name) {
		return "", nil, false // one that yields, or is ambiguous
	}
	canonical, models = r.derive(name)
	if canonical == "" || r.isModel != nil && r.isModel(name) {
		return "", nil, false
	}
	return canonical, models, true
}

// aliasModels returns what the alias called name stands for.
func (r *AliasResolver) aliasModels(name string) ([]string, bool) {
	_, models, ok := r.resolve(name)
	return models, ok
}

// IsAlias returns true if the given model name resolves to a configured alias.
func (r *AliasResolver) IsAlias(modelName string) bool {
	_, ok := r.aliasModels(modelName)
	return ok
}

// GetActualModels returns the list of actual model names for an alias.
// Returns nil if the model name is not an alias.
func (r *AliasResolver) GetActualModels(aliasName string) []string {
	models, _ := r.aliasModels(aliasName)
	return models
}

// EndpointModelMapping maps an endpoint URL to the actual model name it should receive
type EndpointModelMapping struct {
	EndpointURL string
	ModelName   string
}

// ResolveEndpoints maps each endpoint serving any of the alias's models to the first
// listed one it has. ResolveCandidates keeps the rest of them.
func (r *AliasResolver) ResolveEndpoints(
	ctx context.Context,
	aliasName string,
	registry domain.ModelRegistry,
) (map[string]string, error) {
	candidates := r.ResolveCandidates(ctx, aliasName, registry)
	if candidates == nil {
		return nil, nil
	}
	endpointToModel := make(map[string]string, len(candidates))
	for endpointURL, models := range candidates {
		endpointToModel[endpointURL] = models[0]
	}
	return endpointToModel, nil
}

// ResolveCandidates maps each endpoint serving any of the alias's models to all of those
// it has, in the order the alias lists them. Returns nil if aliasName is not an alias.
func (r *AliasResolver) ResolveCandidates(
	ctx context.Context,
	aliasName string,
	registry domain.ModelRegistry,
) map[string][]string {
	actualModels := r.GetActualModels(aliasName)
	if len(actualModels) == 0 {
		return nil
	}
	candidates := ModelCandidates(ctx, actualModels, registry, r.logger)
	if len(candidates) > 0 {
		r.logger.Debug("Resolved model alias to endpoints",
			"alias", aliasName,
			"actual_models", actualModels,
			"endpoint_count", len(candidates))
	}
	return candidates
}

// ModelCandidates maps each endpoint serving any of models to those it has, keeping
// their order. An endpoint with none of them is absent.
func ModelCandidates(
	ctx context.Context,
	models []string,
	registry domain.ModelRegistry,
	logger logger.StyledLogger,
) map[string][]string {
	candidates := make(map[string][]string)
	for _, modelName := range models {
		endpoints, err := registry.GetEndpointsForModel(ctx, modelName)
		if err != nil {
			logger.Debug("Failed to get endpoints for candidate model",
				"model", modelName,
				"error", err)
			continue
		}
		for _, endpointURL := range endpoints {
			if !slices.Contains(candidates[endpointURL], modelName) {
				candidates[endpointURL] = append(candidates[endpointURL], modelName)
			}
		}
	}
	return candidates
}
