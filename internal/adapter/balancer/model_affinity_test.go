package balancer

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func TestRankSwapCandidates(t *testing.T) {
	now := time.Now()
	hot := func(name string, active, limit int64) swapCandidate {
		return swapCandidate{endpoint: &domain.Endpoint{Name: name}, hot: true, active: active, limit: limit, inUse: active > 0, touched: now}
	}
	empty := func(name string, active, limit int64) swapCandidate {
		return swapCandidate{endpoint: &domain.Endpoint{Name: name}, active: active, limit: limit, touched: now}
	}
	other := func(name string, inUse bool, active, limit int64, idleFor time.Duration) swapCandidate {
		return swapCandidate{endpoint: &domain.Endpoint{Name: name}, occupied: true, inUse: inUse, active: active, limit: limit, touched: now.Add(-idleFor)}
	}
	// A low request differs only where lowWant is set.
	tests := []struct {
		name    string
		in      []swapCandidate
		want    []string
		lowWant []string
	}{
		{"loaded with a free slot", []swapCandidate{empty("e", 0, 2), hot("h", 1, 2), other("o", false, 0, 2, 0)}, []string{"h"}, nil},
		{"nothing loaded before overflowing", []swapCandidate{hot("h", 2, 2), empty("e", 0, 2), other("o", false, 0, 2, 0)}, []string{"e"}, nil},
		{"overflow before evicting an idle model", []swapCandidate{hot("h", 3, 2), empty("e", 2, 2), other("o", false, 0, 2, 0)}, []string{"h"}, []string{"o"}},
		{"evict an idle model past the overflow", []swapCandidate{hot("h", 4, 2), other("o", false, 0, 2, 0), other("u", true, 0, 2, 0)}, []string{"o"}, nil},
		{"share without bound before evicting one in use", []swapCandidate{hot("h", 40, 2), other("u", true, 0, 2, 0)}, []string{"h"}, nil},
		{"least recently used when unavoidable", []swapCandidate{other("a", true, 1, 2, time.Minute), other("b", true, 0, 2, time.Hour)}, []string{"b"}, nil},
		{"ties stay together for priority", []swapCandidate{hot("h1", 0, 0), hot("h2", 9, 0), hot("full", 1, 1)}, []string{"h1", "h2"}, nil},
		{"a slot beats least recently used", []swapCandidate{other("full", true, 2, 2, time.Hour), other("slot", true, 1, 2, 0)}, []string{"slot"}, nil},
		{"loaded nowhere and all full", []swapCandidate{other("a", true, 2, 2, 0), empty("b", 2, 2)}, []string{"a", "b"}, nil},
		{"loaded somewhere and all full", []swapCandidate{hot("h", 9, 2), other("o", true, 2, 2, 0)}, []string{"h"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, low := range []bool{false, true} {
				want := tt.want
				if low && tt.lowWant != nil {
					want = tt.lowWant
				}
				var got []string
				for _, endpoint := range rankSwapCandidates(tt.in, 2, low) {
					got = append(got, endpoint.Name)
				}
				if !slices.Equal(got, want) {
					t.Errorf("low rank %t: got %v, want %v", low, got, want)
				}
			}
		})
	}
}

type swapFleet struct {
	models    *LoadedModels
	selector  *PrioritySelector
	endpoints []*domain.Endpoint
}

// newSwapFleet returns three reporting endpoints in priority order, all empty.
func newSwapFleet() *swapFleet {
	models := NewLoadedModels(2, 10*time.Minute)
	f := &swapFleet{models: models, selector: NewPrioritySelector(NewTestStatsCollector(), WithLoadedModels(models))}
	for i, name := range []string{"a", "b", "c"} {
		endpoint := createPriorityEndpoint(name, 9001+i, domain.StatusHealthy, 100-i)
		endpoint.MaxActive = 2
		endpoint.LoadedModelsURLString = endpoint.URLString + "/running"
		f.endpoints = append(f.endpoints, endpoint)
	}
	f.report()
	return f
}

