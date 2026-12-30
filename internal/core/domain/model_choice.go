package domain

import (
	"slices"
	"sync"
)

// ModelChoice holds the models that may answer one request on each endpoint, and the
// one picked for it. The handler fills the candidates and the endpoint selector picks,
// because only the selector knows what an endpoint has loaded. A selector that does not
// pick leaves the first candidate in force.
type ModelChoice struct {
	candidates map[string][]string
	picked     map[string]string
	// degraded describes, by model, how an answer from it falls short of the request.
	degraded map[string]string
	// limited overrides candidates.
	limited map[string][]string
	// mu guards picked and limited: selection may run on another goroutine than the handler.
	mu sync.Mutex
}

// NewModelChoice takes each endpoint URL's candidates in order of preference. Both maps
// are read without a lock, so the caller must not change them afterwards.
func NewModelChoice(candidates map[string][]string, degraded map[string]string) *ModelChoice {
	return &ModelChoice{
		candidates: candidates,
		degraded:   degraded,
		picked:     make(map[string]string, 1),
	}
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
