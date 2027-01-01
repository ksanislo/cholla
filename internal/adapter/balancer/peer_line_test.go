package balancer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// lineGate is the first Olla: a is its own host with one place, b and c are peers. Those
// named take requests, and all places are taken.
func lineGate(t *testing.T, cfg config.QueueConfig, sticky bool, up ...string) *gate {
	t.Helper()
	g := newGate(t, cfg, sticky, 1, 4, 4)
	for _, name := range []string{"a", "b", "c"} {
		g.set(name, true)
	}
	for _, name := range up {
		g.set(name, false)
	}
	g.report("m", "m", "m")
	for _, peer := range g.endpoints[1:] {
		peer.Peer = true
		g.peerSays(peer, 0, true)
	}
	return g
}

// peerSays is a report of a peer with four places. One that lets requests wait can also be
// asked for them back.
func (g *gate) peerSays(peer *domain.Endpoint, free int, waits bool) {
	g.reports(peer, free, 4, waits, waits)
}

// olderPeers cannot be asked for a request back, and do not say how many places they have.
func (g *gate) olderPeers() {
	for _, peer := range g.endpoints[1:] {
		g.reports(peer, 0, 0, true, false)
	}
}

func (g *gate) reports(peer *domain.Endpoint, free, places int, waits, recalls bool) {
	loaded := true
	g.models.SetFleet(peer.URLString, &domain.FleetReport{
		Free: free, Waits: waits, Recalls: recalls, Revision: time.Now().String(),
		Models: []domain.FleetModel{{ID: "m", Loaded: &loaded, Places: places, Slots: domain.FleetSlots{Loaded: free}}},
	}, time.Now())
}

// line asks for a place that may be one in a peer's queue, without waiting here.
func (g *gate) line(ctx context.Context, ticket *domain.Ticket) *domain.Place {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	place, _ := g.Admit(ctx, ticket, g.endpoints)
	return place
}

func wantLine(t *testing.T, place *domain.Place, endpoint string, longest time.Duration) {
	t.Helper()
	if place == nil || place.Line == nil {
		t.Fatalf("got %+v, want to wait at %s", place, endpoint)
	}
	if place.Endpoint.Name != endpoint || place.Line.Longest != longest {
		t.Errorf("got %s for %s, want %s for %s", place.Endpoint.Name, place.Line.Longest, endpoint, longest)
	}
}