// report polls every endpoint; models[i] is what endpoint i holds.
func (f *swapFleet) report(models ...string) {
	for i, endpoint := range f.endpoints {
		var loaded []string
		if i < len(models) && models[i] != "" {
			loaded = []string{models[i]}
		}
		f.models.SetLoaded(endpoint.URLString, loaded, time.Now())
	}
}

func (f *swapFleet) pick(t *testing.T, ctx context.Context) string {
	t.Helper()
	endpoint, err := f.selector.Select(ctx, f.endpoints)
	if err != nil {
		t.Fatal(err)
	}
	return endpoint.Name
}

func modelCtx(t *testing.T, model string) context.Context {
	t.Helper()
	return context.WithValue(t.Context(), constants.ContextModelKey, model)
}

func chatCtx(t *testing.T, model string) context.Context {
	t.Helper()
	return constants.WithStickyAffinity(modelCtx(t, model), domain.StickyAffinity{Key: "k-" + model, Source: "test"})
}

func TestLoadedModels_BurstLoadsOnce(t *testing.T) {
	f := newSwapFleet()
	f.report("x", "", "")
	first := f.pick(t, modelCtx(t, "Y"))
	for range 20 {
		if got := f.pick(t, modelCtx(t, "y")); got != first || got != "b" {
			t.Fatalf("burst moved from %s to %s", first, got)
		}
	}
	// b was empty; while it loads y, a report asked for earlier must not undo that.
	f.models.SetLoaded(f.endpoints[1].URLString, nil, time.Now().Add(-time.Second))
	if got := f.pick(t, modelCtx(t, "y")); got != "b" {
		t.Fatalf("a stale report moved the load to %s", got)
	}
}

func TestLoadedModels_InterleavedChatsSettleApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSwapFleet()
		where := map[string]string{"x": f.pick(t, chatCtx(t, "x")), "y": f.pick(t, chatCtx(t, "y"))}
		if where["x"] == where["y"] {
			t.Fatalf("both models went to %s", where["x"])
		}
		for range 10 {
			time.Sleep(time.Minute)
			f.report("x", "y")
			for model, want := range where {
				if got := f.pick(t, chatCtx(t, model)); got != want {
					t.Fatalf("%s moved from %s to %s", model, want, got)
				}
			}
		}
	})
}

func TestLoadedModels_ProtectsModelsInUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSwapFleet()
		f.report("x", "y", "z")
		// Pins bypass Select, so only the observation tells the tracker about them.
		f.selector.ObservePinned(chatCtx(t, "x"), f.endpoints[0])
		f.selector.ObservePinned(chatCtx(t, "y"), f.endpoints[1])

		if got := f.pick(t, modelCtx(t, "new")); got != "c" {
			t.Fatalf("evicted %s, want c, whose model is unused", got)
		}

		time.Sleep(11 * time.Minute)
		f.report("x", "y", "z")
		if got := f.pick(t, modelCtx(t, "other")); got != "a" {
			t.Fatalf("got %s, want a once its protection lapsed", got)
		}
	})
}

func TestLoadedModels_StaleStateIsUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSwapFleet()
		f.report("x", "y")
		if got := f.pick(t, modelCtx(t, "y")); got != "b" {
			t.Fatalf("got %s, want b", got)
		}
		time.Sleep(loadedStateTTL + time.Second)
		if got := f.pick(t, modelCtx(t, "y")); got != "a" {
			t.Fatalf("got %s, want plain priority once reports stopped", got)
		}
	})
}

func TestLoadedModels_ExpectedLoadExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSwapFleet()
		a := f.endpoints[0]
		f.report("x", "y", "z")
		f.pick(t, modelCtx(t, "new")) // goes to a, expected to evict x

		// A busy endpoint may queue the swap, so the expectation holds.
		f.selector.IncrementConnections(a)
		time.Sleep(5 * time.Minute)
		f.report("x", "y", "z")
		if got := f.pick(t, modelCtx(t, "new")); got != "a" {
			t.Fatalf("got %s, want a while the swap is queued", got)
		}

		f.selector.DecrementConnections(a)
		f.report("x", "y", "z")
		if got := f.pick(t, modelCtx(t, "x")); got != "a" {
			t.Fatalf("got %s, want a: the load never happened", got)
		}
	})
}

