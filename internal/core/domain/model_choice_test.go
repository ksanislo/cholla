package domain

import (
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestModelChoice(t *testing.T) {
	c := NewModelChoice(map[string][]string{"a": {"one", "two"}, "b": {"two"}, "none": nil}, map[string]string{"two": "min=x got=y"})

	if got := c.Primaries(); !maps.Equal(got, map[string]string{"a": "one", "b": "two"}) {
		t.Errorf("Primaries() = %v", got)
	}
	if got := c.Models(); !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("Models() = %v", got)
	}
	if model, ok := c.Model("a"); !ok || model != "one" {
		t.Errorf("before a pick: got %q, %v", model, ok)
	}
	c.Pick("a", "two")
	if model, ok := c.Model("a"); !ok || model != "two" {
		t.Errorf("after a pick: got %q, %v", model, ok)
	}
	for _, endpoint := range []string{"none", "unknown"} {
		if model, ok := c.Model(endpoint); ok {
			t.Errorf("%s: got %q, want no model", endpoint, model)
		}
	}
	if c.Degraded("one") != "" || c.Degraded("two") != "min=x got=y" {
		t.Errorf("Degraded() = %q, %q", c.Degraded("one"), c.Degraded("two"))
	}
}

func TestModelChoice_ConcurrentUse(t *testing.T) {
	c := NewModelChoice(map[string][]string{"a": {"one", "two"}}, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				c.Pick("a", "two")
				c.Model("a")
				c.Models()
			}
		})
	}
	wg.Wait()
}

func TestModelChoice_Avoid(t *testing.T) {
	levels := &ModelLevels{Level: map[string]int{"near": 0, "far": 3}}
	choice := NewModelChoice(map[string][]string{"a": {"near", "far"}, "b": {"near"}}, nil).WithLevels(levels).Avoid(map[string][]string{"a": {"near"}, "b": {"near"}})
	is := func(names ...string) func(string) bool {
		return func(model string) bool {
			return slices.Contains(names, model)
		}
	}
	all := func(string) bool { return true }
	model, hot, cost := choice.PickAmong("a", is("near", "far"), all)
	assert.Equal(t, []any{"far", true, 3}, []any{model, hot, cost})
	model, hot, more := choice.PickAmong("b", is("near"), all)
	assert.True(t, hot && model == "near" && more > cost, "better than nothing, but worse than any other")
	model, hot, _ = choice.PickAmong("a", is(), all)
	assert.Equal(t, []any{"near", false}, []any{model, hot}, "the model to load stays the same")
	choice.Keep("near")
	model, _, _ = choice.PickAmong("a", is("near", "far"), all)
	assert.Equal(t, "near", model, "a conversation keeps its model")
}
