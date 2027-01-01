package domain

import (
	"slices"
	"time"
)

// Remember notes that what is known of the endpoint's models is what it listed at seen, before
// this Olla was started, and not what it has said since.
func (a *Availability) Remember(seen time.Time) {
	if a != nil {
		a.remembered.Store(&seen)
	}
}

// Recalled ends that, since the endpoint has listed its models.
func (a *Availability) Recalled() {
	if a != nil {
		a.remembered.Store(nil)
	}
}

// RememberedFrom is when the endpoint listed the models that are known of it, if that was before
// this Olla was started, and otherwise zero.
func (a *Availability) RememberedFrom() time.Time {
	if a == nil {
		return time.Time{}
	}
	if seen := a.remembered.Load(); seen != nil {
		return *seen
	}
	return time.Time{}
}

// InstalledToRemember is the list of installed models without what is only true at the moment.
func (a *Availability) InstalledToRemember() []InstalledModel {
	models := slices.Clone(a.installedModels())
	for i := range models {
		models[i].Loaded, models[i].LoadFailed, models[i].Error = false, false, nil
	}
	return models
}
