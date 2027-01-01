package balancer

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/core/domain"
)

// inLine is a request that waits at a peer, with what it needs to come back.
type inLine struct {
	*domain.Place
	ticket *domain.Ticket
	ctx    context.Context
}

func (g *gate) inLine(ctx context.Context, ticket *domain.Ticket) *inLine {
	g.t.Helper()
	place, err := g.Admit(ctx, ticket, g.endpoints)
	if err != nil || place.Line == nil || place.Recall == nil {
		g.t.Fatalf("got %+v, %v, want to wait at a peer that gives it back", place, err)
	}
	return &inLine{Place: place, ticket: ticket, ctx: ctx}
}

// asked reports whether the peer is to be asked for the request now.
func (l *inLine) asked() bool {
	select {
	case <-l.Recall:
		return true
	default:
		return false
	}
}

// comesBack is what the request does once the peer has refused it.
func (l *inLine) comesBack(g *gate) *domain.Place {
	l.Refused()
	l.Release()
	return g.line(l.ctx, l.ticket)
}

func (g *gate) runningOn(name string) int64 {
	for _, load := range g.Stats(nil, g.endpoints).Endpoints {
		if load.Name == name {
			return load.Running
		}
	}
	return -1
}

const aMoment = admissionTick + 10*time.Millisecond

// A place here goes to whoever is first by rank and arrival, wherever that one waits.
func TestRecall_InTheOrderOfAll(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		g.endpoints[1].MaxActive = 2
		low := ranked(modelCtx(t, "m"), 2)
		first, second := g.inLine(low, &domain.Ticket{}), g.inLine(low, &domain.Ticket{})
		here := g.waitAll(time.Second, low)
		time.Sleep(time.Millisecond)
		high := g.inLine(ranked(modelCtx(t, "m"), 5), &domain.Ticket{})
		time.Sleep(aMoment)
		if first.asked() || second.asked() || high.asked() {
			t.Fatal("asked for without a place here")
		}

		g.set("a", false) // which has one place
		for i, next := range []*inLine{high, first, second} {
			time.Sleep(aMoment)
			for j, other := range []*inLine{high, first, second} {
				if j >= i && other.asked() != (j == i) {
					t.Fatalf("%d: wrong about request %d", i, j)
				}
			}
			if got := g.runningOn("a"); got != 1 {
				t.Errorf("%d: %d run here, want the place to be kept", i, got)
			}
			place := next.comesBack(g)
			if place == nil || place.Endpoint.Name != "a" {
				t.Fatalf("%d: got %+v, want the place here", i, place)
			}
			place.Release()
		}
		if got := <-here; got != 0 {
			t.Errorf("the last one got %d", got)
		}
		time.Sleep(reservedFor + 2*time.Second)
		g.assertIdle()
	})
}

// The peer says that the request does not wait there, so its place here is for others.
func TestRecall_TooLate(t *testing.T) {
	for _, tt := range []struct {
		name  string
		then  func(l *inLine)
		after time.Duration // which the place is kept for
		again bool          // whether it is asked for once more
	}{
		{"it has begun there", func(l *inLine) { l.Recalled(domain.RecallNotWaiting) }, 0, true},
		{"the peer cannot be asked", func(l *inLine) { l.Recalled(domain.RecallFailed) }, 0, true},
		{"its answer begins", func(l *inLine) { l.Began() }, 0, false},
		{"it never comes", func(l *inLine) { l.Recalled(domain.RecallGivenBack) }, reservedFor, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := lineGate(t, queueConfig(), false, "b")
				defer g.Close()
				g.endpoints[1].MaxActive = 1
				ctx := modelCtx(t, "m")
				away := g.inLine(ctx, &domain.Ticket{})
				here := g.waitAll(500*time.Millisecond, ctx)
				time.Sleep(time.Millisecond)
				g.set("a", false)
				time.Sleep(aMoment)
				if !away.asked() || len(here) > 0 {
					t.Fatal("not asked for, or the place was given away")
				}
				tt.then(away)
				if tt.after > 0 {
					time.Sleep(tt.after - 2*aMoment)
					if len(here) > 0 {
						t.Fatal("the place was given away too soon")
					}
					time.Sleep(2 * aMoment)
				}
				time.Sleep(time.Millisecond)
				if len(here) != 1 {
					t.Fatal("the place is still kept")
				}
				if away.asked() {
					t.Error("asked for again at once")
				}
				if tt.after == 0 {
					time.Sleep(recallRetry + aMoment) // the other one has its place for half of that
					if got := away.asked(); got != tt.again {
						t.Errorf("asked for again: %t", got)
					}
				}
				if got := g.priority.recallsAt(g.endpoints[1].URLString); got == (tt.name == "the peer cannot be asked") {
					t.Errorf("the peer can be asked: %t", got)
				}
				away.Release()
				time.Sleep(reservedFor + time.Second)
				g.assertIdle()
			})
		})
	}
}

