package domain

import (
	"context"
	"encoding/json"
	"strings"
)

// RequestFields are the JSON fields that a task gives its requests. They are read-only.
type RequestFields struct {
	// Set holds what is sent when the client did not send it.
	Set map[string]json.RawMessage
	// SetFor holds the same for one model, by its name as the ranking spells it. It comes
	// before Set.
	SetFor map[string]map[string]json.RawMessage
	// Force holds what is sent whatever the client sent.
	Force map[string]json.RawMessage
}

// ForModel returns the values of SetFor that belong to model.
func (f *RequestFields) ForModel(model string) map[string]json.RawMessage {
	plain := func(name string) string { return strings.TrimSuffix(strings.ToLower(name), ":latest") }
	for name, values := range f.SetFor {
		if plain(name) == plain(model) {
			return values
		}
	}
	return nil
}

// RequestTask is what the task that a request names says about how to run it.
type RequestTask struct {
	// Fields are added to the request; nil if there are none.
	Fields *RequestFields
	// Rank replaces the rank that the request claims, unless it is nil.
	Rank *int
	// Enough is set for a request from another Olla, which has settled the model already. It holds
	// what would do here for the task that the client asked for there.
	Enough *ModelChoice
	Name   string
	// PreferHosts names the endpoints to use first, in this order.
	PreferHosts []string
	// Context is how long a request for the task may be, in tokens, or 0 if it does not say.
	Context int64
}

type requestTaskKey struct{}

// WithRequestTask carries the task to where an endpoint is chosen and the request is made
// ready for it.
func WithRequestTask(ctx context.Context, task *RequestTask) context.Context {
	return context.WithValue(ctx, requestTaskKey{}, task)
}

// RequestTaskFrom returns the request's task, or an empty one.
func RequestTaskFrom(ctx context.Context) RequestTask {
	if task, ok := ctx.Value(requestTaskKey{}).(*RequestTask); ok && task != nil {
		return *task
	}
	return RequestTask{}
}
