package balancer

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func claims(ctx context.Context, rank int) context.Context {
	return constants.WithRequestRank(ctx, domain.RequestRank{Rank: rank, Claimed: true})
}

// saguaro makes endpoint i one that holds m. New ones apply ranks to running answers.
func (g *gate) saguaro(i int, isNew bool, others int64) {
	e := g.endpoints[i]
	e.Type = domain.ProfileSaguaro
	if e.Availability == nil {
		e.Availability = domain.NewAvailability(nil, false, 0)
	}
	state := domain.BackendState{At: time.Now(), Loaded: []string{"m"}, Others: others, AllSlots: int64(e.MaxActive)}
	if isNew {
		state.PriorityRange = []int{0, 9}
	}
	e.Availability.SetBackend(state)
}

func TestOvertake_Counts(t *testing.T) {
	for _, tt := range []struct {
		name    string
		running []int // ranks that take the place of others count in this order
		others  int64
		rank    int
		isOld   bool
		want    bool
	}{
		{name: "higher", running: []int{2, 5}, rank: 8, want: true},
		{name: "equal", running: []int{8, 8}, rank: 8},
		{name: "lower", running: []int{8, 8}, rank: 3},
		{name: "0 counts as 1", running: []int{0, 0}, rank: 1},
		{name: "above 0", running: []int{0, 5}, rank: 2, want: true},
		{name: "the only lower one waits already", running: []int{2, 9, 9}, rank: 8},
		{name: "another lower one is left", running: []int{2, 5, 9}, rank: 8, want: true},
		{name: "one that overtook is overtaken", running: []int{2, 8, 8}, rank: 9, want: true},
		{name: "others have an unknown rank", running: []int{9}, others: 1, rank: 9},
		{name: "one of ours among others", running: []int{2}, others: 1, rank: 9, want: true},
		{name: "more waits there than we could displace", running: []int{2}, others: 3, rank: 9},
		{name: "older host, urgent", running: []int{5, 7}, rank: 8, isOld: true, want: true},
		{name: "older host, not urgent", running: []int{1, 1}, rank: 7, isOld: true},
		{name: "older host, among urgent ones", running: []int{8, 8}, rank: 9, isOld: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 2)
				g.report("m")
				g.saguaro(0, !tt.isOld, 0)
				var places []*domain.Place
				for _, rank := range tt.running {
					places = append(places, g.take(claims(modelCtx(t, "m"), max(rank, 0)), "a"))
				}
				g.saguaro(0, !tt.isOld, tt.others)
				place, err := g.Admit(claims(modelCtx(t, "m"), tt.rank), &domain.Ticket{NoWait: true}, g.endpoints)
				if (err == nil) != tt.want {
					t.Errorf("admitted: %t, want %t", err == nil, tt.want)
				}
				if place != nil {
					places = append(places, place)
				}
				for _, p := range places {
					p.Release()
				}
				g.assertIdle()
				if ranks := g.priority.ranks.on(g.endpoints[0].URLString); ranks != (rankCounts{}) {
					t.Errorf("left over: %v", ranks)
				}
			})
		})
	}
}

func TestOvertake_NotWithSlotsLeft(t *testing.T) {
	for _, tt := range []struct {
		name            string
		limit           int
		advised, all, n int64
	}{
		{"max_active below the slots", 2, 0, 16, 0},
		{"advised below the slots", 9, 2, 16, 0},
		{"slots not known", 2, 0, 0, 0},
		{"as many as the slots", 2, 0, 2, 3},
		{"max_active above the slots", 9, 2, 2, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, tt.limit)
				g.report("m")
				e := g.endpoints[0]
				e.Type, e.Availability = domain.ProfileSaguaro, domain.NewAvailability(nil, false, 0)
				state := domain.BackendState{At: time.Now(), Loaded: []string{"m"}, AllSlots: tt.all, PriorityRange: []int{0, 9}}
				if tt.advised > 0 {
					state.Slots = map[string]int64{"m": tt.advised}
				}
				e.Availability.SetBackend(state)
				for range 2 {
					g.take(claims(modelCtx(t, "m"), 2), "a")
				}
				var over int64
				for _, rank := range []int{2, 8, 8, 9} {
					if _, err := g.Admit(claims(modelCtx(t, "m"), rank), &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
						over++
					}
				}
				if over != tt.n {
					t.Errorf("%d over the limit, want %d", over, tt.n)
				}
			})
		})
	}
}

func TestOvertake_Where(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 1, 1)
		g.report("m", "m", "m")
		for i := range 3 {
			g.saguaro(i, true, 0)
		}
		ctx := modelCtx(t, "m")
		g.take(claims(ctx, 4), "a")
		second := g.take(claims(ctx, 2), "b")
		g.take(claims(ctx, 9), "c").Release()
		g.take(claims(ctx, 8), "c")
		g.take(claims(ctx, 8), "b")
		g.take(claims(ctx, 8), "a")
		g.refused(as(constants.WithRequestRank(domain.WithViaOlla(ctx), domain.RequestRank{Rank: 8, Claimed: true}), nil), 503)

		// The one that waits there has not left its place to anybody.
		second.Release()
		if _, err := g.Admit(claims(ctx, 8), &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
			t.Error("b still has one running, which is all it has room for")
		}
	})
}