func TestPeerLine_WhenItIsJoined(t *testing.T) {
	limited := queueConfig()
	limited.MaxWait = 8 * time.Second
	for _, tt := range []struct {
		name   string
		cfg    config.QueueConfig
		up     []string
		change func(g *gate, ticket *domain.Ticket)
		via    bool
		want   string
		wait   time.Duration
	}{
		{name: "own host is held", cfg: queueConfig(), up: []string{"b"}, want: "b", wait: 20 * time.Second},
		{name: "own host is free", cfg: queueConfig(), up: []string{"a", "b"}, want: "a"},
		{name: "peer is free", cfg: queueConfig(), up: []string{"b"}, want: "b",
			change: func(g *gate, _ *domain.Ticket) { g.peerSays(g.endpoints[1], 1, true) }},
		{name: "not longer than it may wait here", cfg: limited, up: []string{"b"}, want: "b", wait: 8 * time.Second},
		{name: "nor than is left of that", cfg: limited, up: []string{"b"}, want: "b", wait: 3 * time.Second,
			change: func(_ *gate, ticket *domain.Ticket) { ticket.Waited = 5 * time.Second }},
		{name: "peer that does not give it back", cfg: queueConfig(), up: []string{"b"}, want: "b", wait: hostsPeerWait,
			change: func(g *gate, _ *domain.Ticket) { g.olderPeers() }},
		{name: "older peer", cfg: queueConfig(), up: []string{"b"},
			change: func(g *gate, _ *domain.Ticket) { g.peerSays(g.endpoints[1], 0, false) }},
		{name: "request came through an Olla", cfg: queueConfig(), up: []string{"b"}, via: true},
		{name: "request has another way", cfg: queueConfig(), up: []string{"b"},
			change: func(_ *gate, ticket *domain.Ticket) { ticket.NoWait = true }},
		{name: "best peer", cfg: queueConfig(), up: []string{"b", "c"}, want: "c", wait: 20 * time.Second,
			change: func(g *gate, _ *domain.Ticket) { g.endpoints[2].Priority = 1000 }},
		{name: "the peer where it stood", cfg: queueConfig(), up: []string{"b", "c"}, want: "b", wait: 20 * time.Second,
			change: func(g *gate, ticket *domain.Ticket) {
				ticket.JoinLine(g.endpoints[1].URLString, time.Minute)
				g.endpoints[2].Priority = 1000
			}},
		{name: "a full peer may still have room in its queue", cfg: queueConfig(), up: []string{"b"}, want: "b", wait: 20 * time.Second,
			change: func(g *gate, ticket *domain.Ticket) {
				ticket.Decline(g.endpoints[1].URLString, time.Now().Add(time.Minute))
			}},
		{name: "its queue is full, too", cfg: queueConfig(), up: []string{"b", "c"}, want: "c", wait: 20 * time.Second,
			change: func(g *gate, ticket *domain.Ticket) {
				time.Sleep(time.Second)
				g.endpoints[1].Priority = 1000
				ticket.DeclineLine(g.endpoints[1].URLString, time.Now().Add(time.Minute))
			}},
		{name: "own limit for the peer", cfg: queueConfig(), up: []string{"b"},
			change: func(g *gate, _ *domain.Ticket) { g.running("b", 4) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g, ticket, ctx := lineGate(t, tt.cfg, false, tt.up...), &domain.Ticket{}, modelCtx(t, "m")
				defer g.Close()
				if tt.change != nil {
					tt.change(g, ticket)
				}
				if tt.via {
					ctx = domain.WithViaOlla(ctx)
				}
				place := g.line(ctx, ticket)
				switch {
				case tt.wait > 0:
					wantLine(t, place, tt.want, tt.wait)
				case tt.want == "" && place != nil, tt.want != "" && (place == nil || place.Line != nil || place.Endpoint.Name != tt.want):
					t.Errorf("got %+v, want a place on %q", place, tt.want)
				}
			})
		})
	}
}

// Hosts here are full but take requests, so one of those that wait has to be here when a
// place is free.
func TestPeerLine_FirstStaysForOwnHost(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "a", "b")
		defer g.Close()
		g.olderPeers()
		running := g.take(modelCtx(t, "m"), "a")
		type got struct {
			place *domain.Place
			after time.Duration
		}
		begin := func(rank int) <-chan got {
			ch, began := make(chan got, 1), time.Now()
			go func() {
				place, _ := g.Admit(ranked(modelCtx(t, "m"), rank), &domain.Ticket{}, g.endpoints)
				ch <- got{place, time.Since(began)}
			}()
			time.Sleep(time.Millisecond)
			return ch
		}
		low := begin(2)
		high := begin(5)
		first := <-low
		wantLine(t, first.place, "b", hostsPeerWait)
		time.Sleep(time.Second)
		running.Release()
		second := <-high
		if second.place.Endpoint.Name != "a" || second.after > 1100*time.Millisecond {
			t.Errorf("got %s after %s, want the own host at once", second.place.Endpoint.Name, second.after)
		}
		alone := <-begin(5)
		wantLine(t, alone.place, "b", hostsPeerWait)
		if alone.after < hostsPeerWait || alone.after > hostsPeerWait+admissionTick {
			t.Errorf("alone, it left after %s", alone.after)
		}
	})
}

func TestPeerLine_CountsAsWaiting(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		cfg := queueConfig()
		cfg.MaxQueuedPerClient = 2
		g := lineGate(t, cfg, false, "b")
		defer g.Close()
		client := &domain.Client{Name: "k", MaxConcurrent: 5}
		ctx := as(modelCtx(t, "m"), client)
		first, second := g.line(ctx, &domain.Ticket{BodyBytes: 100}), g.line(ctx, &domain.Ticket{BodyBytes: 10})
		wantLine(t, first, "b", 20*time.Second)
		wantLine(t, second, "b", 20*time.Second)
		if first.Line.ID == second.Line.ID {
			t.Error("two requests have the same name at the peer")
		}
		g.refused(ctx, 429)

		look := func(running, waiting int, bytes int64) {
			t.Helper()
			all := g.Stats(nil, g.endpoints)
			own := g.Stats(client, g.endpoints).Clients[0]
			if own.Running != running || own.Waiting != waiting || all.Waiting != waiting || all.QueuedBytes != bytes {
				t.Errorf("got %+v of %+v, want %d running, %d waiting, %d bytes", own, all, running, waiting, bytes)
			}
			for _, load := range all.Endpoints {
				if load.Name == "b" && load.Running != int64(running) {
					t.Errorf("%d running at the peer, want %d", load.Running, running)
				}
			}
		}
		time.Sleep(3 * time.Second)
		look(0, 2, 110)
		if got := g.Stats(nil, nil).LongestWaitMs; got < 3000 || got > 3100 {
			t.Errorf("waiting for %d ms", got)
		}
		first.Began()
		first.Began()
		look(1, 1, 10)
		first.Release()
		look(0, 1, 10)
		second.Release()
		look(0, 0, 0)
	})
}

