package domain

import (
	"context"
	"slices"
	"strings"
	"time"
)

const (
	// swapSilence is how long a backend may say nothing, its port closed included, while it
	// loads a model that Olla asked for. After that the health check decides again.
	swapSilence = 5 * time.Minute

	// swapStart is how long a backend may take to report a load that it has announced.
	swapStart = 30 * time.Second

	// FailedLoadPause is how long a backend is not asked again for a model it could not load.
	FailedLoadPause = 5 * time.Minute

	switchingModel = "switching"

	// PausedBlocked is why an endpoint is paused that has nothing loaded and cannot load.
	PausedBlocked = "blocked"
	// PausedForCards is one whose cards somebody else uses.
	PausedForCards = "cards in use by another program"
	// PausedFailed is one that could not load its model, or whose engine has gone.
	PausedFailed = "failed"
)

// InstalledModel is a model that a backend can load by itself when a request names it.
type InstalledModel struct {
	Name string
	// Aliases are other names that the backend takes for it.
	Aliases []string
	ModelTraits
	LoadTime time.Duration // 0 is unknown, as in the numbers below
	Context  int64
	Slots    int64
	Loaded   bool
	// Untried is set when Context is what the backend would allow, and it does not say that it
	// found less to fit.
	Untried bool
	// LoadFailed is set for a while after the backend could not load it.
	LoadFailed bool
}

// modelSwap is a load that a request of this Olla has caused. It is never changed.
type modelSwap struct {
	asked time.Time
	seen  time.Time // when the backend last said that it is busy with it
	model string    // in lower case
	// patience is for how long the backend may be silent.
	patience time.Duration
	begun    bool // the backend has named the model as the one it loads
}

// SetInstalled records every model that the backend has, or nil if it only tells what it has
// loaded. The running model's own report is newer, so it keeps its numbers.
func (a *Availability) SetInstalled(models []InstalledModel) {
	if a == nil {
		return
	}
	if models == nil {
		a.installed.Store(nil)
		a.aliases.Store(nil)
		a.names.Store(nil)
		return
	}
	known := aliasesOf(models)
	a.aliases.Store(&known)
	state := a.backendState(backendMaxAge)
	for i := range models {
		model := &models[i]
		key := strings.ToLower(model.Name)
		a.updateFacts(key, func(facts *modelFacts) {
			running := state != nil && slices.Contains(state.Loaded, key)
			if model.Slots > 0 && (facts.slots == 0 || !running) {
				facts.slots = model.Slots
			}
			// What was found out by running the model says more than what it could be.
			promised := facts.context > 0 && !facts.unproven && !facts.untried
			if model.Context > 0 && (facts.context == 0 || (!running && (!model.Untried || !promised))) {
				facts.context, facts.unproven, facts.untried = model.Context, false, model.Untried
			}
			facts.learnTraits(model.ModelTraits)
			facts.Error = model.Error
			if running {
				facts.Error = nil // the list may be older than the load
			}
			if model.LoadTime > 0 {
				facts.loadTime = model.LoadTime
			}
		})
	}
	a.installed.Store(&models)
	a.names.Store(new(namesOf(models, known)))
}

// KeepInstalled drops the installed models that are not to be used.
func (a *Availability) KeepInstalled(use func(model string) bool) {
	if a == nil {
		return
	}
	if models := a.installed.Load(); models != nil {
		kept := slices.DeleteFunc(slices.Clone(*models), func(m InstalledModel) bool { return !use(m.Name) })
		a.installed.Store(&kept)
		var known map[string]string
		if aliases := a.aliases.Load(); aliases != nil {
			known = *aliases
		}
		a.names.Store(new(namesOf(kept, known)))
	}
}

// NotLoaded lists the installed models that would have to be loaded, with what is known
// about them now. It is nil if the backend does not list them.
func (a *Availability) NotLoaded() []InstalledModel {
	if a == nil {
		return nil
	}
	models := a.installed.Load()
	if models == nil {
		return nil
	}
	state := a.backendState(backendMaxAge)
	rest := make([]InstalledModel, 0, len(*models))
	for _, model := range *models {
		key := strings.ToLower(model.Name)
		if state == nil && model.Loaded || state != nil && slices.Contains(state.Loaded, key) {
			continue
		}
		facts := a.factsOf(key)
		model.ModelTraits = facts.ModelTraits
		model.Context, model.Untried, model.Slots = facts.context, facts.untried, facts.slots
		model.Loaded, model.LoadFailed = false, a.loadFailed(key)
		rest = append(rest, model)
	}
	return rest
}

// About returns what the backend has said about model, whether that is loaded or not.
func (a *Availability) About(model string) InstalledModel {
	about := InstalledModel{Name: model}
	if a == nil {
		return about
	}
	facts := a.factsOf(model)
	about.ModelTraits = facts.ModelTraits
	about.Context, about.Untried, about.Slots, about.LoadTime = facts.context, facts.untried, facts.slots, facts.loadTime
	about.LoadFailed = a.loadFailed(model)
	return about
}