func TestRecall_OnlyForWhatSuits(t *testing.T) {
	for _, tt := range []struct {
		name   string
		ctx    func(ctx context.Context) context.Context
		before func(g *gate)
		after  time.Duration
		want   bool
	}{
		{name: "a client at its limit, of which it is part", want: true,
			ctx: func(ctx context.Context) context.Context {
				return as(ctx, &domain.Client{Name: "k", MaxConcurrent: 1})
			}},
		{name: "a client whose key for the host is in use",
			ctx: func(ctx context.Context) context.Context {
				return as(ctx, &domain.Client{Name: "k", Keychain: map[string]domain.ClientCredential{"a": {MaxConcurrent: 1}, "b": {}}})
			},
			before: func(g *gate) {
				g.load(&domain.Client{Name: "k"}).running["a"] = 1
			}},
		{name: "a chat that the peer has in memory",
			ctx: func(ctx context.Context) context.Context { return session(ctx, "chat") },
			before: func(g *gate) {
				g.peerSays(g.endpoints[1], 1, true)
				g.take(session(modelCtx(g.t, "m"), "chat"), "b").Release()
				g.peerSays(g.endpoints[1], 0, true)
			}},
		{name: "such a chat, after a while", want: true, after: 10 * time.Second,
			ctx: func(ctx context.Context) context.Context { return session(ctx, "chat") },
			before: func(g *gate) {
				g.peerSays(g.endpoints[1], 1, true)
				g.take(session(modelCtx(g.t, "m"), "chat"), "b").Release()
				g.peerSays(g.endpoints[1], 0, true)
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := lineGate(t, queueConfig(), true, "b")
				defer g.Close()
				g.sticky.cfg.MaxWaitSeconds = 60
				if tt.before != nil {
					tt.before(g)
				}
				away := g.inLine(tt.ctx(modelCtx(t, "m")), &domain.Ticket{})
				time.Sleep(tt.after)
				g.peerSays(g.endpoints[1], 0, true)
				g.report("m", "m", "m")
				g.peerSays(g.endpoints[1], 0, true)
				g.set("a", false)
				time.Sleep(aMoment)
				if got := away.asked(); got != tt.want {
					t.Errorf("asked for: %t", got)
				}
				if tt.want && len(g.models.hosts[g.endpoints[0].URLString].pending) > 0 {
					t.Error("a look at the host counts as a request")
				}
				away.Release()
			})
		})
	}
}

// With a request in line for each place of the peer, the others can only win by waiting here.
func TestRecall_LineIsNoLongerThanOfUse(t *testing.T) {
	for _, tt := range []struct {
		name  string
		older bool
		whole bool
		own   int // the limit for the peer in the config
		want  int
	}{
		{name: "one for each place", want: 4},
		{name: "or for each that may be used", own: 3, want: 3},
		{name: "answers in one piece may have begun", whole: true, want: 8},
		{name: "older peer", older: true, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := lineGate(t, queueConfig(), false, "b")
				defer g.Close()
				g.endpoints[1].MaxActive = tt.own
				if tt.older {
					g.olderPeers()
				}
				ctx, count := modelCtx(t, "m"), 0
				for g.line(ctx, &domain.Ticket{Whole: tt.whole}) != nil && count < 20 {
					count++
				}
				if count != tt.want {
					t.Errorf("%d in line, want %d", count, tt.want)
				}
			})
		})
	}
}