// Each time a request comes back from the peer is another request for the peer's limits.
func TestPeerLine_OnlyTheFirstComeBackSoon(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "a", "b")
		defer g.Close()
		g.endpoints[1].MaxActive = 8
		g.reports(g.endpoints[1], 0, 8, true, false)
		g.take(modelCtx(t, "m"), "a")
		time.Sleep(time.Millisecond)
		// The own host is waited for, so that none of these stays for it.
		first, leave := context.WithCancel(ranked(modelCtx(t, "m"), 9))
		defer leave()
		go func() { _, _ = g.Admit(first, &domain.Ticket{}, g.endpoints[:1]) }()
		time.Sleep(time.Millisecond)
		var places []*domain.Place
		for i, want := range []struct {
			rank    int
			longest time.Duration
		}{{2, hostsPeerWait}, {2, hostsPeerWait}, {2, hostsPeerWait}, {2, 20 * time.Second}, {1, 20 * time.Second}, {5, hostsPeerWait}, {2, 20 * time.Second}} {
			places = append(places, g.line(ranked(modelCtx(t, "m"), want.rank), &domain.Ticket{}))
			if place := places[i]; place == nil || place.Line == nil || place.Line.Longest != want.longest {
				t.Fatalf("request %d: got %+v, want %s", i, place, want.longest)
			}
		}
		for _, place := range places[:3] {
			place.Release()
		}
		wantLine(t, g.line(ranked(modelCtx(t, "m"), 1), &domain.Ticket{}), "b", hostsPeerWait)
	})
}

// The peer decides who runs there, so those that wait there must not keep others from it.
func TestPeerLine_TakesNoPlaceWhileItWaits(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		cfg := queueConfig()
		cfg.MaxQueued = 5
		g := lineGate(t, cfg, false, "b") // which takes 4 at once
		defer g.Close()
		low := as(ranked(modelCtx(t, "m"), 1), &domain.Client{Name: "k"})
		var places []*domain.Place
		for range 4 {
			places = append(places, g.line(low, &domain.Ticket{}))
			wantLine(t, places[len(places)-1], "b", 20*time.Second)
		}
		high := g.line(ranked(modelCtx(t, "m"), 9), &domain.Ticket{})
		wantLine(t, high, "b", 20*time.Second)
		g.refused(ranked(modelCtx(t, "m"), 9), 503)

		for _, place := range append(places, high) {
			place.Began()
		}
		if place := g.line(ranked(modelCtx(t, "m"), 9), &domain.Ticket{}); place != nil {
			t.Errorf("got %+v at a peer that has begun all it may be sent", place)
		}
		for _, place := range append(places, high) {
			place.Release()
		}
		if got := g.priority.activeRequests(g.endpoints[1]); got != 0 {
			t.Errorf("%d still counted at the peer", got)
		}
	})
}

