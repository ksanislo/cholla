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

// ListFailed notes that the endpoint was asked for its models and did not say. What is known from
// before then goes on counting, and no request waits for more.
func (a *Availability) ListFailed() {
	if a != nil {
		a.listFailed.Store(true)
	}
}

// HasListFailed reports whether that has happened.
func (a *Availability) HasListFailed() bool { return a != nil && a.listFailed.Load() }

// ListAwaited reports whether what is known of the endpoint's models is from before this Olla was
// started and the endpoint is still to be asked.
func (a *Availability) ListAwaited() bool {
	return !a.RememberedFrom().IsZero() && !a.listFailed.Load()
}

// MayLackModels reports whether the endpoint may no longer have the models that it is known for,
// and would answer a request for one with an error that goes to the client. A Saguaro and another
// Olla say in theirs that they have not begun, so such a request goes to the next host.
func (e *Endpoint) MayLackModels() bool {
	return !e.Peer && e.LoadedModelsFormat != LoadedModelsSaguaro && !e.Availability.RememberedFrom().IsZero()
}

// InstalledToRemember is the list of installed models without what is only true at the moment.
func (a *Availability) InstalledToRemember() []InstalledModel {
	models := slices.Clone(a.installedModels())
	for i := range models {
		models[i].Loaded, models[i].LoadFailed, models[i].Error = false, false, nil
	}
	return models
}