// ListsInstalled reports whether the backend lists what it could load.
func (a *Availability) ListsInstalled() bool {
	return a != nil && a.installed.Load() != nil
}

// Quant is the format of model's weights, or "" if the backend does not say.
func (a *Availability) Quant(model string) string {
	if a == nil {
		return ""
	}
	return a.factsOf(model).Quant
}

// LoadTime is how long loading model takes here, or 0 if that is not known.
func (a *Availability) LoadTime(model string) time.Duration {
	if a == nil {
		return 0
	}
	return a.factsOf(model).loadTime
}

// IdleSince is when the backend last did something for anybody, or zero if not known.
func (a *Availability) IdleSince() time.Time {
	if state := a.backendState(backendMaxAge); state != nil && !state.IdleSince.IsZero() {
		return state.IdleSince
	}
	if a != nil {
		if last := a.lastActive.Load(); last != 0 {
			return time.Unix(0, last)
		}
	}
	return time.Time{}
}

// Queued is how many requests wait inside the backend.
func (a *Availability) Queued() int64 {
	if state := a.backendState(backendMaxAge); state != nil {
		return state.Queued
	}
	return 0
}

// ExpectLoad records that the backend turned away a request for model in order to load it.
// Until that is over the endpoint takes no requests, and its silence is no outage. It does
// nothing if the refusal must have had another reason.
func (a *Availability) ExpectLoad(model string) {
	installed := a.installedModels()
	key := a.canonicalOf(model)
	var listed *InstalledModel
	for i := range installed {
		if strings.ToLower(installed[i].Name) == key {
			listed = &installed[i]
			break
		}
	}
	if listed == nil {
		return
	}
	if state := a.backendState(backendMaxAge); state != nil {
		if slices.Contains(state.Loaded, key) || (state.Coming != "" && a.canonicalOf(state.Coming) != key) {
			return
		}
	} else if listed.Loaded {
		// With no fresh report the installed list's own Loaded word stands in for one, as
		// NotLoaded reads it: a refusal for a model the list already says is loaded is no
		// load to wait for, so the host is not paused for one.
		return
	}
	a.swapMu.Lock()
	defer a.swapMu.Unlock()
	if a.expectedSwap() == nil {
		now := time.Now()
		a.swap.Store(&modelSwap{model: key, asked: now, seen: now, patience: patienceFor(a.factsOf(key).loadTime)})
	}
}

// canonicalOf is canonical for a name in any case, and safe to call on nil.
func (a *Availability) canonicalOf(name string) string {
	if a == nil {
		return strings.ToLower(name)
	}
	return a.canonical(strings.ToLower(name))
}

// patienceFor is how long a load that should take eta may be silent.
func patienceFor(eta time.Duration) time.Duration { return max(swapSilence, 2*eta) }

func (a *Availability) installedModels() []InstalledModel {
	if a == nil {
		return nil
	}
	if models := a.installed.Load(); models != nil {
		return *models
	}
	return nil
}

// installedName gives a model its own spelling back.
func (a *Availability) installedName(key string) string {
	for _, model := range a.installedModels() {
		if strings.EqualFold(model.Name, key) {
			return model.Name
		}
	}
	return key
}

// expectedSwap returns the load that is under way for this Olla, or nil.
func (a *Availability) expectedSwap() *modelSwap {
	if a == nil {
		return nil
	}
	if swap := a.swap.Load(); swap != nil && time.Since(swap.seen) <= swap.patience {
		return swap
	}
	return nil
}

// Swapping reports whether the backend is loading a model that a request of this Olla asked
// for, during which it may close its port.
func (a *Availability) Swapping() bool { return a.expectedSwap() != nil }

// Withheld reports whether the endpoint is kept from taking requests by something else than its
// own loading, such as a hold. Nobody knows when that ends.
func (a *Availability) Withheld() bool {
	if a == nil {
		return false
	}
	if a.Removed() || len(a.Holds()) > 0 {
		return true
	}
	state := a.backendState(backendMaxAge)
	return state != nil && (state.Paused == PausedBlocked || state.Paused == PausedForCards)
}

// ForgetLoad says that model is no longer expected to be loaded, unless the backend itself says so.
func (a *Availability) ForgetLoad(model string) {
	if a == nil {
		return
	}
	a.swapMu.Lock()
	defer a.swapMu.Unlock()
	if swap := a.swap.Load(); swap != nil && swap.model == a.canonicalOf(model) {
		a.swap.Store(nil)
	}
}