func TestOvertake_Limits(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 1, 1)
		g.report("m", "x")
		g.saguaro(0, true, 0)
		client := &domain.Client{Name: "c", MaxConcurrent: 1}
		ctx := modelCtx(t, "m")
		g.take(claims(as(ctx, client), 2), "a")
		try := func(ctx context.Context) error {
			_, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints[:1])
			return err
		}
		if try(claims(as(ctx, client), 9)) == nil {
			t.Error("max_concurrent is a hard limit")
		}
		// A pinned chat goes ahead on its own host at once.
		if err := try(session(claims(ctx, 8), "chat")); err != nil {
			t.Error(err)
		}
		if try(constants.WithRequestRank(ctx, domain.RequestRank{Rank: 9})) == nil {
			t.Error("a rank that the host is not told does not count")
		}
	})
}

func TestOvertake_Peer(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		// The peer's side: one place, taken by a request of rank 2.
		far := newGate(t, queueConfig(), false, 1)
		far.report("m")
		far.saguaro(0, true, 0)
		far.take(claims(modelCtx(t, "m"), 2), "a")
		offers := []FleetOffer{{ID: "m", Candidates: map[string][]string{far.endpoints[0].URLString: {"m"}}}}
		limit := 5
		report := far.selector.Fleet(t.Context(), far.endpoints[:1], offers)
		capped := far.selector.Fleet(as(t.Context(), &domain.Client{Name: "x", MaxRank: &limit}), far.endpoints[:1], offers)
		if got := report.Models[0].Overtake; len(got) != 10 || got[2] != 0 || got[3] != 1 || got[9] != 1 {
			t.Fatalf("%v", got)
		}
		far.take(claims(modelCtx(t, "m"), 5), "a")
		if got := far.selector.Fleet(as(t.Context(), &domain.Client{Name: "x", MaxRank: &limit}), far.endpoints[:1], offers).Models[0].Overtake; got != nil {
			t.Errorf("9 counts as 5 for this caller: %v", got)
		}

		// Ours: a is full with a request of rank 5, b is the peer.
		near := newGate(t, queueConfig(), false, 1, 9)
		peer := near.endpoints[1]
		peer.Peer = true
		near.report("m")
		near.saguaro(0, true, 0)
		near.take(claims(modelCtx(t, "m"), 5), "a")
		near.models.SetFleet(peer.URLString, &capped, time.Now())
		near.take(claims(modelCtx(t, "m"), 8), "b")
		near.take(claims(modelCtx(t, "m"), 8), "a")
		if _, err := near.Admit(claims(modelCtx(t, "m"), 7), &domain.Ticket{NoWait: true}, near.endpoints); err == nil {
			t.Error("what was offered has been taken")
		}
	})
}

// One of rank 2 waits while others come without a break for as long as it may wait. Those up
// to rank 6 stay behind it once it has risen that far, and those above never do.
func TestOvertake_SteadyStream(t *testing.T) {
	for _, tt := range []struct {
		rank         int
		from, to     time.Duration // when the last one went ahead
		getsItsPlace bool
	}{
		{5, 2 * time.Minute, 4 * time.Minute, true},
		{6, 3 * time.Minute, 5 * time.Minute, true},
		{7, 8 * time.Minute, 9 * time.Minute, false},
		{8, 8 * time.Minute, 9 * time.Minute, false},
	} {
		inBubble(t, func(t *testing.T) {
			g := newGate(t, queueConfig(), false, 1)
			g.report("m")
			g.saguaro(0, true, 0)
			running := g.take(claims(modelCtx(t, "m"), 2), "a")
			got := make(chan *domain.Place, 1)
			go func() {
				place, _ := g.admit(claims(modelCtx(t, "m"), 2))
				got <- place
			}()
			var last time.Duration
			for i := range 180 {
				g.report("m")
				g.saguaro(0, true, 0)
				place, err := g.Admit(claims(modelCtx(t, "m"), tt.rank), &domain.Ticket{NoWait: true}, g.endpoints)
				if err == nil {
					if len(got) > 0 {
						place.Release() // it had its turn
						continue
					}
					last = time.Duration(i) * 3 * time.Second
					go func() {
						time.Sleep(3500 * time.Millisecond)
						place.Release()
					}()
				} else if running != nil && g.priority.activeRequests(g.endpoints[0]) == 1 {
					running.Release() // it can go on, and ends
					running = nil
				}
				time.Sleep(3 * time.Second)
			}
			if last < tt.from || last > tt.to {
				t.Errorf("rank %d: the last one went ahead after %s, want between %s and %s", tt.rank, last, tt.from, tt.to)
			}
			if served := len(got) > 0; served != tt.getsItsPlace {
				t.Errorf("rank %d: the one of rank 2 got its place: %t, want %t", tt.rank, served, tt.getsItsPlace)
			}
			if running != nil {
				running.Release()
			}
			if place := <-got; place == nil {
				t.Errorf("rank %d: the one of rank 2 was refused although the stream has ended", tt.rank)
			} else {
				place.Release()
			}
			time.Sleep(time.Second)
		})
	}
}

