package domain

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// SetKeptAway records the listed models that the endpoint's model_filter keeps from requests.
func (a *Availability) SetKeptAway(models []*ModelInfo) {
	if a != nil {
		a.keptAway.Store(&models)
	}
}

// KeptAway returns the models that the backend has and that requests may not use there.
func (a *Availability) KeptAway() []*ModelInfo {
	if a == nil {
		return nil
	}
	if models := a.keptAway.Load(); models != nil {
		return *models
	}
	return nil
}

// SetLeftOut records what a peer lists under names that mean something else here, so that it
// is not asked for them.
func (a *Availability) SetLeftOut(models []*ModelInfo) {
	if a != nil {
		a.leftOut.Store(&models)
	}
}

// LeftOut returns what SetLeftOut was last given.
func (a *Availability) LeftOut() []*ModelInfo {
	if a == nil {
		return nil
	}
	if models := a.leftOut.Load(); models != nil {
		return *models
	}
	return nil
}

// SetTaskNames records which of the names that a peer lists stand for a task or a class of
// models, and are no models themselves.
func (a *Availability) SetTaskNames(names []string) {
	if a == nil {
		return
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[strings.ToLower(name)] = struct{}{}
	}
	a.taskNames.Store(&set)
}

// IsTaskName reports whether a peer lists name without it being a model.
func (a *Availability) IsTaskName(name string) bool {
	if a == nil {
		return false
	}
	set := a.taskNames.Load()
	if set == nil {
		return false
	}
	_, ok := (*set)[strings.ToLower(name)]
	return ok
}

// ModelNames knows a backend's models by all of their names. It is made once for many
// questions, since each answer would otherwise take a look at every alias.
type ModelNames struct {
	own     map[string]string   // by alias or lower-cased model name
	aliases map[string][]string // by model, all in lower case
}

// ModelNames returns the names that the backend has for its models now.
func (a *Availability) ModelNames() ModelNames {
	var names ModelNames
	if a == nil {
		return names
	}
	known := a.aliases.Load()
	models := a.installedModels()
	if (known == nil || len(*known) == 0) && len(models) == 0 {
		return names
	}
	spelling := make(map[string]string, len(models))
	for _, model := range models {
		spelling[strings.ToLower(model.Name)] = model.Name
	}
	size := len(spelling)
	if known != nil {
		size += len(*known)
	}
	// A model's own name stands in the map too, under the lower case it is looked up by, so
	// that a request under another case finds the spelling the backend lists for it.
	names.own = make(map[string]string, size)
	maps.Copy(names.own, spelling)
	if known != nil && len(*known) > 0 {
		names.aliases = make(map[string][]string, len(*known))
		for alias, model := range *known {
			names.own[alias] = cmp.Or(spelling[model], model)
			names.aliases[model] = append(names.aliases[model], alias)
		}
	}
	for _, aliases := range names.aliases {
		slices.Sort(aliases)
	}
	return names
}

// Of returns the backend's own name for the model that name is another name for, which is
// mostly name itself.
func (n ModelNames) Of(name string) string {
	return cmp.Or(n.own[strings.ToLower(name)], name)
}

// AliasesOf returns the other names, in lower case, that the backend takes for model.
func (n ModelNames) AliasesOf(model string) []string {
	return n.aliases[strings.ToLower(model)]
}

// ModelRoom is what is known of the places for one model on one endpoint.
type ModelRoom struct {
	// Loaded is whether a peer has it loaded somewhere. It is nil for other endpoints, and
	// for a peer that does not say.
	Loaded *bool
	// Free is how many requests it could take now where it is loaded, nil if there is no
	// limit or it is not known.
	Free *int64
}
