package balancer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// fiveHosts is a fleet of five reporting hosts that all hold m, with two places each. Without
// the rule it is the fleet as it was before the rule, which is what the benchmark compares
// against rather than reading the cost off an alloc count.
func fiveHosts(b *testing.B, soonest Soonest, rule bool) (*PrioritySelector, []*domain.Endpoint) {
	b.Helper()
	models := NewLoadedModels(2, 10*time.Minute)
	options := []PriorityOption{WithLoadedModels(models), WithQueue()}
	if rule {
		options = append(options, WithSoonest(soonest))
	}
	selector := NewPrioritySelector(NewTestStatsCollector(), options...)
	var endpoints []*domain.Endpoint
	for i := range 5 {
		endpoint := createPriorityEndpoint(fmt.Sprintf("h%d", i), 9101+i, domain.StatusHealthy, 100-i)
		endpoint.MaxActive = 2
		endpoint.LoadedModelsURLString = endpoint.URLString + "/running"
		models.SetLoaded(endpoint.URLString, []string{"m"}, time.Now())
		endpoints = append(endpoints, endpoint)
	}
	return selector, endpoints
}

// BenchmarkSoonest_Choice is the choice among five hosts, once per call, measured from the
// candidates on. The ranks below the urgent ones, and any request for which nothing has been
// measured, must cost nothing more than they did before: the cases named "before the rule" are
// the fleet without the rule installed and without the call, to be read against the others.
func BenchmarkSoonest_Choice(b *testing.B) {
	for _, tt := range []struct {
		name string
		rank int
		// lastOnly measures only the last host, none measures nothing at all.
		lastOnly bool
		none     bool
		// before is the same fleet with no rule to ask.
		before bool
	}{
		{name: "rank 9, all measured", rank: 9},
		{name: "rank 9, nothing measured", rank: 9, none: true},
		{name: "rank 8, all measured", rank: 8},
		{name: "rank 7, all measured", rank: 7},
		{name: "rank 3, all measured", rank: 3},
		{name: "rank 9, before the rule", rank: 9, before: true},
		{name: "rank 7, before the rule", rank: 7, before: true},
	} {
		b.Run(tt.name, func(b *testing.B) {
			speeds := measured{}
			for i := range 5 {
				if !tt.none && !tt.before && (!tt.lastOnly || i == 4) {
					speeds[fmt.Sprintf("h%d", i)] = float64(5 - i)
				}
			}
			selector, endpoints := fiveHosts(b, speeds, !tt.before)
			ctx := claims(context.WithValue(b.Context(), constants.ContextModelKey, "m"), tt.rank)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				selector.loadedModels.mu.Lock()
				now := time.Now()
				candidates := make([]swapCandidate, 0, len(endpoints))
				for _, endpoint := range endpoints {
					candidates = append(candidates, selector.swapCandidate(ctx, selector.loadedModels, endpoint, now))
				}
				picked := rankPlaces(candidates, func(*swapCandidate) bool { return false })
				if !tt.before {
					selector.pickSoonest(ctx, candidates, picked, 2000, "", false)
				}
				selector.loadedModels.mu.Unlock()
			}
		})
	}
}
