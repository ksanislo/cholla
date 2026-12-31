package domain

import (
	"slices"
	"strings"
	"time"
)

// What a request may need of a model beyond text.
const (
	NeedVision = "vision"
	NeedTools  = "tools"
)

// ThinkingAlways is what a backend says of a model that cannot answer without thinking.
const ThinkingAlways = "always"

// ModelTraits is what a backend says about a model apart from its places and context. What
// it does not say is nil, empty or 0.
type ModelTraits struct {
	// Images, Video and Tools say what the model can take.
	Images *bool
	Video  *bool
	Tools  *bool
	// Error is why the backend last failed to load it, until it has loaded it.
	Error *LoadError
	Quant string
	// Params is how many parameters it has, such as "35B", and ActiveParams how many of them
	// are used for each token.
	Params       string
	ActiveParams string
	Family       string
	// Thinking is "always", "switchable" or "none", and ThinkingLevels the efforts that it
	// tells apart, lowest first.
	Thinking       string
	ThinkingLevels []string
	Size           int64 // of its files, in bytes
	// ReadTPS and WriteTPS are the tokens per second of one chat.
	ReadTPS  float64
	WriteTPS float64
	// BytesPerToken is how much of a request makes one token.
	BytesPerToken float64
}

// LoadError is a load that failed. Its text is cleaned for display.
type LoadError struct {
	At      time.Time
	Code    string
	Message string
}

// LoadProgress is a load that is under way.
type LoadProgress struct {
	Since time.Time
	// Share is how much of it is done, from 0 to 1, or nil if unknown.
	Share *float64
	// ETA is how long the whole load should take, 0 if unknown.
	ETA time.Duration
}

// Blocked says that a backend cannot load anything because something else has its memory.
type Blocked struct {
	Since  time.Time
	Reason string // cleaned for display
}

// Hardware is what a backend says about its machine, for display.
type Hardware struct {
	Cards        []Card `json:"cards,omitempty"`
	RAMTotal     int64  `json:"ram_total,omitempty"`
	RAMAvailable int64  `json:"ram_available,omitempty"`
}

// Card is one of the backend's accelerators. Sizes are in bytes.
type Card struct {
	// Other is what programs besides the backend hold, or nil if it cannot tell.
	Other *int64 `json:"vram_other,omitempty"`
	Name  string `json:"name,omitempty"`
	Total int64  `json:"vram_total,omitempty"`
	Used  int64  `json:"vram_used,omitempty"`
}

// learnTraits keeps what is known already where traits says nothing. An error is not a
// trait that lasts, so it is left to noteLoadError.
func (f *modelFacts) learnTraits(traits ModelTraits) {
	keep(&f.Images, traits.Images)
	keep(&f.Video, traits.Video)
	keep(&f.Tools, traits.Tools)
	keep(&f.Quant, traits.Quant)
	keep(&f.Params, traits.Params)
	keep(&f.ActiveParams, traits.ActiveParams)
	keep(&f.Family, traits.Family)
	keep(&f.Thinking, traits.Thinking)
	keep(&f.Size, traits.Size)
	keep(&f.ReadTPS, traits.ReadTPS)
	keep(&f.WriteTPS, traits.WriteTPS)
	keep(&f.BytesPerToken, traits.BytesPerToken)
	if len(traits.ThinkingLevels) > 0 {
		f.ThinkingLevels = traits.ThinkingLevels
	}
}

func keep[T comparable](known *T, said T) {
	var nothing T
	if said != nothing {
		*known = said
	}
}

func (t *ModelTraits) can(need string) *bool {
	switch need {
	case NeedVision:
		return t.Images
	case NeedTools:
		return t.Tools
	}
	return nil
}

// Can reports whether model can do what need says here. known is false if the backend does
// not say.
func (a *Availability) Can(model, need string) (can, known bool) {
	if a == nil {
		return false, false
	}
	facts := a.factsOf(model)
	able := facts.can(need)
	return able != nil && *able, able != nil
}

// AnyFacts reports whether what the backend said about any of its models matches.
func (a *Availability) AnyFacts(matches func(traits *ModelTraits) bool) bool {
	found := false
	if a != nil {
		a.facts.Range(func(_, known any) bool {
			facts, _ := known.(modelFacts)
			found = matches(&facts.ModelTraits)
			return !found
		})
	}
	return found
}

