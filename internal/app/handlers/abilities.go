package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/domain"
)

func (a *Application) anyHost(ctx context.Context, matches func(said *domain.Availability) bool) bool {
	if a.repository == nil {
		return false
	}
	endpoints, err := a.repository.GetAll(ctx)
	return err == nil && slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return matches(e.Availability) })
}

// lacks reports whether model on endpoint cannot do all that is needed. The host's own word
// counts before the ranking's list, which covers what the host does not say.
func (r *contextRoom) lacks(endpoint *domain.Endpoint, model string) bool {
	return slices.ContainsFunc(r.needs, func(need string) bool {
		if can, known := endpoint.Availability.Can(model, need); known {
			return !can
		}
		return r.listed != nil && r.listed(model, []string{need})
	})
}

// noThinkingFor returns whether a request asks a model not to think, or nil when no host has
// a model that always does and it makes no difference.
func (a *Application) noThinkingFor(r *http.Request, task *domain.RequestTask) func(model string) bool {
	if !a.anyHost(r.Context(), func(said *domain.Availability) bool {
		return said.AnyFacts(func(t *domain.ModelTraits) bool { return t.Thinking == domain.ThinkingAlways })
	}) {
		return nil
	}
	body := a.bufferBody(r)
	sent, said := thinkingOff(func(name string) gjson.Result { return gjson.GetBytes(body, name) })
	fields := &domain.RequestFields{}
	if task != nil && task.Fields != nil {
		fields = task.Fields
	}
	// In the order in which the fields of a task and a request replace each other.
	return func(model string) bool {
		if off, forced := thinkingOff(fieldOf(fields.Force)); forced {
			return off
		}
		if said {
			return sent
		}
		if off, set := thinkingOff(fieldOf(fields.ForModel(model))); set {
			return off
		}
		off, _ := thinkingOff(fieldOf(fields.Set))
		return off
	}
}

func fieldOf(values map[string]json.RawMessage) func(name string) gjson.Result {
	return func(name string) gjson.Result {
		field, inner, nested := strings.Cut(name, ".")
		value := gjson.ParseBytes(values[field])
		if nested {
			return value.Get(inner)
		}
		return value
	}
}

// thinkingOff reads the fields by which the different APIs turn thinking on or off. said is
// false if none of them is there.
func thinkingOff(field func(name string) gjson.Result) (off, said bool) {
	for _, name := range []string{"chat_template_kwargs.enable_thinking", "think"} {
		if value := field(name); value.IsBool() {
			return !value.Bool(), true
		}
	}
	for _, name := range []string{"reasoning_effort", "reasoning.effort", "think"} {
		if value := field(name); value.Type == gjson.String {
			return strings.EqualFold(value.Str, "none"), true
		}
	}
	if value := field("thinking.type"); value.Type == gjson.String {
		return strings.EqualFold(value.Str, "disabled"), true
	}
	return false, false
}

// alwaysThinking lists, by endpoint, the models that would think although the request asks
// them not to.
func alwaysThinking(endpoints []*domain.Endpoint, candidates map[string][]string, unwanted func(model string) bool) map[string][]string {
	if unwanted == nil {
		return nil
	}
	found := make(map[string][]string)
	for _, endpoint := range endpoints {
		for _, model := range candidates[endpoint.URLString] {
			if endpoint.Availability.AlwaysThinks(model) && unwanted(model) {
				found[endpoint.URLString] = append(found[endpoint.URLString], model)
			}
		}
	}
	return found
}
