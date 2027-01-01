package domain

import (
	"math"
	"slices"
	"sync"
	"time"
)

// ModelChoice holds the models that may answer one request on each endpoint, and the
// one picked for it. The handler fills the candidates and the endpoint selector picks,
// because only the selector knows what an endpoint has loaded. A selector that does not
// pick leaves the first candidate in force.
type ModelChoice struct {
	*choiceState
	candidates map[string][]string
	// degraded describes, by model, how an answer from it falls short of the request.
	degraded map[string]string
	// limited overrides candidates.
	limited map[string][]string
	// levels is set when the models differ in how well they suit the request.
	levels *ModelLevels
	// avoided lists, by endpoint, loaded models that suit the request less than any other.
	avoided map[string][]string
	// better is set for the part of a choice that NamedFirst returns.
	better *ModelChoice
	// whole is the choice that this one is a part of, or nil.
	whole *ModelChoice
	// part is set if candidates lacks endpoints that the whole choice has.
	part bool
}

// choiceState is what a choice and the parts of it have in common.
type choiceState struct {
	picked map[string]string
	// kept is the model that answered the conversation before.
	kept string
	// mu guards everything in a ModelChoice but candidates and degraded: selection may run on
	// another goroutine than the handler.
	mu sync.Mutex
}

// NewModelChoice takes each endpoint URL's candidates in order of preference. Both maps
// are read without a lock, so the caller must not change them afterwards.
func NewModelChoice(candidates map[string][]string, degraded map[string]string) *ModelChoice {
	return &ModelChoice{
		candidates:  candidates,
		degraded:    degraded,
		choiceState: &choiceState{picked: make(map[string]string, 1)},
	}
}

// ModelLevels says how the models of a choice compare. Without it, any loaded one is as
// good as another.
type ModelLevels struct {
	// SwapProtect replaces how long a model is kept after a chat's turn, if set.
	SwapProtect *time.Duration
	// Level is how far a model is above what the request needs, 0 for good enough.
	Level map[string]int
	// Named is the model that the request asks for by its name. The others, all of a level above
	// 0, may only answer when that one has no free place and no endpoint can load it.
	Named string
	// Floor is the worst tier that is good enough, counted from 0 for the best.
	Floor int
	// Loadable is the highest level that may be loaded; a higher one has to be loaded already.
	Loadable int
	// PreferBest prefers a better model over a nearer one among those loaded.
	PreferBest bool
}

// WithLevels adds levels to a new choice. The caller must not change them afterwards.
func (c *ModelChoice) WithLevels(levels *ModelLevels) *ModelChoice {
	c.levels = levels
	return c
}

// Avoid makes models, listed by endpoint, the last ones to use among those loaded. The caller
// must not change them afterwards.
func (c *ModelChoice) Avoid(models map[string][]string) *ModelChoice {
	c.avoided = models
	return c
}

// NamedFirst returns the part of the choice that has only the model which the request names, or
// the whole if it names none or no endpoint is left for that one. For an endpoint without the model
// the part has no candidates. Better has the rest.
func (c *ModelChoice) NamedFirst() *ModelChoice {
	levels := c.Levels()
	if levels == nil || levels.Named == "" || c.part {
		return c
	}
	part := func(wanted func(model string) bool) *ModelChoice {
		p := &ModelChoice{choiceState: c.choiceState, candidates: make(map[string][]string, len(c.candidates)), degraded: c.degraded, whole: c, part: true}
		for url := range c.candidates {
			if models := slices.DeleteFunc(slices.Clone(c.Candidates(url)), func(m string) bool { return !wanted(m) }); len(models) > 0 {
				p.candidates[url] = models
			}
		}
		return p
	}
	named := part(func(model string) bool { return model == levels.Named })
	if len(named.candidates) == 0 {
		return c
	}
	others := *levels
	others.Loadable = -1
	named.better = part(func(model string) bool { return model != levels.Named }).WithLevels(&others).Avoid(c.avoided)
	return named
}

// Enough returns all models that would do for the request on endpointURL, whichever part of the
// choice c is.
func (c *ModelChoice) Enough(endpointURL string) []string {
	if c.whole != nil {
		c = c.whole
	}
	return c.Candidates(endpointURL)
}

// HostsWith returns the URLs of the endpoints that the request, whichever part of its choice c is,
// could ask for model.
func (c *ModelChoice) HostsWith(model string) []string {
	if c.whole != nil {
		c = c.whole
	}
	var urls []string
	for url := range c.candidates {
		if slices.Contains(c.Candidates(url), model) {
			urls = append(urls, url)
		}
	}
	return urls
}

// Better returns what may answer instead of the named model, where it is loaded already. It is
// nil if nothing may.
func (c *ModelChoice) Better() *ModelChoice {
	if c == nil || c.better == nil || len(c.better.candidates) == 0 {
		return nil
	}
	return c.better
}