// AnyWithout reports whether the backend has said of any model that it lacks need.
func (a *Availability) AnyWithout(need string) bool {
	return a.AnyFacts(func(traits *ModelTraits) bool {
		able := traits.can(need)
		return able != nil && !*able
	})
}

// AlwaysThinks reports whether the backend has said that model cannot answer without
// thinking.
func (a *Availability) AlwaysThinks(model string) bool {
	return a != nil && a.factsOf(model).Thinking == ThinkingAlways
}

// BytesPerToken is what the backend has measured for model, or 0.
func (a *Availability) BytesPerToken(model string) float64 {
	if a == nil {
		return 0
	}
	return a.factsOf(model).BytesPerToken
}

// ReadSpeed is how many tokens per second the backend reads of one chat with whichever of
// models it has loaded, or 0 if it has none of them or does not say.
func (a *Availability) ReadSpeed(models []string) float64 {
	read, _ := a.Speeds(models)
	return read
}

// Speeds is ReadSpeed together with how many tokens per second it writes.
func (a *Availability) Speeds(models []string) (read, write float64) {
	state := a.backendState(backendMaxAge)
	if state == nil {
		return 0, 0
	}
	for _, model := range models {
		if slices.Contains(state.Loaded, strings.ToLower(model)) {
			facts := a.factsOf(model)
			read, write = max(read, facts.ReadTPS), max(write, facts.WriteTPS)
		}
	}
	return read, write
}

// Report returns the backend's last report, or nil if it is too old. It must not be
// changed.
func (a *Availability) Report() *BackendState { return a.backendState(backendMaxAge) }

// IsLoaded reports whether the backend can answer with model now.
func (a *Availability) IsLoaded(model string) bool {
	state := a.backendState(backendMaxAge)
	return state != nil && state.Paused == "" && slices.Contains(state.Loaded, strings.ToLower(model))
}

// RanksRunning reports whether a request's rank also counts against running answers there.
// Otherwise it only orders the backend's waiting line.
func (a *Availability) RanksRunning() bool {
	state := a.backendState(backendMaxAge)
	return state != nil && len(state.PriorityRange) > 0
}

// AllSlots is how many requests the backend runs at once before others have to wait inside
// it, or 0 if that is not known.
func (a *Availability) AllSlots() int64 {
	if state := a.backendState(backendMaxAge); state != nil {
		return state.AllSlots
	}
	return 0
}

// WantListing asks for a new list of the backend's models, because it turned out not to
// have one that it listed.
func (a *Availability) WantListing() {
	if a != nil {
		a.listingWanted.Store(true)
	}
}

// TakeListingWanted reports whether a new list was asked for since the last call.
func (a *Availability) TakeListingWanted() bool {
	return a != nil && a.listingWanted.Swap(false)
}

// noteLoadError replaces what is known about the last failed load of model; nil means that
// there is none.
func (a *Availability) noteLoadError(model string, failed *LoadError) {
	if a.factsOf(model).Error == nil && failed == nil {
		return
	}
	a.updateFacts(a.canonicalOf(model), func(facts *modelFacts) { facts.Error = failed })
}

// canonical returns the model that name, in lower case, is an alias of, or name itself.
func (a *Availability) canonical(name string) string {
	if aliases := a.aliases.Load(); aliases != nil {
		if model, ok := (*aliases)[name]; ok {
			return model
		}
	}
	return name
}

// AliasesOf returns the other names, in lower case, that the backend takes for model.
func (a *Availability) AliasesOf(model string) []string {
	if a == nil {
		return nil
	}
	aliases := a.aliases.Load()
	if aliases == nil {
		return nil
	}
	var names []string
	for alias, name := range *aliases {
		if strings.EqualFold(name, model) {
			names = append(names, alias)
		}
	}
	slices.Sort(names)
	return names
}

// aliasesOf maps the aliases of models to their names, both in lower case. A model's own
// name comes first.
func aliasesOf(models []InstalledModel) map[string]string {
	names := make(map[string]struct{}, len(models))
	for i := range models {
		names[strings.ToLower(models[i].Name)] = struct{}{}
	}
	aliases := make(map[string]string)
	for i := range models {
		for _, alias := range models[i].Aliases {
			alias = strings.ToLower(alias)
			if _, taken := names[alias]; !taken {
				aliases[alias] = strings.ToLower(models[i].Name)
			}
		}
	}
	return aliases
}