// Those that wait at a peer may all begin there, so a client's own limits count them.
func TestPeerLine_KeepsTheClientsLimits(t *testing.T) {
	for _, client := range []*domain.Client{
		{Name: "k", MaxConcurrent: 2},
		{Name: "k", Keychain: map[string]domain.ClientCredential{"b": {MaxConcurrent: 2}}},
	} {
		inBubble(t, func(t *testing.T) {
			g := lineGate(t, queueConfig(), false, "b")
			defer g.Close()
			ctx := as(modelCtx(t, "m"), client)
			first, second := g.line(ctx, &domain.Ticket{}), g.line(ctx, &domain.Ticket{})
			wantLine(t, first, "b", 20*time.Second)
			wantLine(t, second, "b", 20*time.Second)
			first.Began()
			if place := g.line(ctx, &domain.Ticket{}); place != nil {
				t.Errorf("one running and one waiting, and still got %+v", place)
			}
			wantLine(t, g.line(as(modelCtx(t, "m"), &domain.Client{Name: "other"}), &domain.Ticket{}), "b", 20*time.Second)
			second.Release()
			second = g.line(ctx, &domain.Ticket{})
			wantLine(t, second, "b", 20*time.Second)
			first.Release()
			wantLine(t, g.line(ctx, &domain.Ticket{}), "b", 20*time.Second)
		})
	}
}

// A request that has begun by the clock may end at that very moment.
func TestPeerLine_BeginsAsItEnds(t *testing.T) {
	g := lineGate(t, queueConfig(), false, "b")
	defer g.Close()
	for range 200 {
		ctx, cancel := context.WithTimeout(modelCtx(t, "m"), 5*time.Second)
		place, _ := g.Admit(ctx, &domain.Ticket{BodyBytes: 7}, g.endpoints)
		cancel()
		if place == nil {
			t.Fatal("no place in line")
		}
		done := make(chan struct{})
		go func() {
			place.Began()
			close(done)
		}()
		place.Release()
		<-done
	}
	all := g.Stats(nil, g.endpoints)
	if all.Waiting != 0 || all.QueuedBytes != 0 || g.priority.activeRequests(g.endpoints[1]) != 0 {
		t.Errorf("left over: %+v", all)
	}
}

func TestPeerLine_ChatStaysWhereItWas(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), true, "a", "b")
		defer g.Close()
		chat := func() context.Context { return session(modelCtx(t, "m"), "chat") }
		g.take(chat(), "a")
		if place := g.line(chat(), &domain.Ticket{BodyBytes: 1000}); place != nil {
			t.Errorf("went to %s although its own host has its cache", place.Endpoint.Name)
		}
		g.set("a", true)
		ticket := &domain.Ticket{}
		place := g.line(chat(), ticket)
		wantLine(t, place, "b", 20*time.Second)
		place.Refused()
		place.Release()
		if ticket.SentHome {
			t.Error("a wait in vain counts against the peer")
		}
		if home := g.sticky.pinFor(chat(), g.endpoints); home.url != g.endpoints[0].URLString {
			t.Errorf("the chat is now at %q", home.url)
		}
	})
}

// handed is a request that another Olla lets wait here.
func handed(ctx context.Context, id string, longest time.Duration) context.Context {
	return domain.WithPeerWait(domain.WithViaOlla(ctx), domain.PeerWait{ID: id, Longest: longest})
}

func TestPeerLine_WaitsByRank(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		g.report("m", "", "")
		running := g.take(modelCtx(t, "m"), "a")
		order := g.waitAll(time.Second,
			ranked(modelCtx(t, "m"), 2), ranked(modelCtx(t, "m"), 2),
			handed(ranked(modelCtx(t, "m"), 1), "low", 20*time.Second), handed(ranked(modelCtx(t, "m"), 5), "high", 20*time.Second))
		time.Sleep(time.Second)
		running.Release()
		for i, want := range []int{3, 0, 1, 2} {
			if got := <-order; got != want {
				t.Errorf("%d: request %d, want %d", i, got, want)
			}
		}
	})
}

func TestPeerLine_KeepsItsTurn(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		g.report("m", "", "")
		running := g.take(modelCtx(t, "m"), "a")
		wait := func(client, id string) (*domain.Ticket, error) {
			ticket := &domain.Ticket{}
			place, err := g.Admit(as(handed(modelCtx(t, "m"), id, 20*time.Second), &domain.Client{Name: client}), ticket, g.endpoints)
			if place != nil {
				defer place.Release()
			}
			return ticket, err
		}
		began := time.Now()
		first, err := wait("k", "x")
		refusal, _ := err.(*domain.AdmissionError) //nolint:errorlint // what Admit returns
		if refusal == nil || !refusal.KeepsTurn || time.Since(began) != 20*time.Second {
			t.Fatalf("got %v after %s", err, time.Since(began))
		}
		if other, _ := wait("other", "x"); other.Number == first.Number || !other.Arrived.After(first.Arrived) {
			t.Error("another client took the turn")
		}
		again, _ := wait("k", "x")
		if again.Number != first.Number || !again.Arrived.Equal(first.Arrived) {
			t.Errorf("got number %d of %s, want %d of %s", again.Number, again.Arrived, first.Number, first.Arrived)
		}
		time.Sleep(turnKept + time.Second)
		_, _ = wait("k", "y") // clears what is too old
		if len(g.turns) != 1 {
			t.Errorf("%d turns are kept", len(g.turns))
		}
		running.Release()
		if _, err := wait("k", "y"); err != nil || len(g.turns) != 0 {
			t.Errorf("got %v, %d turns are kept", err, len(g.turns))
		}
	})
}