// The peer's side: a request is given back only while it waits, and only to its own client.
func TestGiveBack(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		g.report("m", "", "")
		client := &domain.Client{Name: "k"}
		running := g.take(modelCtx(t, "m"), "a")
		type result struct {
			place *domain.Place
			err   error
		}
		wait := func() <-chan result {
			ch := make(chan result, 1)
			go func() {
				place, err := g.Admit(as(handed(modelCtx(t, "m"), "x", 20*time.Second), client), &domain.Ticket{}, g.endpoints)
				ch <- result{place, err}
			}()
			time.Sleep(100 * time.Millisecond)
			return ch
		}
		got := wait()
		if g.GiveBack(&domain.Client{Name: "other"}, "x") || g.GiveBack(nil, "x") || g.GiveBack(client, "y") {
			t.Error("given back to somebody else")
		}
		if !g.GiveBack(client, "x") || g.GiveBack(client, "x") {
			t.Error("not given back once")
		}
		refusal, _ := (<-got).err.(*domain.AdmissionError) //nolint:errorlint // what Admit returns
		if refusal == nil || !refusal.KeepsTurn || refusal.Status != 503 || len(g.turns) != 1 {
			t.Errorf("got %+v, and %d turns are kept", refusal, len(g.turns))
		}

		tried, leave := context.WithCancel(as(handed(modelCtx(t, "m"), "tried", 20*time.Second), client))
		go func() { _, _ = g.Admit(tried, &domain.Ticket{Attempted: true}, g.endpoints) }()
		time.Sleep(time.Millisecond)
		if g.GiveBack(client, "tried") {
			t.Error("given back although a host may have had it")
		}
		leave()

		got = wait()
		running.Release()
		begun := <-got
		if begun.place == nil || g.GiveBack(client, "x") {
			t.Errorf("got %+v, and given back although it has begun", begun)
		}
		begun.place.Release()
		g.assertIdle()
	})
}

// canBeRemoved gives the endpoints what the configured ones share between their copies.
func (g *gate) canBeRemoved() {
	for _, endpoint := range g.endpoints {
		endpoint.Availability = &domain.Availability{}
	}
}

// A request in line at a peer that is removed waits there to the end. Its place here would stay
// empty for nothing, since the peer is asked nothing any more.
func TestRecall_PeerRemoved(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		g.canBeRemoved()
		peer := g.endpoints[1]
		peer.MaxActive = 1
		ctx := modelCtx(t, "m")
		away := g.inLine(ctx, &domain.Ticket{})
		here := g.waitAll(0, ctx)
		peer.Availability.Remove()
		g.set("b", true)
		g.MembersChanged()
		g.set("a", false)
		time.Sleep(aMoment)
		if away.asked() || len(here) != 1 {
			t.Fatal("the place here is kept for a request that cannot come back")
		}
		away.Recalled(domain.RecallFailed)
		if !g.priority.recallsAt(peer.URLString) {
			t.Error("says something about the one that has the address next")
		}
		if place := away.comesBack(g); place == nil || place.Endpoint.Name != "a" {
			t.Errorf("got %+v, want a place here once the peer has answered", place)
		} else {
			place.Release()
		}
		g.assertIdle()
	})
}

// The host that keeps the place is removed while the request is on its way back to it.
func TestRecall_HostRemoved(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		g.canBeRemoved()
		away := g.inLine(modelCtx(t, "m"), &domain.Ticket{})
		g.set("a", false)
		time.Sleep(aMoment)
		if !away.asked() {
			t.Fatal("not asked for")
		}
		g.endpoints[0].Availability.Remove()
		g.set("a", true)
		g.MembersChanged()
		if place := away.comesBack(g); place == nil || place.Line == nil {
			t.Errorf("got %+v, want to stand in line again", place)
		} else {
			place.Release()
		}
		if got := g.runningOn("a"); got != 0 {
			t.Errorf("%d still count on the host that is gone", got)
		}
		g.assertIdle()
	})
}

