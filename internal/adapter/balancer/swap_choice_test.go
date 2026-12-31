package balancer

import (
	"slices"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

func TestIdleWithSlot(t *testing.T) {
	names := func(endpoints []*domain.Endpoint) (names []string) {
		for _, e := range endpoints {
			names = append(names, e.Name)
		}
		return names
	}
	host := func(name string, change func(*swapCandidate)) swapCandidate {
		c := swapCandidate{endpoint: &domain.Endpoint{Name: name}, occupied: true, limit: 1, idle: 5 * time.Minute}
		change(&c)
		return c
	}
	for _, tt := range []struct {
		name   string
		change [2]func(*swapCandidate)
		want   []string
	}{
		{"longest idle", [2]func(*swapCandidate){func(c *swapCandidate) { c.idle = 9 * time.Minute }, func(c *swapCandidate) { c.loadTime = 1 }}, []string{"a"}},
		{"then quicker", [2]func(*swapCandidate){func(c *swapCandidate) { c.loadTime = 3 }, func(c *swapCandidate) { c.loadTime = 2 }}, []string{"b"}},
		{"one does not say", [2]func(*swapCandidate){func(*swapCandidate) {}, func(c *swapCandidate) { c.loadTime = 2 }}, []string{"a", "b"}},
		{"not the last of a task", [2]func(*swapCandidate){func(c *swapCandidate) { c.idle, c.lastOfTask = time.Hour, true }, func(*swapCandidate) {}}, []string{"b"}},
		{"unless no other can", [2]func(*swapCandidate){func(c *swapCandidate) { c.lastOfTask = true }, func(c *swapCandidate) { c.inUse = true }}, []string{"a"}},
		{"none in use", [2]func(*swapCandidate){func(c *swapCandidate) { c.inUse = true }, func(c *swapCandidate) { c.active = 1 }}, nil},
	} {
		if got := names(idleWithSlot([]swapCandidate{host("a", tt.change[0]), host("b", tt.change[1])})); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestMarkLastOfTask(t *testing.T) {
	l, now := NewLoadedModels(0, 0), time.Now()
	l.SetTasks([][]string{{"Mid", "Big"}})
	l.SetLoaded("a", []string{"big"}, now)
	l.SetLoaded("b", []string{"mid"}, now)
	a, b := &domain.Endpoint{URLString: "a"}, &domain.Endpoint{URLString: "b"}
	last := func(model string, live ...*domain.Endpoint) bool {
		candidates := []swapCandidate{{endpoint: a, occupied: true, model: model}}
		l.markLastOfTask(candidates, live, time.Now())
		return candidates[0].lastOfTask
	}
	if last("small", a, b) || !last("small", a) || last("mid", a) {
		t.Error("a is the last one only while b is away and the new model does not serve the task")
	}
}
