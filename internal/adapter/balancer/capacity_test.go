package balancer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// says gives an endpoint a report about the model it has loaded.
func says(e *domain.Endpoint, model string, slots int64, use *domain.ContextUse) {
	if e.Availability == nil {
		e.Availability = domain.NewAvailability(nil, false, 0)
	}
	e.Availability.SetBackend(domain.BackendState{
		At: time.Now(), Loaded: []string{model}, Slots: map[string]int64{model: slots}, ContextUse: use,
	})
}

func TestEqualPriorityFillsByShare(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 12, 12)
		g.endpoints[0].Priority, g.endpoints[1].Priority = 100, 100
		g.report("m", "m")
		says(g.endpoints[0], "m", 16, nil) // the configured 12 is less
		says(g.endpoints[1], "m", 2, nil)
		got := map[string]int{}
		first := ""
		for i := range 7 {
			// One after the other without a report in between, as in a burst.
			place, err := g.admit(modelCtx(t, "m"))
			if err != nil {
				t.Fatal(err)
			}
			got[place.Endpoint.Name]++
			if i < 2 {
				first += place.Endpoint.Name
			}
		}
		if first != "ab" && first != "ba" {
			t.Errorf("the first two went to %s", first)
		}
		if got["a"] < 5 || got["b"] < 1 || got["b"] > 2 {
			t.Errorf("got %v, want about 6 to 1", got)
		}
	})
}

func TestLeastBusy(t *testing.T) {
	for _, tt := range []struct {
		name   string
		active []int64
		limits []int
		want   string
	}{
		{name: "the smaller share, not the smaller number", active: []int64{5, 0}, limits: []int{12, 2}, want: "b"},
		{name: "share over number", active: []int64{4, 1}, limits: []int{12, 2}, want: "a"},
		{name: "equal shares", active: []int64{6, 1}, limits: []int{12, 2}, want: "b"},
		{name: "equal shares, the smaller first in the list", active: []int64{1, 6}, limits: []int{2, 12}, want: "a"},
		{name: "equal shares of equal size", active: []int64{1, 1}, limits: []int{2, 2}, want: "ab"},
		{name: "all idle", active: []int64{0, 0}, limits: []int{12, 2}, want: "ab"},
		{name: "an unknown limit", active: []int64{5, 0}, limits: []int{12, 0}, want: "ab"},
	} {
		p, endpoints, got := NewPrioritySelector(NewTestStatsCollector()), []*domain.Endpoint{}, ""
		for i, name := range []string{"a", "b"} {
			e := createPriorityEndpoint(name, 9100+i, domain.StatusHealthy, 100)
			e.MaxActive = tt.limits[i]
			e.Availability = domain.NewAvailability(nil, false, 0)
			e.Availability.SetBackend(domain.BackendState{At: time.Now(), Others: tt.active[i]})
			endpoints = append(endpoints, e)
		}
		for _, e := range p.leastBusy(endpoints, wantedModel(t.Context())) {
			got += e.Name
		}
		if got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestLoadedModelComesBeforeShare(t *testing.T) {
	g := newGate(t, queueConfig(), false, 4, 4)
	g.endpoints[0].Priority, g.endpoints[1].Priority = 100, 100
	g.report("m", "")
	for range 4 {
		g.take(modelCtx(t, "m"), "a")
	}
	g.take(modelCtx(t, "m"), "b")
}

func TestLimitFollowsTheModel(t *testing.T) {
	g := newGate(t, queueConfig(), false, 4)
	a := g.endpoints[0]
	a.ReservedSlots = 3
	g.report("big")
	says(a, "big", 2, nil)
	g.take(ranked(modelCtx(t, "big"), 1), "a").Release() // one place is always left
	first, second := g.take(modelCtx(t, "big"), "a"), g.take(modelCtx(t, "big"), "a")
	noWait := func(model string) error {
		_, err := g.Admit(modelCtx(t, model), &domain.Ticket{NoWait: true}, g.endpoints)
		return err
	}
	if _, ok := errors.AsType[*domain.AdmissionError](noWait("big")); !ok {
		t.Error("a third request got a place")
	}
	first.Release()
	second.Release()
	g.report("small")
	says(a, "small", 1, nil)
	g.take(modelCtx(t, "small"), "a")
	if noWait("small") == nil {
		t.Error("the limit did not follow the model")
	}
}

func TestContextMemoryIsShared(t *testing.T) {
	g := newGate(t, queueConfig(), false, 8, 8)
	a := g.endpoints[0]
	g.report("m", "m")
	use := func(active int64) { says(a, "m", 8, &domain.ContextUse{AsOf: time.Now(), Total: 1000, Active: active}) }
	place := func(tokens int64) *domain.Place {
		t.Helper()
		got, err := g.Admit(modelCtx(t, "m"), &domain.Ticket{NoWait: true, Tokens: tokens}, g.endpoints)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := func(tokens int64, name, why string) *domain.Place {
		t.Helper()
		got := place(tokens)
		if got.Endpoint.Name != name {
			t.Errorf("%s: got %s, want %s", why, got.Endpoint.Name, name)
		}
		return got
	}
	use(0)
	want(5000, "a", "an empty host judges for itself").Release()
	use(600)
	want(500, "b", "too long for what is left").Release()
	want(0, "a", "an unknown length").Release()
	first := want(300, "a", "a shorter one")
	want(200, "b", "one that the report cannot know of counts").Release()
	first.Release()
	want(200, "a", "until it ends").Release()

	// Nothing else is up, so the request waits for the memory rather than for a slot.
	g.set("b", true)
	ctx, cancel := context.WithTimeout(modelCtx(t, "m"), 5*time.Second)
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		use(100)
	}()
	got, err := g.Admit(ctx, &domain.Ticket{Tokens: 500}, g.endpoints)
	if err != nil || got.Endpoint.Name != "a" {
		t.Errorf("got %v, %v", got, err)
	}
}
