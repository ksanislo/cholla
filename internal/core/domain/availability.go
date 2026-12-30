package domain

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// holdRecheck is how old the answer to "is this endpoint held" may be before a
	// request looks again.
	holdRecheck = 500 * time.Millisecond

	// holdMaxAge is how old that answer may be while another goroutine is looking. Past
	// it the check itself is stuck, and the endpoint counts as held.
	holdMaxAge = 3 * time.Second

	// loadedMaxAge bounds what only_when_loaded trusts. It is one poll interval and a
	// little: the price of a wrong answer is a model loaded on somebody's desktop.
	loadedMaxAge = 3 * time.Second

	// backendMaxAge bounds the rest of a backend's report, so that one that stops
	// answering is left to the health check rather than paused for ever.
	backendMaxAge = 10 * time.Second

	// idleUnloadMargin is how long before its idle unload a model stops counting as
	// loaded, for requests on their way and clocks that disagree about when idling began.
	idleUnloadMargin = time.Minute

	// PausedRetryAfter is what clients are told to wait when only paused endpoints could
	// have served them. Nobody knows when a pause ends, so this is just a polite pace.
	PausedRetryAfter = 30 * time.Second
)

// Hold is one reason an operator, or a tool of theirs, keeps an endpoint out of use.
type Hold struct {
	Since time.Time
	Path  string
	// Note is text from the hold, already cleaned for display.
	Note string
}

// BackendState is what a backend last said about itself.
type BackendState struct {
	At time.Time
	// UnloadsAt is when the backend will unload its model if nothing uses it, zero if it
	// did not say.
	UnloadsAt time.Time
	// Contexts holds the context size of each loaded model that reports one, by its name in
	// lower case.
	Contexts map[string]int64
	// Paused is why the backend refuses requests for now, such as "loading"; empty if it
	// does not.
	Paused string
	// Loaded names the models that can answer without a load, in lower case.
	Loaded []string
	// Others counts requests running there that did not come through this Olla.
	Others int64
	// StaysLoaded is set when the backend said that it never unloads by itself.
	StaysLoaded bool
}

// Availability is whether an endpoint may be given new requests right now, apart from
// whether it is healthy. Every copy of an Endpoint shares one, so it is current even in a
// list made when a request arrived. A nil Availability restricts nothing.
type Availability struct {
	findHolds      func() []Hold
	holds          atomic.Pointer[holdCheck]
	backend        atomic.Pointer[BackendState]
	lastActive     atomic.Int64 // Unix nanoseconds; 0 is unknown
	idleUnload     time.Duration
	holdMu         sync.Mutex
	onlyWhenLoaded bool
}

type holdCheck struct {
	at    time.Time
	holds []Hold
}

// NewAvailability takes the function that looks for holds, or nil when the endpoint can
// not be held. idleUnload is how long the backend keeps an idle model, 0 if unknown.
func NewAvailability(findHolds func() []Hold, onlyWhenLoaded bool, idleUnload time.Duration) *Availability {
	return &Availability{findHolds: findHolds, onlyWhenLoaded: onlyWhenLoaded, idleUnload: idleUnload}
}

// Holds returns what holds the endpoint, looking again if the last answer is too old.
func (a *Availability) Holds() []Hold {
	if a == nil || a.findHolds == nil {
		return nil
	}
	last := a.holds.Load()
	if last != nil && time.Since(last.at) < holdRecheck {
		return last.holds
	}
	// One goroutine looks and the others use its last answer: a file system that hangs
	// must not collect every request.
	if a.holdMu.TryLock() {
		defer a.holdMu.Unlock()
		at := time.Now()
		check := &holdCheck{at: at, holds: a.findHolds()}
		a.holds.Store(check)
		return check.holds
	}
	if last != nil && time.Since(last.at) < holdMaxAge {
		return last.holds
	}
	return []Hold{{Note: "cannot tell whether it is held"}}
}

// Paused returns why the endpoint takes no new requests, or "" if it does.
func (a *Availability) Paused() string {
	if a == nil {
		return ""
	}
	if len(a.Holds()) > 0 {
		return "held"
	}
	if state := a.backendState(backendMaxAge); state != nil {
		return state.Paused
	}
	return ""
}

func (a *Availability) backendState(maxAge time.Duration) *BackendState {
	if a == nil {
		return nil
	}
	state := a.backend.Load()
	if state == nil || time.Since(state.At) > maxAge {
		return nil
	}
	return state
}

