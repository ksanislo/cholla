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

	// failedLoadPause is how long a backend is not asked again for a model it could not load.
	failedLoadPause = 5 * time.Minute

	switchingModel = "switching"
	failedLoad     = "failed"
)

// InstalledModel is a model that a backend can load by itself when a request names it.
type InstalledModel struct {
	// Images is whether it reads pictures, or nil if the backend does not say.
	Images   *bool
	Name     string
	Quant    string
	Params   string        // how many parameters it has, such as "35B"
	LoadTime time.Duration // 0 is unknown, as in the numbers below
	Size     int64         // of its files, in bytes
	Context  int64
	Slots    int64
	Loaded   bool
	// Unproven is set when the backend does not vouch that Context fits in its memory.
	Unproven bool
	// LoadFailed is set for a while after the backend could not load it.
	LoadFailed bool
}

// ModelTraits is what a backend says about a model apart from its numbers.
type ModelTraits struct {
	Images *bool
	Quant  string
	Params string
	Size   int64
}

// modelSwap is a load that a request of this Olla has caused. It is never changed.
type modelSwap struct {
	asked time.Time
	seen  time.Time // when the backend last said that it is busy with it
	model string    // in lower case
}

// SetInstalled records every model that the backend has, or nil if it only tells what it has
// loaded. The running model's own report is newer, so it keeps its numbers.
func (a *Availability) SetInstalled(models []InstalledModel) {
	if a == nil {
		return
	}
	if models == nil {
		a.installed.Store(nil)
		return
	}
	state := a.backendState(backendMaxAge)
	for i := range models {
		model := &models[i]
		key := strings.ToLower(model.Name)
		a.updateFacts(key, func(facts *modelFacts) {
			running := state != nil && slices.Contains(state.Loaded, key)
			if model.Slots > 0 && (facts.slots == 0 || !running) {
				facts.slots = model.Slots
			}
			// A number without a promise says less than one that came with it.
			promised := facts.context > 0 && !facts.unproven
			if model.Context > 0 && (facts.context == 0 || (!running && (!model.Unproven || !promised))) {
				facts.context, facts.unproven = model.Context, model.Unproven
			}
			facts.learnTraits(ModelTraits{Images: model.Images, Quant: model.Quant, Params: model.Params, Size: model.Size})
			if model.LoadTime > 0 {
				facts.loadTime = model.LoadTime
			}
		})
	}
	a.installed.Store(&models)
}

// KeepInstalled drops the installed models that are not to be used.
func (a *Availability) KeepInstalled(use func(model string) bool) {
	if a == nil {
		return
	}
	if models := a.installed.Load(); models != nil {
		kept := slices.DeleteFunc(slices.Clone(*models), func(m InstalledModel) bool { return !use(m.Name) })
		a.installed.Store(&kept)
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
		model.Context, model.Unproven, model.Slots = facts.context, facts.unproven, facts.slots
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
	about.Images, about.Quant, about.Params, about.Size = facts.images, facts.quant, facts.params, facts.size
	about.Context, about.Unproven, about.Slots, about.LoadTime = facts.context, facts.unproven, facts.slots, facts.loadTime
	about.LoadFailed = a.loadFailed(model)
	return about
}

// ListsInstalled reports whether the backend lists what it could load.
func (a *Availability) ListsInstalled() bool {
	return a != nil && a.installed.Load() != nil
}

// ReadsImages reports whether model can read pictures here. known is false if the backend
// does not say.
func (a *Availability) ReadsImages(model string) (can, known bool) {
	if a == nil {
		return false, false
	}
	images := a.factsOf(model).images
	return images != nil && *images, images != nil
}

// HasBlindModel reports whether the backend has said of any model that it reads no pictures.
func (a *Availability) HasBlindModel() bool {
	blind := false
	if a != nil {
		a.facts.Range(func(_, known any) bool {
			facts, _ := known.(modelFacts)
			blind = facts.images != nil && !*facts.images
			return !blind
		})
	}
	return blind
}

// Quant is the format of model's weights, or "" if the backend does not say.
func (a *Availability) Quant(model string) string {
	if a == nil {
		return ""
	}
	return a.factsOf(model).quant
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
	key := strings.ToLower(model)
	if !slices.ContainsFunc(installed, func(m InstalledModel) bool { return strings.ToLower(m.Name) == key }) {
		return
	}
	if state := a.backendState(backendMaxAge); state != nil &&
		(slices.Contains(state.Loaded, key) || (state.Coming != "" && !strings.EqualFold(state.Coming, key))) {
		return
	}
	a.swapMu.Lock()
	defer a.swapMu.Unlock()
	if a.expectedSwap() == nil {
		now := time.Now()
		a.swap.Store(&modelSwap{model: key, asked: now, seen: now})
	}
}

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
	if swap := a.swap.Load(); swap != nil && time.Since(swap.seen) <= swapSilence {
		return swap
	}
	return nil
}

// Swapping reports whether the backend is loading a model that a request of this Olla asked
// for, during which it may close its port.
func (a *Availability) Swapping() bool { return a.expectedSwap() != nil }

// settleSwap compares a report with the load that is expected.
func (a *Availability) settleSwap(state *BackendState) {
	if state.Paused == failedLoad && state.Coming != "" {
		a.noteFailedLoad(state.Coming)
	}
	for _, model := range state.Loaded {
		a.failedLoads.Delete(model)
	}

	a.swapMu.Lock()
	defer a.swapMu.Unlock()
	swap := a.swap.Load()
	if swap == nil {
		return
	}
	switch {
	case state.Paused == failedLoad:
		a.noteFailedLoad(swap.model)
	case state.Paused != "" && (state.Coming == "" || strings.EqualFold(state.Coming, swap.model)):
		a.swap.Store(&modelSwap{model: swap.model, asked: swap.asked, seen: state.At})
		return
	case state.Paused != "", slices.Contains(state.Loaded, swap.model):
		// Somebody else's load took its place, or it is done.
	case state.Running > 0 || state.At.Sub(swap.asked) < swapStart:
		return // it has not begun yet
	default:
		// Back to work without the model.
		a.noteFailedLoad(swap.model)
	}
	a.swap.Store(nil)
}

func (a *Availability) noteFailedLoad(model string) {
	a.failedLoads.Store(strings.ToLower(model), time.Now())
}

func (a *Availability) loadFailed(model string) bool {
	at, _ := a.failedLoads.Load(strings.ToLower(model))
	failed, ok := at.(time.Time)
	return ok && time.Since(failed) < failedLoadPause
}

// MayLoad reports whether the backend may be asked for model although it is not loaded: not
// for a while after it could not load it.
func (a *Availability) MayLoad(model string) bool {
	return a == nil || !a.loadFailed(model)
}

// CannotServe reports whether waiting for the endpoint is pointless, because it could not
// load any of models.
func (a *Availability) CannotServe(models []string) bool {
	if state := a.backendState(backendMaxAge); state != nil && state.Paused == failedLoad {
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
	if state := a.backendState(backendMaxAge); state != nil && state.Paused == failedLoad {
		return ""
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
