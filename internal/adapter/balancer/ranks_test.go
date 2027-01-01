package balancer

import (
	"slices"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// The lines of the table in docs/content/concepts/ranks.md.
func TestRanks_AsDocumented(t *testing.T) {
	// a has one place, taken by running, and b has one that is free or taken by the same.
	for _, tt := range []struct {
		name          string
		running       int
		bFull         bool
		older         bool
		seven, eight  string // where a request of that rank goes, or "" if it waits
		nine, plainly string // plainly is rank 8 without a list of hosts
	}{
		{name: "a free place elsewhere", running: 5, seven: "b", eight: "a", nine: "a", plainly: "b"},
		{name: "everything full", running: 5, bFull: true, seven: "a", eight: "a", nine: "a", plainly: "a"},
		{name: "full of rank 7", running: 7, bFull: true, eight: "a", nine: "a", plainly: "a"},
		{name: "full of rank 8", running: 8, bFull: true, nine: "a"},
		{name: "full of rank 9", running: 9, bFull: true},
		{name: "full, an older host", running: 5, bFull: true, older: true, eight: "a", nine: "a", plainly: "a"},
	} {
		for name, ask := range map[string]struct {
			rank  int
			hosts []string
			want  string
		}{
			"7": {7, []string{"a"}, tt.seven}, "8": {8, []string{"a"}, tt.eight}, "9": {9, []string{"a"}, tt.nine}, "8 without a list": {8, nil, tt.plainly},
		} {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				inBubble(t, func(t *testing.T) {
					g := newGate(t, queueConfig(), false, 1, 1)
					g.report("m", "m")
					g.saguaro(0, !tt.older, 0)
					g.saguaro(1, !tt.older, 0)
					g.take(claims(modelCtx(t, "m"), tt.running), "a")
					if tt.bFull {
						g.take(claims(modelCtx(t, "m"), tt.running), "b")
					}
					got := ""
					if place, err := g.Admit(voice(t, ask.rank, ask.hosts...), &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
						got = place.Endpoint.Name
					}
					if got != ask.want {
						t.Errorf("went to %q, want %q", got, ask.want)
					}
				})
			})
		}
	}
}

func TestRanks_LineAsDocumented(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		ctx := modelCtx(t, "m")
		first := g.take(ctx, "a")
		got := g.waitAll(time.Second, ranked(ctx, 0), ranked(ctx, 7), ctx, ranked(ctx, 8), ranked(ctx, 9), ranked(ctx, 5))
		first.Release()
		if all := order(got, 6); !slices.Equal(all, []int{4, 3, 1, 2, 5, 0}) {
			t.Errorf("order %v, want 9, 8, 7, then the one that says nothing like 5, and 0 last", all)
		}
		time.Sleep(2 * time.Second)
	})
}

// "Others have waited for a host for long": who has its turn first when a place becomes free.
func TestRanks_WaitAsDocumented(t *testing.T) {
	for _, tt := range []struct {
		waited   int
		passedBy []int // of those that come nine minutes later
	}{
		{0, []int{7, 8, 9}}, {5, []int{7, 8, 9}}, {6, []int{7, 8, 9}}, {7, []int{8, 9}}, {8, []int{9}}, {9, nil},
	} {
		for comes := range domain.MaxRank + 1 {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 1)
				ctx := modelCtx(t, "m")
				first := g.take(ctx, "a")
				old := g.waitAll(time.Second, ranked(ctx, tt.waited))
				time.Sleep(9 * time.Minute)
				young := g.waitAll(time.Second, ranked(ctx, comes))
				first.Release()
				time.Sleep(500 * time.Millisecond)
				if passed := len(young) == 1 && len(old) == 0; passed != slices.Contains(tt.passedBy, comes) {
					t.Errorf("a new %d came before a %d that had waited for nine minutes: %t", comes, tt.waited, passed)
				}
				time.Sleep(3 * time.Second)
			})
		}
	}
}
