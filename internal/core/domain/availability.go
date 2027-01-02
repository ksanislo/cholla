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

	// trialUnloadMargin is the same for WithoutLoads, whose requests all go out at once.
	trialUnloadMargin = 5 * time.Second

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
	// IdleSince is when the last request there ended, zero if it did not say.
	IdleSince time.Time
	// Contexts holds the context size of each loaded model that reports one, by its name in
	// lower case.
	Contexts map[string]int64
	// Slots holds how many requests the backend runs at once with each model that it gave a
	// number for, by its name in lower case. It is nil if the backend was not asked, and
	// empty if it was and has nothing loaded.
	Slots map[string]int64
	// Traits holds what else the backend says about its model, by each of its names in lower
	// case.
	Traits map[string]ModelTraits
	// ContextUse is nil if the backend does not say how full its context memory is.
	ContextUse *ContextUse
	// Error, Load, Blocked and Hardware are nil if the backend has nothing to say.
	Error    *LoadError
	Load     *LoadProgress
	Blocked  *Blocked
	Hardware *Hardware
	// StartedAt is when the backend's process began, zero if it did not say.
	StartedAt time.Time
	// PriorityRange is the range of ranks that also count for running answers, if they do.
	PriorityRange []int
	// Paused is why the backend refuses requests for now, such as "loading"; empty if it
	// does not.
	Paused string
	// Coming is the model that a paused backend is loading, if it says so.
	Coming string
	// Runs is the model of a backend that does not list what it could load. It is set while
	// that is unloaded or loading as well.
	Runs string
	// Loaded names the models that can answer without a load, in lower case.
	Loaded []string
	// Others counts requests running there that did not come through this Olla.
	Others int64
	// AllSlots is how many requests the backend really runs at once, where Slots may say how
	// many are advised. 0 if it did not say.
	AllSlots int64
	// Running counts all requests running there, and Queued those that wait inside it.
	Running int64
	Queued  int64
	// OthersKnown is set when the backend was asked and Others is not just a default.
	OthersKnown bool
	// StaysLoaded is set when the backend said that it never unloads by itself.
	StaysLoaded bool
	// ContextsUnproven is set when Contexts are only the most a request may ask for, and the
	// backend does not vouch that so much fits in its memory.
	ContextsUnproven bool
}

// ContextUse is how much of the context memory that a backend's chats share is taken, in
// tokens. Chats that are only kept for later do not count, since they make way.
type ContextUse struct {
	// AsOf is when the backend was asked.
	AsOf   time.Time
	Total  int64
	Active int64
}

// modelFacts is what a backend last said about running a model. It outlives the model's
// stay in memory, because it decides whether to load it again.
type modelFacts struct {
	ModelTraits
	loadTime time.Duration
	context  int64
	slots    int64
	// promised is what a peer's hosts surely take. Its own rules decide about longer requests.
	promised PeerContext
	// unproven is set when the backend says that context may be too much for its memory.
	unproven bool
	// untried is set when context comes from a list and the model may never have run there.
	untried bool
}

// Availability is whether an endpoint may be given new requests right now, apart from
// whether it is healthy. Every copy of an Endpoint shares one, so it is current even in a
// list made when a request arrived. A nil Availability restricts nothing.
type Availability struct {
	rules           atomic.Pointer[pauseRules]
	backend         atomic.Pointer[BackendState]
	installed       atomic.Pointer[[]InstalledModel]
	aliases         atomic.Pointer[map[string]string] // of installed models, in lower case
	names           atomic.Pointer[ModelNames]        // folded from the two above when they are set
	keptAway        atomic.Pointer[[]*ModelInfo]
	leftOut         atomic.Pointer[[]*ModelInfo]
	taskNames       atomic.Pointer[map[string]struct{}] // in lower case
	swap            atomic.Pointer[modelSwap]
	otherRanks      atomic.Pointer[OtherRanks]
	chats           atomic.Pointer[ChatList]
	version         atomic.Pointer[string]
	look            atomic.Pointer[firstLook]
	remembered      atomic.Pointer[time.Time]
	rememberedShown atomic.Pointer[map[string]shownModel]
	peerHosts       atomic.Pointer[PeerHosts]
	peerNames       atomic.Pointer[peerNames] // folded from peerHosts when it is set
	keyRanks        keyRanks
	facts           sync.Map // modelFacts by model name in lower case
	failedLoads     sync.Map // time.Time by model name in lower case
	declinedLoads   sync.Map // the same
	lostLoads       sync.Map // the same
	outage          outage
	lastSlots       atomic.Int64 // of whatever was loaded last; 0 is unknown
	lastActive      atomic.Int64 // Unix nanoseconds; 0 is unknown
	factsMu         sync.Mutex   // held to change facts
	swapMu          sync.Mutex   // held to change swap
	listFailed      atomic.Bool
	listingWanted   atomic.Bool
	removed         atomic.Bool
	chatsAwaited    atomic.Bool
}

