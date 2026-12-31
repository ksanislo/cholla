package domain

import "strings"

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

// NameOf returns the backend's own name for the model that it also takes name for, which is
// mostly name itself.
func (a *Availability) NameOf(name string) string {
	if own := a.canonicalOf(name); !strings.EqualFold(own, name) {
		return a.installedName(own)
	}
	return name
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