// A request may end while its place here is kept: the answer of the peer is an error that is
// final, or its client is removed. The place goes to the next one at once.
func TestRecall_EndsOnTheWay(t *testing.T) {
	for _, tt := range []struct {
		name string
		then func(t *testing.T, g *gate, l *inLine)
	}{
		{"the peer cuts the connection", func(*testing.T, *gate, *inLine) {}},
		{"the client is removed", func(t *testing.T, g *gate, l *inLine) {
			domain.ClientFrom(l.ctx).Account().Revoke()
			g.MembersChanged()
			if l.Closing.Err() == nil || !l.GiveUp() {
				t.Error("goes on waiting at the peer")
			}
		}},
		{"the client is removed, and the peer has given it back", func(_ *testing.T, g *gate, l *inLine) {
			l.Recalled(domain.RecallGivenBack)
			domain.ClientFrom(l.ctx).Account().Revoke()
			g.MembersChanged()
			if l.comesBack(g) != nil {
				g.t.Error("a removed client got a place")
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := lineGate(t, queueConfig(), false, "b")
				defer g.Close()
				g.canBeRemoved()
				g.endpoints[1].MaxActive = 1
				away := g.inLine(as(modelCtx(t, "m"), account(&domain.Client{Name: "k"})), &domain.Ticket{})
				here := g.waitAll(0, modelCtx(t, "m"))
				g.set("a", false)
				time.Sleep(aMoment)
				if !away.asked() || len(here) > 0 {
					t.Fatal("not asked for, or the place was given away")
				}
				tt.then(t, g, away)
				away.Release()
				g.Leave(away.ticket)
				time.Sleep(time.Millisecond)
				if len(here) != 1 {
					t.Error("the place is still kept")
				}
				g.assertIdle()
			})
		})
	}
}

// A peer that comes back under its name with another address starts with an empty line.
func TestRecall_PeerMoves(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		g.canBeRemoved()
		g.endpoints[1].MaxActive = 1
		before := g.inLine(modelCtx(t, "m"), &domain.Ticket{})
		g.endpoints[1].Availability.Remove()
		synctest.Wait() // for whoever looks at the endpoints because of the line
		g.endpoints[2].Name, g.endpoints[2].MaxActive = "b", 1
		g.set("b", false)
		g.MembersChanged()
		g.inLine(modelCtx(t, "m"), &domain.Ticket{}).Release()
		before.Release()
		g.assertIdle()
	})
}

// A request that has not reached the peer yet when it is asked for is asked for again soon.
// One that has begun is not asked for all the time.
func TestRecall_AsksAgainSoon(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		away := g.inLine(modelCtx(t, "m"), &domain.Ticket{})
		g.set("a", false)
		<-away.Recall
		for _, want := range []int64{50, 100, 200, 400, 800, 1600, 3200, 6400, 12800, 25600, 32000, 32000} {
			began := time.Now()
			away.Recalled(domain.RecallNotWaiting)
			<-away.Recall
			assert.Equal(t, want, time.Since(began).Milliseconds())
		}
		away.Release()
	})
}

// Each question keeps the place here empty until the peer has answered. Requests that run there
// for a long time must not take it from the queue here in that way.
func TestRecall_RunningThereLeavesThePlaceHere(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const running, roundTrip, turn = 8, 150 * time.Millisecond, 500 * time.Millisecond
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		g.endpoints[1].MaxActive = running
		g.reports(g.endpoints[1], 0, running, true, true)
		ctx, cancel := context.WithCancel(modelCtx(t, "m"))
		runsThere := func(place *domain.Place) {
			defer place.Release()
			for {
				select {
				case <-place.Recall:
					time.Sleep(roundTrip)
					place.Recalled(domain.RecallNotWaiting)
				case <-ctx.Done():
					return
				}
			}
		}
		for range running {
			go runsThere(g.inLine(ctx, &domain.Ticket{}).Place)
		}
		g.set("a", false) // which has one place
		var here, there atomic.Int64
		for range 120 {
			go func() {
				ticket := &domain.Ticket{}
				defer g.Leave(ticket)
				place, err := g.Admit(ctx, ticket, g.endpoints)
				if err != nil {
					return
				}
				if place.Endpoint.Peer {
					there.Add(1)
					runsThere(place)
					return
				}
				here.Add(1)
				time.Sleep(turn)
				place.Release()
			}()
		}
		time.Sleep(time.Minute)
		t.Logf("served in a minute: %d here, %d there", here.Load(), there.Load())
		assert.GreaterOrEqual(t, here.Load(), int64(90), "of 120")
		cancel()
	})
}