// pauseRules is what the configuration says about pauses. It is replaced as a whole, so that
// the answer to an old hold is never taken for one about the new ones.
type pauseRules struct {
	findHolds      func() []Hold
	holds          atomic.Pointer[holdCheck]
	idleUnload     time.Duration
	mu             sync.Mutex
	onlyWhenLoaded bool
	noLoads        bool
}

type holdCheck struct {
	at    time.Time
	holds []Hold
}

// NewAvailability takes the function that looks for holds, or nil when the endpoint can
// not be held. idleUnload is how long the backend keeps an idle model, 0 if unknown.
func NewAvailability(findHolds func() []Hold, onlyWhenLoaded bool, idleUnload time.Duration) *Availability {
	a := &Availability{}
	a.rules.Store(&pauseRules{findHolds: findHolds, onlyWhenLoaded: onlyWhenLoaded, idleUnload: idleUnload})
	return a
}

// TakeRules replaces what NewAvailability was given by what other was given. All that is known
// about the endpoint stays.
func (a *Availability) TakeRules(other *Availability) {
	rules := other.rules.Load()
	rules.look() // or the first request would find another one looking, and count it as held
	a.rules.Store(rules)
}

// Holds returns what holds the endpoint, looking again if the last answer is too old.
func (a *Availability) Holds() []Hold {
	if a == nil {
		return nil
	}
	return a.rules.Load().look()
}