func TestPeerLine_LeavesWithTheClient(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		g.report("m", "", "")
		g.take(modelCtx(t, "m"), "a")
		ctx, cancel := context.WithTimeout(handed(modelCtx(t, "m"), "x", 20*time.Second), time.Second)
		defer cancel()
		if _, err := g.admit(ctx); err == nil || g.Stats(nil, nil).Waiting != 0 || len(g.turns) != 0 {
			t.Errorf("got %v, %+v", err, g.Stats(nil, nil))
		}
	})
}

func TestPeerLine_CountsWhoGivesUp(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		client := &domain.Client{Name: "k"}
		for _, tt := range []struct {
			name          string
			leaves, began bool
			want          int64
		}{
			{"it comes back", false, false, 0},
			{"its client leaves", true, false, 1},
			{"its client leaves during the answer", true, true, 1},
		} {
			ctx, leave := context.WithCancel(as(modelCtx(t, "m"), client))
			defer leave()
			place, err := g.Admit(ctx, &domain.Ticket{}, g.endpoints)
			if err != nil {
				t.Fatal(err)
			}
			if tt.began {
				place.Began()
			}
			if tt.leaves {
				leave()
			}
			place.Release()
			if got := g.Stats(client, nil).Clients[0].NotStarted; got != (domain.NotStarted{GivenUp: tt.want}) {
				t.Errorf("%s: %+v", tt.name, got)
			}
		}
	})
}

func TestPeerLine_EndsWithTheShutdown(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		place := g.line(modelCtx(t, "m"), &domain.Ticket{})
		wantLine(t, place, "b", 20*time.Second)
		if place.Closing.Err() != nil {
			t.Error("already over")
		}
		g.Close()
		refusal, ok := errors.AsType[*domain.AdmissionError](context.Cause(place.Closing))
		if !ok || refusal.Status != 503 || refusal.RetryAfter <= 0 {
			t.Errorf("got %v", context.Cause(place.Closing))
		}
		place.Release()
	})
}

// The report of a peer is a moment old, so a request may go to a place that is taken by then.
// When it comes back, those that came later stand in line there, one for each place. It still
// joins them instead of waiting behind them here. That is one more in line than the peer has
// places, until one of them begins, and nobody waits longer for it.
func TestPeerLine_RefusedFirstStillJoins(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		peer, ctx := g.endpoints[1], modelCtx(t, "m")
		g.reports(peer, 1, 2, true, true)
		ticket := &domain.Ticket{}
		first := g.line(ctx, ticket)
		if first == nil || first.Line != nil {
			t.Fatalf("got %+v, want the place that the report shows", first)
		}
		time.Sleep(time.Millisecond)
		g.reports(peer, 0, 2, true, true)
		second, third := g.inLine(ctx, &domain.Ticket{}), g.inLine(ctx, &domain.Ticket{})
		if place := g.line(ctx, &domain.Ticket{}); place != nil {
			t.Fatalf("got %+v, want to wait here, since the line there is long enough", place)
		}

		ticket.Decline(peer.URLString, time.Now().Add(2*time.Second))
		first.Release()
		first = g.line(ctx, ticket)
		wantLine(t, first, "b", 20*time.Second)
		if place := g.line(ctx, &domain.Ticket{}); place != nil {
			t.Errorf("a later one joins them too: %+v", place)
		}
		second.Began()
		third.Began()
		wantLine(t, g.line(ctx, &domain.Ticket{}), "b", 20*time.Second)
	})
}