// SetBackend records a backend's report. A model that was not there in the previous one
// was loaded for a request since, which dates the last activity.
func (a *Availability) SetBackend(state BackendState) {
	if a == nil {
		return
	}
	previous := a.backend.Swap(&state)
	if previous == nil {
		return
	}
	for _, model := range state.Loaded {
		if !slices.Contains(previous.Loaded, model) {
			a.NoteActive(previous.At)
			return
		}
	}
}

// PauseBackend records that a backend says it cannot take requests, when that is all that
// is known about it.
func (a *Availability) PauseBackend(why string) {
	if a != nil {
		a.SetBackend(BackendState{At: time.Now(), Paused: why})
	}
}

// NoteActive records that the backend was generating at the given time, which restarts
// the countdown to its idle unload.
func (a *Availability) NoteActive(at time.Time) {
	if a == nil {
		return
	}
	for {
		last := a.lastActive.Load()
		if at.UnixNano() <= last || a.lastActive.CompareAndSwap(last, at.UnixNano()) {
			return
		}
	}
}

// Others returns how many requests from elsewhere the backend was running.
func (a *Availability) Others() int64 {
	if state := a.backendState(backendMaxAge); state != nil {
		return state.Others
	}
	return 0
}

// ContextOf returns the context size the backend reported for model, or 0 if it did not.
func (a *Availability) ContextOf(model string) int64 {
	if state := a.backendState(backendMaxAge); state != nil {
		return state.Contexts[strings.ToLower(model)]
	}
	return 0
}

// OnlyWhenLoaded reports whether requests must never make this endpoint load a model.
func (a *Availability) OnlyWhenLoaded() bool {
	return a != nil && a.onlyWhenLoaded
}

// Loaded returns those of models that the endpoint may be asked for. That is all of them
// unless it only takes requests for what it has loaded. Whatever is not known for certain
// counts as not loaded.
func (a *Availability) Loaded(models []string) []string {
	if !a.OnlyWhenLoaded() {
		return models
	}
	state := a.backendState(loadedMaxAge)
	if state == nil || state.Paused != "" || a.unloadsSoon(state) {
		return nil
	}
	var loaded []string
	for _, model := range models {
		if model != "" && slices.Contains(state.Loaded, strings.ToLower(model)) {
			loaded = append(loaded, model)
		}
	}
	return loaded
}

// unloadsSoon reports whether the model may be gone by the time a request arrives. What the
// backend says about it counts first. Without that it is worked out from the last activity,
// and with none seen yet, as after a restart of Olla, the model may be gone at any moment.
func (a *Availability) unloadsSoon(state *BackendState) bool {
	margin := idleUnloadMargin
	if a.idleUnload > 0 {
		margin = min(margin, a.idleUnload/2)
	}
	switch {
	case state.StaysLoaded:
		return false
	case !state.UnloadsAt.IsZero():
		return time.Until(state.UnloadsAt) <= margin
	case a.idleUnload <= 0:
		return false
	}
	last := a.lastActive.Load()
	return last == 0 || time.Since(time.Unix(0, last)) >= a.idleUnload-margin
}

// AcceptingRequests keeps the endpoints that may be given a request now: those not paused
// and, where that is asked for, only with one of the wanted models loaded.
func AcceptingRequests(endpoints []*Endpoint, wanted func(*Endpoint) []string) []*Endpoint {
	accepting := make([]*Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint.Availability.Paused() != "" {
			continue
		}
		if endpoint.Availability.OnlyWhenLoaded() && len(endpoint.Availability.Loaded(wanted(endpoint))) == 0 {
			continue
		}
		accepting = append(accepting, endpoint)
	}
	return accepting
}

type pausedContextKey struct{}

// WithPausedEndpoints makes repository lookups include endpoints that are paused, for work
// that is not about where to send a request.
func WithPausedEndpoints(ctx context.Context) context.Context {
	return context.WithValue(ctx, pausedContextKey{}, true)
}

type unavailableContextKey struct{}

// WithUnavailableEndpoints makes repository lookups include endpoints that are paused or
// not healthy, for requests that can wait until one of them is back.
func WithUnavailableEndpoints(ctx context.Context) context.Context {
	return context.WithValue(WithPausedEndpoints(ctx), unavailableContextKey{}, true)
}

// IncludesUnavailable reports whether WithUnavailableEndpoints was used.
func IncludesUnavailable(ctx context.Context) bool {
	included, _ := ctx.Value(unavailableContextKey{}).(bool)
	return included
}

// IncludesPaused reports whether WithPausedEndpoints was used.
func IncludesPaused(ctx context.Context) bool {
	included, _ := ctx.Value(pausedContextKey{}).(bool)
	return included
}
