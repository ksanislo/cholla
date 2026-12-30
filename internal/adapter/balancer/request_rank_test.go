package balancer

import (
	"context"
	"testing"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func rankCtx(ctx context.Context, band domain.RankBand) context.Context {
	return constants.WithRequestRank(ctx, domain.RequestRank{Band: band})
}

func TestPrioritySelector_RankBands(t *testing.T) {
	// The endpoints are a, b and c from highest to lowest priority, each limited to 2.
	tests := []struct {
		name            string
		loaded          []string // nil: no endpoint reports its models
		active          [3]int
		wantLow, wantUp string // wantUp is for normal, high and unranked requests
	}{
		{"plain, slots free", nil, [3]int{2, 0, 0}, "b", "b"},
		{"plain, all full", nil, [3]int{2, 2, 2}, "c", "a"},
		{"loaded and free", []string{"m", "m", "m"}, [3]int{0, 0, 0}, "a", "a"},
		{"no overflow for low", []string{"m", "x", "x"}, [3]int{2, 0, 2}, "b", "a"},
		{"low evicts an idle model", []string{"m", "x", "x"}, [3]int{2, 1, 0}, "c", "a"},
		{"low spares models in use", []string{"m", "x", "x"}, [3]int{2, 1, 1}, "a", "a"},
		{"low shares the lowest endpoint with the model", []string{"m", "m", "x"}, [3]int{2, 2, 1}, "b", "a"},
		{"low evicts one in use when loaded nowhere", []string{"x", "x", "x"}, [3]int{2, 2, 1}, "c", "c"},
		{"all full, loaded on top", []string{"m", "x", "x"}, [3]int{4, 2, 2}, "a", "a"},
		{"all full, loaded nowhere", []string{"x", "x", "x"}, [3]int{2, 2, 2}, "c", "a"},
	}
	for _, tt := range tests {
		for band, want := range map[domain.RankBand]string{
			"":                    tt.wantUp,
			domain.RankBandLow:    tt.wantLow,
			domain.RankBandNormal: tt.wantUp,
			domain.RankBandHigh:   tt.wantUp,
		} {
			t.Run(tt.name+"/"+string(band), func(t *testing.T) {
				f := newSwapFleet()
				f.report(tt.loaded...)
				for i, endpoint := range f.endpoints {
					if tt.loaded == nil {
						endpoint.LoadedModelsURLString = ""
					}
					for range tt.active[i] {
						f.selector.IncrementConnections(endpoint)
					}
				}
				ctx := modelCtx(t, "m")
				if band != "" {
					ctx = rankCtx(ctx, band)
				}
				if got := f.pick(t, ctx); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			})
		}
	}
}

func TestPrioritySelector_LowRankSharesLowestTier(t *testing.T) {
	f := newSwapFleet()
	f.endpoints[1].Priority = f.endpoints[2].Priority
	for _, endpoint := range f.endpoints {
		endpoint.LoadedModelsURLString = ""
		f.selector.IncrementConnections(endpoint)
		f.selector.IncrementConnections(endpoint)
	}
	seen := map[string]bool{}
	for range 200 {
		seen[f.pick(t, rankCtx(t.Context(), domain.RankBandLow))] = true
	}
	if !seen["b"] || !seen["c"] || seen["a"] {
		t.Errorf("got %v, want b and c only", seen)
	}
}

func TestPrioritySelector_PinWinsAtEveryRank(t *testing.T) {
	f := newSwapFleet()
	w := NewStickySessionWrapper(f.selector, defaultStickyConfig())
	w.Start()
	t.Cleanup(w.Stop)

	if _, err := w.Select(chatCtx(t, "m"), f.endpoints); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.selector.IncrementConnections(f.endpoints[0])
	}
	for _, band := range []domain.RankBand{domain.RankBandLow, domain.RankBandNormal, domain.RankBandHigh} {
		got, err := w.Select(rankCtx(chatCtx(t, "m"), band), f.endpoints)
		if err != nil || got.Name != "a" {
			t.Errorf("%s: got %v, %v, want the pinned a", band, got, err)
		}
	}
}