func (r *pauseRules) look() []Hold {
	if r == nil || r.findHolds == nil {
		return nil
	}
	last := r.holds.Load()
	if last != nil && time.Since(last.at) < holdRecheck {
		return last.holds
	}
	// One goroutine looks and the others use its last answer: a file system that hangs
	// must not collect every request.
	if r.mu.TryLock() {
		defer r.mu.Unlock()
		at := time.Now()
		check := &holdCheck{at: at, holds: r.findHolds()}
		r.holds.Store(check)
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
	if a.Removed() {
		return "removed"
	}
	if len(a.Holds()) > 0 {
		return "held"
	}
	return a.PausedItself()
}

// PausedItself is Paused without the holds, which are this Olla's own and say nothing about
// what the backend does.
func (a *Availability) PausedItself() string {
	if state := a.backendState(backendMaxAge); state != nil && state.Paused != "" {
		return state.Paused
	}
	if a.Swapping() {
		return switchingModel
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
	a.learn(&state)
	previous := a.backend.Swap(&state)
	a.settleSwap(&state)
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

// learn keeps what the report says about models. A number that is missing this time, as after
// a question without an answer, leaves the earlier one in force.
func (a *Availability) learn(state *BackendState) {
	for model, size := range state.Contexts {
		if size > 0 {
			a.updateFacts(model, func(facts *modelFacts) {
				facts.context, facts.unproven, facts.untried = size, state.ContextsUnproven, false
			})
		}
	}
	var most int64
	for model, slots := range state.Slots {
		if slots > 0 {
			a.updateFacts(model, func(facts *modelFacts) { facts.slots = slots })
			most = max(most, slots)
		}
	}
	if most > 0 {
		a.lastSlots.Store(most)
	}
	for model, traits := range state.Traits {
		a.updateFacts(model, func(facts *modelFacts) { facts.learnTraits(traits) })
	}
}

// updateFacts changes what is known about model, given in lower case.
func (a *Availability) updateFacts(model string, change func(*modelFacts)) {
	a.factsMu.Lock()
	defer a.factsMu.Unlock()
	facts := a.factsOf(model)
	change(&facts)
	a.facts.Store(a.canonical(model), facts)
}

func (a *Availability) factsOf(model string) modelFacts {
	known, _ := a.facts.Load(a.canonical(strings.ToLower(model)))
	facts, _ := known.(modelFacts)
	return facts
}

// Limit is how many requests at once the backend should get that ask for model, or 0 for no
// limit. What the backend says counts, for this model if it was ever loaded and otherwise for
// what is loaded now; configured is an upper limit, or 0. model may be empty.
//
// While a model with an unknown number of slots is being loaded, and nothing is configured,
// one request is enough: it makes the backend load the model and then tell the number.
func (a *Availability) Limit(configured int64, model string) int64 {
	if a == nil {
		return configured
	}
	slots := a.factsOf(model).slots
	if slots == 0 {
		state := a.backendState(backendMaxAge)
		if model != "" && state != nil && state.Slots != nil && len(state.Loaded) == 0 {
			if configured > 0 {
				return configured
			}
			return 1
		}
		slots = a.lastSlots.Load()
	}
	if configured > 0 && (slots == 0 || configured < slots) {
		return configured
	}
	return slots
}

// MostPlaces is the highest that Limit returns for any model, or 0 if some have no limit.
func (a *Availability) MostPlaces(configured int64) int64 {
	if a == nil || configured > 0 {
		return configured
	}
	most := a.lastSlots.Load()
	if most == 0 {
		return 0
	}
	a.facts.Range(func(_, known any) bool {
		facts, _ := known.(modelFacts)
		most = max(most, facts.slots)
		return true
	})
	return most
}

// PauseBackend records that a backend says it cannot take requests, when that is all that
// is known about it.
func (a *Availability) PauseBackend(why string) {
	if a != nil {
		a.SetBackend(BackendState{At: time.Now(), Paused: why})
	}
}

// SetVersion records which version the program there says it is, or "" if it does not say.
func (a *Availability) SetVersion(version string) {
	if a != nil {
		a.version.Store(&version)
	}
}

// Version is what SetVersion was last given.
func (a *Availability) Version() string {
	if a == nil {
		return ""
	}
	if version := a.version.Load(); version != nil {
		return *version
	}
	return ""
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

// OthersKnown is Others for when it matters whether 0 is an answer. known is false if the
// backend does not say what it runs, or has not lately.
func (a *Availability) OthersKnown() (others int64, known bool) {
	if state := a.backendState(backendMaxAge); state != nil && state.OthersKnown {
		return state.Others, true
	}
	return 0, false
}

// Unloaded reports whether the backend says that it has no model loaded.
func (a *Availability) Unloaded() bool {
	state := a.backendState(backendMaxAge)
	return state != nil && state.Paused == "" && len(state.Loaded) == 0
}

// ContextOf returns the largest context that the backend last reported for model, or 0 if it
// never did.
func (a *Availability) ContextOf(model string) int64 {
	if a == nil {
		return 0
	}
	return a.factsOf(model).context
}

// Reported reports whether the backend has said anything about itself yet.
func (a *Availability) Reported() bool {
	return a != nil && a.backend.Load() != nil
}

// ContextProven reports whether the backend vouches for the size that ContextOf returns.
func (a *Availability) ContextProven(model string) bool {
	return a != nil && !a.factsOf(model).unproven
}

// PeerContext is what a peer says about how long a request for a model may be there.
type PeerContext struct {
	// Tokens surely fit on its largest host, or it is 0 if none says.
	Tokens int64
	// Open is set if it has a host that does not say, which may take more.
	Open bool
	// Loaded is set if it has a free place where the model is loaded.
	Loaded bool
}

// SetPromised records what a peer says about its models.
func (a *Availability) SetPromised(contexts map[string]PeerContext) {
	if a == nil {
		return
	}
	for model, said := range contexts {
		if model = strings.ToLower(model); a.factsOf(model).promised != said {
			a.updateFacts(model, func(facts *modelFacts) { facts.promised = said })
		}
	}
}

func (a *Availability) promisedContext(model string) PeerContext {
	if a == nil {
		return PeerContext{}
	}
	return a.factsOf(model).promised
}

// ContextUse returns how full the backend's context memory is, or nil if it does not say.
func (a *Availability) ContextUse() *ContextUse {
	if state := a.backendState(backendMaxAge); state != nil {
		return state.ContextUse
	}
	return nil
}

// Coming returns the model that the backend is loading, or "" if it does not say.
func (a *Availability) Coming() string {
	if state := a.backendState(backendMaxAge); state != nil && state.Paused != "" && state.Coming != "" {
		return state.Coming
	}
	if swap := a.expectedSwap(); swap != nil {
		return a.installedName(swap.model)
	}
	return ""
}

// OnlyWhenLoaded reports whether requests must never make this endpoint load a model.
func (a *Availability) OnlyWhenLoaded() bool {
	if a == nil {
		return false
	}
	rules := a.rules.Load()
	return rules != nil && rules.onlyWhenLoaded
}

// WithoutLoads keeps every request away that could make the endpoint load a model, for an
// instance that is only being tried beside the live one. Unlike OnlyWhenLoaded it is no
// setting, and what is reported about the endpoint stays the same.
func (a *Availability) WithoutLoads() *Availability {
	old := a.rules.Load()
	a.rules.Store(&pauseRules{findHolds: old.findHolds, onlyWhenLoaded: old.onlyWhenLoaded, idleUnload: old.idleUnload, noLoads: true})
	return a
}

// NeedsLoaded reports whether a request may only go here for what is loaded, for whatever reason.
func (a *Availability) NeedsLoaded() bool {
	return a.OnlyWhenLoaded() || a.noLoads()
}

func (a *Availability) noLoads() bool {
	if a == nil {
		return false
	}
	rules := a.rules.Load()
	return rules != nil && rules.noLoads
}

// idleUnload is how long the backend keeps an idle model, 0 if unknown.
func (a *Availability) idleUnload() time.Duration {
	if rules := a.rules.Load(); rules != nil {
		return rules.idleUnload
	}
	return 0
}

// Loaded returns those of models that the endpoint may be asked for. That is all of them,
// apart from any that it has just failed to load, unless it only takes requests for what it
// has loaded. Whatever is not known for certain counts as not loaded.
func (a *Availability) Loaded(models []string) []string {
	if !a.OnlyWhenLoaded() && a.noLoads() {
		return a.loaded(a.Offered(models))
	}
	return a.Offered(models)
}

// Offered is Loaded for a report to others, in which a trial does not show.
func (a *Availability) Offered(models []string) []string {
	if !a.OnlyWhenLoaded() {
		if slices.ContainsFunc(models, func(m string) bool { return !a.MayLoad(m) }) {
			return slices.DeleteFunc(slices.Clone(models), func(m string) bool { return !a.MayLoad(m) })
		}
		return models
	}
	return a.loaded(models)
}

func (a *Availability) loaded(models []string) []string {
	state := a.backendState(loadedMaxAge)
	if state == nil && a.noLoads() {
		// A peer reports in another way. It would load a model too, unless it has a place where
		// that is loaded.
		return slices.DeleteFunc(slices.Clone(models), func(m string) bool { return !a.promisedContext(m).Loaded })
	}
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
	margin, idle := idleUnloadMargin, a.idleUnload()
	if idle > 0 {
		margin = min(margin, idle/2)
	}
	if !a.OnlyWhenLoaded() {
		margin = trialUnloadMargin
	}
	switch {
	case state.StaysLoaded:
		return false
	case !state.UnloadsAt.IsZero():
		// A model that is at work gets its whole idle time again once it is done.
		return state.Running == 0 && time.Until(state.UnloadsAt) <= margin
	case idle <= 0:
		return false
	}
	last := a.lastActive.Load()
	return last == 0 || time.Since(time.Unix(0, last)) >= idle-margin
}

// AcceptingRequests keeps the endpoints that may be given a request now: those not paused
// and, where that is asked for, only with one of the wanted models loaded.
func AcceptingRequests(endpoints []*Endpoint, wanted func(*Endpoint) []string) []*Endpoint {
	accepting := make([]*Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint.Availability.Paused() != "" {
			continue
		}
		models := wanted(endpoint)
		if len(endpoint.Availability.Loaded(models)) == 0 && (len(models) > 0 || endpoint.Availability.NeedsLoaded()) {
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
