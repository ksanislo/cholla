package domain

import (
	"slices"
	"strings"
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

// ShownModel is what a host said of one of its models when it was last asked, kept so that it
// can still be shown while the host is off.
type ShownModel struct {
	Name    string
	Quant   string
	Context int64
}

// shownModel is a ShownModel by the name in lower case, as it is kept.
type shownModel struct {
	quant   string
	context int64
}

// RememberShown keeps what each of models was last said to be. It is for display only: no
// choice of a host, no limit and no refusal may read it, since the host may say something else
// by the time it comes back.
func (a *Availability) RememberShown(models []ShownModel) {
	if a == nil {
		return
	}
	shown := make(map[string]shownModel, len(models))
	for i := range models {
		if models[i].Name == "" {
			continue
		}
		shown[strings.ToLower(models[i].Name)] = shownModel{quant: models[i].Quant, context: models[i].Context}
	}
	a.rememberedShown.Store(&shown)
}

// ShownQuant is the format of model's weights to show, or "" if nobody says. What the endpoint
// says itself counts, and otherwise what it said before this Olla was started, but only while
// that is still all that is known of it.
func (a *Availability) ShownQuant(model string) string {
	if a == nil {
		return ""
	}
	if said := a.Quant(model); said != "" {
		return said
	}
	return a.rememberedShownOf(model).quant
}

// ShownContext is how long a chat with model may be to show, in tokens, or 0 if nobody says.
// As ShownQuant, but for the context.
func (a *Availability) ShownContext(model string) int64 {
	if a == nil {
		return 0
	}
	if said := a.ContextOf(model); said > 0 {
		return said
	}
	return a.rememberedShownOf(model).context
}

// rememberedShownOf is what was kept for model, and nothing once the endpoint has said itself.
func (a *Availability) rememberedShownOf(model string) shownModel {
	if a.RememberedFrom().IsZero() {
		return shownModel{}
	}
	if shown := a.rememberedShown.Load(); shown != nil {
		return (*shown)[a.canonicalOf(model)]
	}
	return shownModel{}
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