func TestOvertake_WhoWaitsElsewhereIsNoHindrance(t *testing.T) {
	full := &domain.Client{Name: "full", MaxConcurrent: 1}
	for _, tt := range []struct {
		name string
		wait func(t *testing.T) context.Context
		want bool
	}{
		{"for the same host", func(t *testing.T) context.Context { return ranked(modelCtx(t, "m"), 9) }, false},
		{"for another model on another host", func(t *testing.T) context.Context { return ranked(modelCtx(t, "x"), 9) }, true},
		{"for its own limit", func(t *testing.T) context.Context { return as(ranked(modelCtx(t, "m"), 9), full) }, true},
		{"for its chat's host", func(t *testing.T) context.Context { return session(ranked(modelCtx(t, "m"), 9), "chat") }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 1, 1, 1)
				g.sticky.cfg.MaxWaitSeconds = 60
				g.report("m", "x", "m")
				g.saguaro(0, true, 0)
				g.take(as(claims(modelCtx(t, "m"), 5), full), "a")
				g.take(modelCtx(t, "x"), "b")
				g.take(session(modelCtx(t, "m"), "chat"), "c")
				ctx, cancel := context.WithCancel(tt.wait(t))
				defer cancel()
				go func() { _, _ = g.admit(ctx) }()
				synctest.Wait()
				_, err := g.Admit(claims(modelCtx(t, "m"), 8), &domain.Ticket{NoWait: true}, g.endpoints)
				if (err == nil) != tt.want {
					t.Errorf("went ahead: %t, want %t", err == nil, tt.want)
				}
			})
		})
	}
}

func TestOvertake_WholeAnswersAreNotPaused(t *testing.T) {
	for _, tt := range []struct {
		name     string
		streamed []int
		whole    []int
		want     bool
	}{
		{"only whole ones", nil, []int{2, 2}, false},
		{"the lowest would be paused first", []int{5}, []int{2}, false},
		{"which of two is not known", []int{2}, []int{2}, false},
		{"one below them", []int{2}, []int{5}, true},
		{"an important one", []int{2}, []int{9}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 2)
				g.report("m")
				g.saguaro(0, true, 0)
				var places []*domain.Place
				ask := func(rank int, whole bool) error {
					place, err := g.Admit(claims(modelCtx(t, "m"), rank), &domain.Ticket{NoWait: true, Whole: whole}, g.endpoints)
					if err == nil {
						places = append(places, place)
					}
					return err
				}
				for _, rank := range tt.streamed {
					_ = ask(rank, false)
				}
				for _, rank := range tt.whole {
					_ = ask(rank, true)
				}
				if err := ask(8, true); (err == nil) != tt.want {
					t.Errorf("went ahead: %t, want %t", err == nil, tt.want)
				}
				for _, place := range places {
					place.Release()
				}
				if ranks := g.priority.ranks.on(g.endpoints[0].URLString); ranks != (rankCounts{}) {
					t.Errorf("left over: %v", ranks)
				}
			})
		})
	}
}

func TestOvertake_PastWhoWaitedLong(t *testing.T) {
	for _, tt := range []struct {
		waits, comes int
		want         bool
	}{
		{2, 9, true}, {8, 9, true}, {9, 9, false},
		{2, 8, true}, {7, 8, true}, {8, 8, false},
		{2, 7, true}, {7, 7, false}, {2, 6, false},
	} {
		inBubble(t, func(t *testing.T) {
			g := newGate(t, queueConfig(), false, 1)
			g.report("m")
			g.saguaro(0, true, 0)
			g.take(claims(modelCtx(t, "m"), min(tt.waits, 5)), "a")
			g.saguaro(0, false, 0) // nobody can go ahead for now
			ctx, cancel := context.WithCancel(claims(modelCtx(t, "m"), tt.waits))
			defer cancel()
			go func() { _, _ = g.admit(ctx) }()
			time.Sleep(9 * time.Minute)
			g.report("m")
			g.saguaro(0, true, 0)
			_, err := g.Admit(claims(modelCtx(t, "m"), tt.comes), &domain.Ticket{NoWait: true}, g.endpoints)
			if (err == nil) != tt.want {
				t.Errorf("rank %d after one of rank %d has waited for long: went ahead %t, want %t", tt.comes, tt.waits, err == nil, tt.want)
			}
		})
	}
}
