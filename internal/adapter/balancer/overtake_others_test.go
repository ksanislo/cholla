package balancer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// elsewhere has endpoint i run requests that did not come through here. slots is how many it
// runs at once.
func (g *gate) elsewhere(i int, slots int64, streamed, whole []int) {
	e := g.endpoints[i]
	e.Type = domain.ProfileSaguaro
	if e.Availability == nil {
		e.Availability = domain.NewAvailability(nil, false, 0)
	}
	e.Availability.SetBackend(domain.BackendState{
		At: time.Now(), Loaded: []string{"m"}, Others: int64(len(streamed) + len(whole)), AllSlots: slots, PriorityRange: []int{0, 9},
	})
	ranks := &domain.OtherRanks{At: time.Now()}
	for _, rank := range streamed {
		ranks.Streamed[rank]++
	}
	for _, rank := range whole {
		ranks.Whole[rank]++
	}
	e.Availability.SetOtherRanks(ranks)
}

func TestOvertake_OthersFromElsewhere(t *testing.T) {
	for _, tt := range []struct {
		name     string
		limit    int
		slots    int64
		streamed []int
		whole    []int
		ours     int // running here already, with rank 2
		rank     int
		want     int // go ahead one after the other
	}{
		{name: "both places are theirs", limit: 2, slots: 2, streamed: []int{2, 2}, rank: 5, want: 2},
		{name: "one is as important", limit: 2, slots: 2, streamed: []int{2, 5}, rank: 5, want: 1},
		{name: "both are", limit: 2, slots: 2, streamed: []int{5, 9}, rank: 5},
		{name: "theirs and ours", limit: 2, slots: 2, streamed: []int{2}, ours: 1, rank: 9, want: 2},
		{name: "one of them waits already", limit: 2, slots: 2, streamed: []int{2, 2, 9}, rank: 8, want: 1},
		{name: "one in one piece is not made to wait", limit: 2, slots: 2, streamed: []int{5}, whole: []int{2}, rank: 9},
		{name: "one piece above", limit: 2, slots: 2, streamed: []int{2}, whole: []int{5}, rank: 9, want: 1},
		{name: "our limit is lower than the host's", limit: 1, slots: 2, streamed: []int{2, 2}, rank: 9, want: 1},
		{name: "our limit leaves a slot free", limit: 1, slots: 2, streamed: []int{2}, rank: 9},
		{name: "slots not known", limit: 2, streamed: []int{2, 2}, rank: 9},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, tt.limit)
				g.report("m")
				g.elsewhere(0, tt.slots, nil, nil)
				for range tt.ours {
					g.take(claims(modelCtx(t, "m"), 2), "a")
				}
				g.elsewhere(0, tt.slots, tt.streamed, tt.whole)

				offers := []FleetOffer{{ID: "m", Candidates: map[string][]string{g.endpoints[0].URLString: {"m"}}}}
				var told int
				if byRank := g.selector.Fleet(t.Context(), g.endpoints[:1], offers).Models[0].Overtake; byRank != nil {
					told = byRank[tt.rank]
				}
				if told != tt.want {
					t.Errorf("another Olla is told %d, want %d", told, tt.want)
				}
				// All at once: each of them counts for the next.
				var mu sync.Mutex
				var all sync.WaitGroup
				got := 0
				for range 6 {
					all.Go(func() {
						if _, err := g.Admit(claims(modelCtx(t, "m"), tt.rank), &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
							mu.Lock()
							got++
							mu.Unlock()
						}
					})
				}
				all.Wait()
				if got != tt.want {
					t.Errorf("%d went ahead, want %d", got, tt.want)
				}
			})
		})
	}
}

// Somebody else's answer is only made to wait when nothing is free.
func TestOvertake_OthersAfterFreePlaces(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 1)
		g.report("m", "m")
		g.elsewhere(0, 1, []int{2}, nil)
		g.elsewhere(1, 1, nil, nil)
		urgent := func() context.Context { return claims(modelCtx(t, "m"), 9) }
		g.take(urgent(), "b")
		g.take(urgent(), "a")
		g.refused(urgent(), 503)
	})
}

func TestOvertake_OthersCountForTheClientsLimit(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 2)
		g.report("m")
		g.elsewhere(0, 2, []int{2, 2}, nil)
		ctx := claims(as(modelCtx(t, "m"), &domain.Client{Name: "c", MaxConcurrent: 1}), 9)
		g.take(ctx, "a")
		if _, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
			t.Error("max_concurrent is a hard limit")
		}
	})
}