func TestLoadedModels_AliasNamesPerEndpoint(t *testing.T) {
	f := newSwapFleet()
	f.report("other", "native-b")
	ctx := constants.WithModelAliasMap(modelCtx(t, "alias"), map[string]string{
		f.endpoints[0].URLString: "native-a",
		f.endpoints[1].URLString: "native-b",
		f.endpoints[2].URLString: "native-c",
	})
	if got := f.pick(t, ctx); got != "b" {
		t.Errorf("got %s, want b, which holds its own name for the alias", got)
	}
}

func TestLoadedModels_InactiveWithoutReports(t *testing.T) {
	f := newSwapFleet()
	f.report("x", "y")
	for _, endpoint := range f.endpoints {
		endpoint.LoadedModelsURLString = ""
	}
	if got := f.pick(t, modelCtx(t, "y")); got != "a" {
		t.Errorf("got %s, want plain priority", got)
	}
}

func TestLoadedModels_PinWinsOverLoadedModel(t *testing.T) {
	f := newSwapFleet()
	w := NewStickySessionWrapper(f.selector, defaultStickyConfig())
	w.Start()
	t.Cleanup(w.Stop)

	ctx := chatCtx(t, "x")
	first, err := w.Select(ctx, f.endpoints)
	if err != nil {
		t.Fatal(err)
	}
	f.report("evictor", "x")
	if got, err := w.Select(ctx, f.endpoints); err != nil || got != first {
		t.Fatalf("pin moved from %s to %v, %v", first.Name, got, err)
	}
	// The pinned turn will swap x back in there, so others should expect that.
	if got := f.pick(t, modelCtx(t, "evictor")); got == first.Name {
		t.Errorf("sent the evicted model straight back to %s", got)
	}
}

// choiceCtx is a request any of models may answer on every endpoint of the fleet.
func (f *swapFleet) choiceCtx(t *testing.T, ctx context.Context, models ...string) (context.Context, *domain.ModelChoice) {
	t.Helper()
	candidates := make(map[string][]string)
	for _, endpoint := range f.endpoints {
		candidates[endpoint.URLString] = models
	}
	choice := domain.NewModelChoice(candidates, nil)
	return constants.WithModelChoice(ctx, choice), choice
}

func (f *swapFleet) pickChoice(t *testing.T, ctx context.Context, models ...string) string {
	t.Helper()
	ctx, choice := f.choiceCtx(t, ctx, models...)
	endpoint, err := f.selector.Select(ctx, f.endpoints)
	if err != nil {
		t.Fatal(err)
	}
	model, _ := choice.Model(endpoint.URLString)
	return endpoint.Name + ":" + model
}