// Lacks reports whether the choice is the part of another one and has nothing for endpointURL.
func (c *ModelChoice) Lacks(endpointURL string) bool {
	return c != nil && c.part && len(c.candidates[endpointURL]) == 0
}

// avoidedCost is more than any number of levels.
const avoidedCost = 1 << 20

// Levels returns nil when the choice has none.
func (c *ModelChoice) Levels() *ModelLevels {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.levels
}

// AllowLoading lets models up to level be loaded, for when nothing below it will do.
func (c *ModelChoice) AllowLoading(level int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.levels != nil && level > c.levels.Loadable {
		raised := *c.levels
		raised.Loadable = level
		c.levels = &raised
	}
}

// Keep prefers the model that answered the conversation so far.
func (c *ModelChoice) Keep(model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kept = model
}

// IsKept reports whether model answered the conversation before.
func (c *ModelChoice) IsKept(model string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return model != "" && c.kept == model
}

// PickAmong returns the model to ask endpointURL for, given which ones it has loaded. The
// name is empty when none is loaded and none may be loaded, which mayLoad has a say in. cost
// compares the loaded models of several endpoints, lower being better.
func (c *ModelChoice) PickAmong(endpointURL string, loaded, mayLoad func(model string) bool) (model string, hot bool, cost int) {
	candidates := c.Candidates(endpointURL)
	if len(candidates) == 0 {
		return "", false, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range candidates {
		if !loaded(name) {
			continue
		}
		own := c.cost(name)
		if name != c.kept && slices.Contains(c.avoided[endpointURL], name) {
			own += avoidedCost
		}
		if !hot || own < cost {
			model, hot, cost = name, true, own
		}
	}
	if hot {
		return model, true, cost
	}
	if c.levels == nil {
		return candidates[max(0, slices.IndexFunc(candidates, mayLoad))], false, 0
	}
	for _, name := range candidates {
		if c.levels.Level[name] <= c.levels.Loadable && mayLoad(name) && (model == "" || name == c.kept) {
			model = name
		}
	}
	return model, false, 0
}

// cost is the same for all models without levels, so that the first one wins.
func (c *ModelChoice) cost(model string) int {
	switch {
	case c.levels == nil:
		return 0
	case model == c.kept:
		return math.MinInt
	case c.levels.PreferBest:
		return -c.levels.Level[model]
	}
	return c.levels.Level[model]
}

// AsGood reports whether model is at least as good for the request as another one.
func (c *ModelChoice) AsGood(model, other string) bool {
	levels := c.Levels()
	return levels == nil || model == other || levels.Level[model] >= levels.Level[other]
}

// Loadable reports whether model may be asked for where it is not loaded.
func (c *ModelChoice) Loadable(model string) bool {
	levels := c.Levels()
	return levels == nil || levels.Level[model] <= levels.Loadable
}

// Cost is what PickAmong compares.
func (c *ModelChoice) Cost(model string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cost(model)
}

// Candidates returns the models endpointURL may be asked for, most preferred first.
func (c *ModelChoice) Candidates(endpointURL string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if models, ok := c.limited[endpointURL]; ok {
		return models
	}
	return c.candidates[endpointURL]
}

// Limit narrows endpointURL's candidates to models.
func (c *ModelChoice) Limit(endpointURL string, models []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limited == nil {
		c.limited = make(map[string][]string, 1)
	}
	c.limited[endpointURL] = models
}

// LimitTo leaves nothing for any endpoint but these.
func (c *ModelChoice) LimitTo(endpoints []*Endpoint) {
	for url := range c.candidates {
		if !slices.ContainsFunc(endpoints, func(e *Endpoint) bool { return e.URLString == url }) {
			c.Limit(url, nil)
		}
	}
}

// Pick records the model endpointURL will be asked for.
func (c *ModelChoice) Pick(endpointURL, model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.picked[endpointURL] = model
}

// Model returns the model endpointURL is to be asked for. ok is false when it has none.
func (c *ModelChoice) Model(endpointURL string) (model string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if model, ok = c.picked[endpointURL]; ok {
		return model, true
	}
	models, narrowed := c.limited[endpointURL]
	if !narrowed {
		models = c.candidates[endpointURL]
	}
	if len(models) > 0 {
		return models[0], true
	}
	return "", false
}

// Primaries maps each endpoint to its most preferred model.
func (c *ModelChoice) Primaries() map[string]string {
	primaries := make(map[string]string, len(c.candidates))
	for endpointURL, models := range c.candidates {
		if len(models) > 0 {
			primaries[endpointURL] = models[0]
		}
	}
	return primaries
}

// Models returns every candidate once, sorted.
func (c *ModelChoice) Models() []string {
	var all []string
	for _, models := range c.candidates {
		all = append(all, models...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// Degraded describes how an answer from model falls short, or is empty if it does not.
func (c *ModelChoice) Degraded(model string) string {
	return c.degraded[model]
}