// settleSwap compares a report with the load that is expected.
func (a *Availability) settleSwap(state *BackendState) {
	if state.Paused == PausedFailed && state.Coming != "" {
		a.noteFailedLoad(state.Coming, state)
	}
	for _, model := range state.Loaded {
		a.failedLoads.Delete(a.canonical(model))
		a.noteLoadError(model, nil)
	}

	a.swapMu.Lock()
	defer a.swapMu.Unlock()
	swap := a.swap.Load()
	if swap == nil {
		return
	}
	switch {
	case state.Paused == PausedFailed:
		a.noteFailedLoad(swap.model, state)
	case state.Paused != "" && (state.Coming == "" || a.canonicalOf(state.Coming) == swap.model):
		next := &modelSwap{model: swap.model, asked: swap.asked, seen: state.At, patience: swap.patience, begun: swap.begun || state.Coming != ""}
		if state.Load != nil && state.Load.ETA > 0 {
			next.patience = patienceFor(state.Load.ETA)
		}
		a.swap.Store(next)
		return
	case slices.Contains(state.Loaded, swap.model):
		// It is done.
	case state.Paused != "", swap.begun && len(state.Loaded) > 0:
		// Somebody else's load took its place, which the report may show only when it is done.
		a.lostLoads.Store(swap.model, state.At)
	case state.Running > 0 || state.At.Sub(swap.asked) < swapStart:
		return // it has not begun yet
	default:
		// Back to work without the model.
		a.noteFailedLoad(swap.model, state)
	}
	a.swap.Store(nil)
}

// noteFailedLoad records that the backend could not load model, as state says.
func (a *Availability) noteFailedLoad(model string, state *BackendState) {
	at := time.Now()
	if state.Paused == PausedFailed && state.Error != nil {
		a.noteLoadError(model, state.Error)
		if !state.Error.At.IsZero() {
			// The backend goes on saying so until a load works, which must not put off the
			// next try each time.
			at = state.Error.At
		}
	}
	a.failedLoads.Store(a.canonicalOf(model), at)
}

func (a *Availability) loadFailed(model string) bool {
	at, _ := a.failedLoads.Load(a.canonicalOf(model))
	failed, _ := at.(time.Time)
	if said := a.factsOf(model).Error; said != nil {
		failed = latest(failed, said.At)
	}
	return !failed.IsZero() && time.Since(failed) < FailedLoadPause
}

// LostLoadSince reports whether the backend has loaded something else since then, in place of
// model, which a request of this Olla had asked for.
func (a *Availability) LostLoadSince(model string, then time.Time) bool {
	if a == nil {
		return false
	}
	at, _ := a.lostLoads.Load(a.canonicalOf(model))
	lost, ok := at.(time.Time)
	return ok && lost.After(then)
}

// DeclineLoad notes that the backend has just refused to load model for a request.
func (a *Availability) DeclineLoad(model string) {
	if a != nil && model != "" {
		a.declinedLoads.Store(a.canonicalOf(model), time.Now())
	}
}

// DeclinedLoadSince reports whether the backend has refused to load model since then.
func (a *Availability) DeclinedLoadSince(model string, then time.Time) bool {
	if a == nil {
		return false
	}
	at, _ := a.declinedLoads.Load(a.canonicalOf(model))
	declined, ok := at.(time.Time)
	return ok && !declined.Before(then)
}

func latest(x, y time.Time) time.Time {
	if x.After(y) {
		return x
	}
	return y
}

// MayLoad reports whether the backend may be asked for model although it is not loaded: not
// for a while after it could not load it.
func (a *Availability) MayLoad(model string) bool {
	return a == nil || !a.loadFailed(model)
}

// CannotServe reports whether waiting for the endpoint is pointless, because it could not
// load any of models.
func (a *Availability) CannotServe(models []string) bool {
	if state := a.backendState(backendMaxAge); state != nil && state.Paused == PausedFailed {
		return true
	}
	return len(models) > 0 && !slices.ContainsFunc(models, a.MayLoad)
}

// Arriving returns the model that the backend is loading and will take requests for soon, or
// "" if there is none or somebody holds the endpoint.
func (a *Availability) Arriving() string {
	coming := a.Coming()
	if coming == "" || len(a.Holds()) > 0 {
		return ""
	}
	if state := a.backendState(backendMaxAge); state != nil && (state.Paused == PausedFailed || state.Blocked != nil) {
		return "" // a load that waits for another program may never come
	}
	return coming
}

type arrivingContextKey struct{}

// WithArrivingEndpoints makes repository lookups include endpoints that are paused only
// because they are loading a model, for requests that would otherwise make another load it.
func WithArrivingEndpoints(ctx context.Context) context.Context {
	return context.WithValue(ctx, arrivingContextKey{}, true)
}

// UsableFor reports whether a lookup with ctx is to include the endpoint as far as pauses go.
func (a *Availability) UsableFor(ctx context.Context) bool {
	if IncludesPaused(ctx) || a.Paused() == "" {
		return true
	}
	arriving, _ := ctx.Value(arrivingContextKey{}).(bool)
	return arriving && a.Arriving() != ""
}