func TestModelChoice_PicksEndpointAndModelTogether(t *testing.T) {
	tests := []struct {
		name   string
		loaded []string // on a, b and c
		models []string
		want   string
	}{
		{"loaded secondary beats an empty higher endpoint", []string{"", "Two", ""}, []string{"One", "Two"}, "b:Two"},
		{"loaded primary beats an occupied higher endpoint", []string{"x", "", "One"}, []string{"One", "Two"}, "c:One"},
		{"priority decides between loaded members", []string{"Two", "One", ""}, []string{"One", "Two"}, "a:Two"},
		{"names match without regard to case", []string{"", "TWO", ""}, []string{"One", "Two"}, "b:Two"},
		{"empty endpoint loads the primary", []string{"x", "", ""}, []string{"One", "Two"}, "b:One"},
		{"evicting loads the primary", []string{"x", "y", "z"}, []string{"One", "Two"}, "a:One"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSwapFleet()
			f.report(tt.loaded...)
			if got := f.pickChoice(t, t.Context(), tt.models...); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestModelChoice_FirstLoadedCandidateWinsOnOneEndpoint(t *testing.T) {
	f := newSwapFleet()
	f.models.SetLoaded(f.endpoints[0].URLString, []string{"three", "two"}, time.Now())
	if got := f.pickChoice(t, t.Context(), "one", "two", "three"); got != "a:two" {
		t.Errorf("got %s, want a:two", got)
	}
}

func TestModelChoice_BurstFollowsThePendingLoad(t *testing.T) {
	f := newSwapFleet()
	for range 10 {
		if got := f.pickChoice(t, t.Context(), "one", "two"); got != "a:one" {
			t.Fatalf("got %s, want a:one", got)
		}
	}
	// A request for the load under way counts it as hot although it is not its primary.
	if got := f.pickChoice(t, t.Context(), "two", "one"); got != "a:one" {
		t.Errorf("got %s, want a:one", got)
	}
}

func TestModelChoice_RetryChoosesAgain(t *testing.T) {
	f := newSwapFleet()
	f.report("two", "one", "")
	ctx, choice := f.choiceCtx(t, t.Context(), "one", "two")
	for i, want := range []string{"two", "one"} {
		endpoint, err := f.selector.Select(ctx, f.endpoints[i:])
		if err != nil {
			t.Fatal(err)
		}
		if model, _ := choice.Model(endpoint.URLString); model != want || endpoint != f.endpoints[i] {
			t.Errorf("attempt %d went to %s for %s, want %s", i, endpoint.Name, model, want)
		}
	}
}

func TestModelChoice_PinHoldsEndpointNotModel(t *testing.T) {
	f := newSwapFleet()
	f.report("two", "one", "")
	sticky := NewStickySessionWrapper(f.selector, config.StickySessionConfig{Enabled: true, IdleTTLSeconds: 60, MaxSessions: 10})
	turn := func() string {
		ctx, choice := f.choiceCtx(t, chatCtx(t, "group"), "one", "two")
		endpoint, err := sticky.Select(ctx, f.endpoints)
		if err != nil {
			t.Fatal(err)
		}
		model, _ := choice.Model(endpoint.URLString)
		return endpoint.Name + ":" + model
	}
	for _, step := range []struct{ loaded, want string }{
		{"two", "a:two"},
		{"two", "a:two"},   // pinned: the loaded member, not the primary
		{"one", "a:one"},   // the endpoint changed models under the chat
		{"other", "a:one"}, // nothing suitable loaded: the primary
	} {
		f.report(step.loaded, "one", "")
		if got := turn(); got != step.want {
			t.Errorf("with %s loaded: got %s, want %s", step.loaded, got, step.want)
		}
	}
}

func TestModelChoice_PinnedTurnProtectsTheModelThatAnswered(t *testing.T) {
	f := newSwapFleet()
	f.report("two", "x", "y")
	ctx, _ := f.choiceCtx(t, chatCtx(t, "group"), "one", "two")
	f.selector.ObservePinned(ctx, f.endpoints[0])
	if got := f.pick(t, modelCtx(t, "new")); got != "b" {
		t.Errorf("evicted a model a chat had just used: got %s, want b", got)
	}
}

func TestModelChoice_WithoutLoadedStateUsesThePrimary(t *testing.T) {
	f := newSwapFleet()
	stats := NewTestStatsCollector()
	for _, selector := range []domain.EndpointSelector{
		NewPrioritySelector(stats), NewRoundRobinSelector(stats), NewLeastConnectionsSelector(stats),
	} {
		ctx, choice := f.choiceCtx(t, t.Context(), "one", "two")
		endpoint, err := selector.Select(ctx, f.endpoints)
		if err != nil {
			t.Fatal(err)
		}
		if model, _ := choice.Model(endpoint.URLString); model != "one" {
			t.Errorf("%s: got %s, want one", selector.Name(), model)
		}
	}
}

func TestPrioritySelector_AlongsideModels(t *testing.T) {
	const helper = "Embed-Small"
	fleet := func() *swapFleet {
		f := newSwapFleet()
		f.models = NewLoadedModels(2, 10*time.Minute, helper)
		f.selector = NewPrioritySelector(NewTestStatsCollector(), WithLoadedModels(f.models))
		return f
	}

	t.Run("does not occupy an endpoint", func(t *testing.T) {
		f := fleet()
		f.report(helper)
		if got := f.pick(t, modelCtx(t, "m")); got != "a" {
			t.Errorf("got %s, want a", got)
		}
	})
	t.Run("loads next to a model in use", func(t *testing.T) {
		f := fleet()
		f.report("m", "x", "x")
		f.selector.IncrementConnections(f.endpoints[0])
		if got := f.pick(t, modelCtx(t, helper)); got != "a" {
			t.Errorf("helper: got %s, want a", got)
		}
		if got := f.pick(t, modelCtx(t, "m")); got != "a" {
			t.Errorf("m: got %s, want a, still loaded", got)
		}
	})
	t.Run("stays loaded through a swap", func(t *testing.T) {
		f := fleet()
		f.report("", helper, "")
		f.models.mu.Lock()
		f.models.host(f.endpoints[1].URLString).pending["m"] = time.Now()
		f.models.mu.Unlock()
		if got := f.pick(t, modelCtx(t, helper)); got != "b" {
			t.Errorf("got %s, want b", got)
		}
	})
}

// Two loads between two reports: the report shows the second, and says nothing of the first.
func TestLoadedModels_OvertakenLoad(t *testing.T) {
	loaded := func(f *swapFleet) map[string]bool {
		got := map[string]bool{}
		offers := []FleetOffer{}
		for _, model := range []string{"first", "second"} {
			offers = append(offers, FleetOffer{ID: model, Candidates: map[string][]string{f.endpoints[0].URLString: {model}}})
		}
		for _, model := range f.selector.Fleet(t.Context(), f.endpoints, offers).Models {
			got[model.ID] = *model.Loaded
		}
		return got
	}
	begin := func(f *swapFleet, model string) {
		if got := f.pick(t, modelCtx(t, model)); got != "a" {
			t.Fatalf("picked %s", got)
		}
		f.selector.IncrementConnections(f.endpoints[0])
		time.Sleep(time.Millisecond)
	}
	fleet := func() *swapFleet {
		f := newSwapFleet()
		f.endpoints = f.endpoints[:1]
		f.report("second")
		begin(f, "first")
		return f
	}

	t.Run("believed no longer once nothing runs there", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := fleet()
			f.selector.DecrementConnections(f.endpoints[0])
			begin(f, "second")
			f.selector.DecrementConnections(f.endpoints[0])
			f.report("second")
			if got := loaded(f); got["first"] || !got["second"] {
				t.Errorf("loaded: %v", got)
			}
		})
	})
	t.Run("still expected while a request may wait for it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := fleet()
			begin(f, "second")
			f.report("second")
			if got := loaded(f); !got["first"] {
				t.Errorf("loaded: %v", got)
			}
		})
	})
	t.Run("asked for again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := fleet()
			begin(f, "second")
			f.report("second")
			begin(f, "first")
			for range 3 {
				f.selector.DecrementConnections(f.endpoints[0])
			}
			if got := loaded(f); !got["first"] || got["second"] {
				t.Errorf("a load that was just selected counts, connected or not: %v", got)
			}
		})
	})
	t.Run("a report from before the later request settles nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := fleet()
			f.selector.DecrementConnections(f.endpoints[0])
			asked := time.Now()
			time.Sleep(time.Millisecond)
			begin(f, "second")
			f.selector.DecrementConnections(f.endpoints[0])
			f.models.SetLoaded(f.endpoints[0].URLString, []string{"second"}, asked)
			if got := loaded(f); !got["first"] || !got["second"] {
				t.Errorf("loaded: %v", got)
			}
		})
	})
}
