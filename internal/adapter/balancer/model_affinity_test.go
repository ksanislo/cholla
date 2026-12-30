package balancer

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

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
		{"share without bound before evicting one in use", []swapCandidate{hot("h", 40, 2), other("u", true, 0, 2, 0)}, []string{"h"}, []string{"u"}},
		{"least recently used when unavoidable", []swapCandidate{other("a", true, 1, 2, time.Minute), other("b", true, 0, 2, time.Hour)}, []string{"b"}, nil},
		{"ties stay together for priority", []swapCandidate{hot("h1", 0, 0), hot("h2", 9, 0), hot("full", 1, 1)}, []string{"h1", "h2"}, nil},
		{"a slot beats least recently used", []swapCandidate{other("full", true, 2, 2, time.Hour), other("slot", true, 1, 2, 0)}, []string{"slot"}, nil},
		{"loaded nowhere and all full", []swapCandidate{other("a", true, 2, 2, 0), empty("b", 2, 2)}, []string{"a", "b"}, nil},
		{"loaded somewhere and all full", []swapCandidate{hot("h", 9, 2), other("o", true, 2, 2, 0)}, []string{"h"}, []string{"h", "o"}},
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
