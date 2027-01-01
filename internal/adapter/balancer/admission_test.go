package balancer

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// inBubble runs test on a fake clock. The dispatcher stops at its first look at an empty
// queue, which the bubble has to wait for.
func inBubble(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		test(t)
		time.Sleep(time.Second)
	})
}

func queueConfig() config.QueueConfig {
	return config.QueueConfig{Enabled: true, MaxWait: 10 * time.Minute, RetryAfter: time.Minute, AgeStep: time.Minute, MaxQueuedBytes: 1 << 20}
}

type gate struct {
	*Admission
	*swapFleet
	t    *testing.T
	down map[string]bool
	mu   sync.Mutex
}

// newGate puts an Admission before newSwapFleet's endpoints a, b and c, which have the
// given limits; 0 takes the endpoint down.
func newGate(t *testing.T, cfg config.QueueConfig, sticky bool, limits ...int) *gate {
	t.Helper()
	g := &gate{swapFleet: newSwapFleet(), t: t, down: map[string]bool{}}
	for i, endpoint := range g.endpoints {
		if i < len(limits) && limits[i] > 0 {
			endpoint.MaxActive = limits[i]
		} else {
			g.down[endpoint.Name] = true
		}
	}
	WithQueue()(g.selector)
	WithReservedSlots(3)(g.selector)
	var selector domain.EndpointSelector = g.selector
	var wrapper *StickySessionWrapper
	if sticky {
		wrapper = NewStickySessionWrapper(g.selector, defaultStickyConfig())
		selector = wrapper
	}
	g.Admission = NewAdmission(selector, g.selector, wrapper, cfg, func() []*domain.Endpoint {
		g.mu.Lock()
		defer g.mu.Unlock()
		return slices.DeleteFunc(slices.Clone(g.endpoints), func(e *domain.Endpoint) bool { return g.down[e.Name] })
	}, nil)
	return g
}

func (g *gate) set(name string, down bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down[name] = down
}

func (g *gate) admit(ctx context.Context) (*domain.Place, error) {
	return g.Admit(ctx, &domain.Ticket{}, g.endpoints)
}

// take is admit for a request that must not have to wait.
func (g *gate) take(ctx context.Context, want string) *domain.Place {
	g.t.Helper()
	place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
	if err != nil || place.Endpoint.Name != want {
		g.t.Fatalf("got %v, %v, want %s", place, err, want)
	}
	return place
}

func (g *gate) refused(ctx context.Context, status int) *domain.AdmissionError {
	g.t.Helper()
	place, err := g.admit(ctx)
	refusal, ok := errors.AsType[*domain.AdmissionError](err)
	if !ok || refusal.Status != status {
		g.t.Fatalf("got %v, %v, want a %d", place, err, status)
	}
	return refusal
}

func ranked(ctx context.Context, rank int) context.Context {
	return constants.WithRequestRank(ctx, domain.RequestRank{Rank: rank})
}

func session(ctx context.Context, key string) context.Context {
	return constants.WithStickyOutcome(constants.WithStickyAffinity(ctx, domain.StickyAffinity{Key: key, Source: "test"}), &domain.StickyOutcome{})
}

func outcome(ctx context.Context) string {
	o, _ := constants.GetStickyOutcome(ctx)
	return o.Result
}

// as lets a client without a keychain use every endpoint of these tests.
func as(ctx context.Context, client *domain.Client) context.Context {
	if client != nil && client.Keychain == nil {
		client.Keychain = make(map[string]domain.ClientCredential)
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			client.Keychain[name] = domain.ClientCredential{}
		}
	}
	return domain.WithClient(ctx, client)
}

// waitAll starts one request per context, in order, and returns a channel with the index
// of each as it gets its place. Each place is given back when hold has passed.
func (g *gate) waitAll(hold time.Duration, ctxs ...context.Context) <-chan int {
	got := make(chan int, len(ctxs))
	for i, ctx := range ctxs {
		go func() {
			ticket := &domain.Ticket{}
			// As the retry handler does: a place may be kept for it although it has one at a peer.
			defer g.Leave(ticket)
			place, err := g.Admit(ctx, ticket, g.endpoints)
			if err != nil {
				got <- -1
				return
			}
			got <- i
			time.Sleep(hold)
			place.Release()
		}()
		synctest.Wait()
	}
	return got
}

func order(got <-chan int, n int) []int {
	var all []int
	for range n {
		all = append(all, <-got)
	}
	return all
}

func (g *gate) assertIdle() {
	g.t.Helper()
	stats := g.Stats(nil, g.endpoints)
	if stats.Waiting != 0 || stats.QueuedBytes != 0 {
		g.t.Errorf("left in the queue: %+v", stats)
	}
	for _, client := range stats.Clients {
		if client.Running != 0 || client.Waiting != 0 || len(g.clients[client.Name].running) != 0 {
			g.t.Errorf("left over: %+v", client)
		}
	}
	for _, endpoint := range stats.Endpoints {
		if endpoint.Running != 0 {
			g.t.Errorf("left over: %+v", endpoint)
		}
	}
}

func TestAdmission_OrderAndWakeUp(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		ctx := modelCtx(t, "m")
		first := g.take(ctx, "a")
		got := g.waitAll(time.Second, ranked(ctx, 2), ranked(ctx, 2), ranked(ctx, 7), ranked(ctx, 5))
		if n := g.Stats(nil, nil).Waiting; n != 4 {
			t.Errorf("%d waiting", n)
		}
		start := time.Now()
		first.Release()
		first.Release()
		if all := order(got, 4); !slices.Equal(all, []int{2, 3, 0, 1}) {
			t.Errorf("order %v", all)
		}
		if took := time.Since(start); took != 3*time.Second {
			t.Errorf("a freed place must be taken at once, took %v", took)
		}
		time.Sleep(2 * time.Second)
		g.assertIdle()
	})
}

func TestAdmission_AgeRaisesRank(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		ctx := modelCtx(t, "m")
		first := g.take(ctx, "a")
		old := g.waitAll(time.Second, ranked(ctx, 2))
		time.Sleep(4 * time.Minute)
		young := g.waitAll(time.Second, ranked(ctx, 6), ranked(ctx, 7))
		first.Release()
		if got := <-young; got != 1 {
			t.Errorf("rank 7 is ahead of 2 + 4, got %d", got)
		}
		if <-old != 0 || len(young) != 0 {
			t.Error("of equals, the one that waited longest is next")
		}
		<-young
		time.Sleep(2 * time.Second)
	})
}

func TestAdmission_WaitingRaisesToSixAtMost(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		ctx := modelCtx(t, "m")
		first := g.take(ctx, "a")
		old := g.waitAll(time.Second, ranked(ctx, 0), ranked(ctx, 2), ranked(ctx, 7), ranked(ctx, 8))
		time.Sleep(9 * time.Minute)
		young := g.waitAll(time.Second, ranked(ctx, 6), ranked(ctx, 7), ranked(ctx, 8), ranked(ctx, 9))
		first.Release()
		if got := order(young, 3); !slices.Equal(got, []int{3, 2, 1}) {
			t.Errorf("of those that came now %v, want 9, 8 and 7", got)
		}
		if got := order(old, 4); !slices.Equal(got, []int{3, 2, 0, 1}) {
			t.Errorf("of those that waited for long %v, want 8, 7, and then as equals by arrival", got)
		}
		if got := <-young; got != 0 {
			t.Errorf("got %d, want the new 6 last", got)
		}
		time.Sleep(2 * time.Second)
	})
}

func TestAdmission_ReservedSlots(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 2, 2)
		g.endpoints[0].ReservedSlots, g.endpoints[1].ReservedSlots = 1, 1
		ctx := modelCtx(t, "m")
		g.report("m", "m")
		agent, user := ranked(ctx, 2), ranked(ctx, 5)
		g.take(agent, "a")
		b := g.take(agent, "b")
		got := g.waitAll(0, agent)
		g.take(user, "a")
		g.take(user, "b")
		select {
		case <-got:
			t.Fatal("the last places are not for agents")
		default:
		}
		b.Release()
		time.Sleep(time.Second)
		select {
		case <-got:
			t.Fatal("one user runs on b, so its other place is the kept one")
		default:
		}
		g.Close()
		if <-got != -1 {
			t.Error("closing refuses who waits")
		}
	})
}

func TestAdmission_WaitsForChanges(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		ctx := modelCtx(t, "m")
		soon := func(what string, change func(g *gate)) {
			g := newGate(t, queueConfig(), false, 1)
			g.take(ctx, "a")
			got := g.waitAll(0, ctx)
			change(g)
			start := time.Now()
			if <-got != 0 || time.Since(start) > admissionTick {
				t.Errorf("%s: noticed after %v", what, time.Since(start))
			}
		}
		soon("a host is back", func(g *gate) { g.set("b", false) })
		soon("a request that did not wait here ends", func(g *gate) { g.DecrementConnections(g.endpoints[0]) })
		soon("a poll shows a free slot", func(g *gate) {
			b := g.endpoints[1]
			b.MaxActive, b.Availability = 1, domain.NewAvailability(nil, false, 0)
			b.Availability.SetBackend(domain.BackendState{At: time.Now(), Others: 1})
			g.set("b", false)
			time.Sleep(time.Second)
			if n := g.Stats(nil, nil).Waiting; n != 1 {
				t.Errorf("%d waiting while others use the slot", n)
			}
			b.Availability.SetBackend(domain.BackendState{At: time.Now()})
		})
	})
}

func TestAdmission_NobodyWaitsForAnothersHost(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 1)
		g.report("m", "n")
		g.take(modelCtx(t, "m"), "a")
		waits := g.waitAll(0, ranked(modelCtx(t, "m"), 9))
		// b holds n, which is idle, but m is loaded on a: the request for m takes it.
		if <-waits != 0 {
			t.Fatal("an idle model may be replaced")
		}
		g = newGate(t, queueConfig(), false, 1, 1)
		g.report("m", "m")
		all := g.endpoints
		ctx := ranked(modelCtx(t, "m"), 9)
		g.take(ctx, "a")
		go func() { _, _ = g.Admit(ctx, &domain.Ticket{}, all[:1]) }()
		synctest.Wait()
		if n := g.Stats(nil, nil).Waiting; n != 1 {
			t.Fatalf("%d waiting", n)
		}
		g.take(ranked(modelCtx(t, "m"), 0), "b")
		g.Close()
	})
}

func TestAdmission_SwapsWithPatience(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 4)
		report := time.NewTicker(time.Second)
		defer report.Stop()
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-report.C:
					g.report("m")
				case <-stop:
					return
				}
			}
		}()
		g.report("m")
		g.take(modelCtx(t, "m"), "a")
		start := time.Now()
		if place, err := g.admit(modelCtx(t, "n")); err != nil || place.Endpoint.Name != "a" {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited < busyModelPatience || waited > busyModelPatience+time.Second {
			t.Errorf("replaced a busy model after %v", waited)
		}
		close(stop)
	})
}

func TestAdmission_Limits(t *testing.T) {
	client := &domain.Client{Name: "agent", MaxConcurrent: 2, Keychain: map[string]domain.ClientCredential{
		"a": {MaxConcurrent: 1}, "b": {}, "c": {},
	}}
	t.Run("waiting", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			g := newGate(t, queueConfig(), false, 9, 9)
			g.report("m", "m")
			ctx := as(modelCtx(t, "m"), client)
			first := g.take(ctx, "a")
			g.take(ctx, "b") // a has room, but not for this client
			got := g.waitAll(0, ctx)
			g.take(modelCtx(t, "m"), "a")
			time.Sleep(3 * time.Second)
			stats := g.Stats(client, g.endpoints)
			all := g.Stats(nil, g.endpoints)
			if stats.LongestWaitMs != 3000 || stats.Clients[0].LongestWaitMs != 3000 || all.LongestWaitMs != 3000 {
				t.Errorf("the longest wait: %+v, %+v", stats, all)
			}
			if len(stats.Clients) != 1 || stats.Clients[0].Running != 2 || stats.Clients[0].Waiting != 1 || len(stats.Endpoints) != 0 {
				t.Errorf("a client sees its own numbers: %+v", stats)
			}
			first.Release()
			if <-got != 0 {
				t.Error("its own request ended")
			}
		})
	})
	t.Run("not waiting", func(t *testing.T) {
		g := newGate(t, config.QueueConfig{}, false, 9, 9)
		ctx := as(modelCtx(t, "m"), client)
		first, _ := g.admit(ctx)
		second, _ := g.admit(ctx)
		if first == nil || second == nil || first.Endpoint == second.Endpoint {
			t.Fatalf("got %v and %v", first, second)
		}
		if refusal := g.refused(ctx, http.StatusTooManyRequests); refusal.RetryAfter <= 0 {
			t.Error("say when to come back")
		}
		first.Release()
		if _, err := g.admit(ctx); err != nil {
			t.Error(err)
		}
	})
}

func TestAdmission_Refusals(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		ctx := modelCtx(t, "m")
		cfg := queueConfig()
		cfg.MaxQueued, cfg.MaxQueuedPerClient, cfg.MaxQueuedBytes = 2, 1, 100
		g := newGate(t, cfg, false, 1)
		g.take(ctx, "a")
		start := time.Now()
		if refusal := g.refused(ctx, 503); refusal.Waited != cfg.MaxWait || refusal.RetryAfter != time.Minute || time.Since(start) != cfg.MaxWait {
			t.Errorf("gave up after %v: %+v", time.Since(start), refusal)
		}
		if refusal := g.refused(domain.WithViaOlla(ctx), 503); refusal.RetryAfter != peerRetryAfter || refusal.Waited != 0 {
			t.Errorf("another Olla does the waiting: %+v", refusal)
		}
		one, two := as(ctx, &domain.Client{Name: "one"}), as(ctx, &domain.Client{Name: "two"})
		got := g.waitAll(0, one)
		g.refused(one, 429)
		if _, err := g.Admit(two, &domain.Ticket{BodyBytes: 101}, g.endpoints); err == nil || !strings.Contains(err.Error(), "too many") {
			t.Errorf("bodies are bounded: %v", err)
		}
		more := g.waitAll(0, two)
		g.refused(ctx, 503)
		g.Close()
		if <-got != -1 || <-more != -1 {
			t.Error("closing refuses who waits")
		}
		g.refused(ctx, 503)

		big := newGate(t, cfg, false, 1)
		big.take(ctx, "a")
		cancelled, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() {
			_, err := big.Admit(cancelled, &domain.Ticket{BodyBytes: 1 << 30}, big.endpoints)
			done <- err
		}()
		synctest.Wait()
		if big.Stats(nil, nil).Waiting != 1 {
			t.Error("one large body may always wait")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if s := big.Stats(nil, nil); s.Waiting != 0 || s.QueuedBytes != 0 {
			t.Errorf("a client that left does not wait: %+v", s)
		}
	})
}

func TestAdmission_CountsWhatNeverStarted(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		started := time.Now()
		busy := g.take(t.Context(), "a")
		agents, voice := as(t.Context(), &domain.Client{Name: "agents", Keychain: map[string]domain.ClientCredential{"a": {}}}),
			as(t.Context(), &domain.Client{Name: "voice", Keychain: map[string]domain.ClientCredential{"a": {}}})

		g.refused(agents, http.StatusServiceUnavailable) // out of time
		leaving, leave := context.WithTimeout(agents, time.Second)
		defer leave()
		if _, err := g.admit(leaving); err == nil {
			t.Fatal("got a place")
		}
		// The next two are tried again, here or by who sent them.
		ticket := &domain.Ticket{NoWait: true}
		if _, err := g.Admit(voice, ticket, g.endpoints); err == nil {
			t.Fatal("got a place")
		}
		g.refused(domain.WithViaOlla(voice), http.StatusServiceUnavailable)
		if got := g.Stats(nil, nil).NotStarted; got != (domain.NotStarted{Refused: 1, GivenUp: 1}) {
			t.Errorf("total %+v", got)
		}
		ticket.NoWait = false
		if _, err := g.Admit(voice, ticket, g.endpoints); err == nil {
			t.Fatal("got a place")
		}
		busy.Release()
		if place, err := g.admit(voice); err != nil {
			t.Fatal(err)
		} else {
			place.Release()
		}

		all := g.Stats(nil, nil)
		if !all.Since.Equal(started) || all.NotStarted != (domain.NotStarted{Refused: 2, GivenUp: 1}) {
			t.Errorf("since %v, %+v", all.Since, all.NotStarted)
		}
		own := g.Stats(domain.ClientFrom(voice), nil)
		if own.NotStarted != (domain.NotStarted{Refused: 1}) || len(own.Clients) != 1 || own.Clients[0].NotStarted != own.NotStarted {
			t.Errorf("voice sees %+v", own)
		}
	})
}

func TestAdmission_CountsRefusalsWithoutQueue(t *testing.T) {
	g := newGate(t, config.QueueConfig{}, false, 5)
	client := &domain.Client{Name: "agents", MaxConcurrent: 1, Keychain: map[string]domain.ClientCredential{"a": {}}}
	place, err := g.admit(as(t.Context(), client))
	if err != nil {
		t.Fatal(err)
	}
	defer place.Release()
	g.refused(as(t.Context(), client), http.StatusTooManyRequests)
	if got := g.Stats(nil, nil); got.Refused != 1 || got.Clients[0].Refused != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestAdmission_PinnedChats(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 1, 1)
		g.report("m", "m")
		ctx := modelCtx(t, "m")
		g.take(session(ctx, "chat"), "a").Release()
		busy := g.take(ctx, "a")

		turn := session(ctx, "chat")
		got := g.waitAll(0, turn)
		time.Sleep(time.Minute)
		if g.Stats(nil, nil).Waiting != 1 {
			t.Fatal("b is free, but a has the cache")
		}
		busy.Release()
		if <-got != 0 || outcome(turn) != "hit" {
			t.Errorf("sticky %s", outcome(turn))
		}

		// Down: move at once, and stay there.
		g.set("a", true)
		turn = session(ctx, "chat")
		g.take(turn, "b").Release()
		if outcome(turn) != "repin" {
			t.Errorf("sticky %s", outcome(turn))
		}
		g.set("a", false)
		turn = session(ctx, "chat")
		g.take(turn, "b")

		// Full for the whole time: move at the end.
		turn = session(ctx, "chat")
		start := time.Now()
		if place, err := g.admit(turn); err != nil || place.Endpoint.Name != "a" || time.Since(start) != 10*time.Minute {
			t.Errorf("got %v, %v after %v", place, err, time.Since(start))
		}

		// Declined: that is not a full host.
		g = newGate(t, queueConfig(), true, 1, 1)
		g.report("m", "m")
		g.take(session(ctx, "chat"), "a").Release()
		ticket := &domain.Ticket{NoWait: true}
		ticket.Decline(g.endpoints[0].URLString, time.Now().Add(time.Second))
		if place, err := g.Admit(session(ctx, "chat"), ticket, g.endpoints); err != nil || place.Endpoint.Name != "b" {
			t.Errorf("got %v, %v", place, err)
		}
	})
}

// Leaving a host costs reading the chat again, which takes as long as the host says.
func TestAdmission_PinPatienceByReadSpeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 1, 1)
		g.sticky.cfg.MaxWaitSeconds = 60
		w := &waiter{ctx: context.WithValue(t.Context(), constants.ContextModelKey, "m"), since: time.Now(), ticket: &domain.Ticket{PromptTokens: 30_000}}
		leavesAfter := func(speed float64) time.Duration {
			host := &domain.Endpoint{Availability: domain.NewAvailability(nil, false, 0)}
			host.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}, Traits: map[string]domain.ModelTraits{"m": {ReadTPS: speed}}})
			for waited := time.Second; ; waited += time.Second {
				if g.pinTooSlow(w, host, w.since.Add(waited)) {
					return waited
				}
			}
		}
		for speed, want := range map[float64]time.Duration{0: 20 * time.Second, 3000: 10 * time.Second, 300: time.Minute, 30_000: 5 * time.Second} {
			if got := leavesAfter(speed); got != want {
				t.Errorf("at %v tokens/s it leaves after %v, want %v", speed, got, want)
			}
		}
	})
}

// A host was away for a while and its chats settled on smaller ones. They must not queue
// there for long once it is back with free places.
func TestAdmission_PinnedChatsMoveToFreeHost(t *testing.T) {
	setup := func(t *testing.T, loadedOnB string) (g *gate, ctx context.Context) {
		t.Helper()
		g = newGate(t, queueConfig(), true, 1, 1)
		g.sticky.cfg.MaxWaitSeconds = 60
		g.report("m", loadedOnB)
		go func() { // hosts go on reporting, and an old report counts for nothing
			for {
				select {
				case <-t.Context().Done():
					return
				case <-time.After(5 * time.Second):
					g.report("m", loadedOnB)
				}
			}
		}()
		ctx = modelCtx(t, "m")
		g.take(session(ctx, "chat"), "a").Release()
		g.take(ctx, "a")
		return g, ctx
	}
	// wait returns where the chat's next turn went and after how long.
	wait := func(g *gate, turn context.Context, ticket *domain.Ticket) (string, time.Duration) {
		start := time.Now()
		place, err := g.Admit(turn, ticket, g.endpoints)
		if err != nil {
			t.Fatal(err)
		}
		defer place.Release()
		return place.Endpoint.Name, time.Since(start).Truncate(time.Second)
	}

	for name, tc := range map[string]struct {
		ticket domain.Ticket
		want   time.Duration
	}{
		"short chat":              {domain.Ticket{}, 5 * time.Second},
		"by its tokens":           {domain.Ticket{PromptTokens: 30_000, Tokens: 90_000, BodyBytes: 1000}, 20 * time.Second},
		"by its size":             {domain.Ticket{BodyBytes: 120_000}, 20 * time.Second},
		"very long chat":          {domain.Ticket{PromptTokens: 900_000}, 60 * time.Second},
		"has waited before":       {domain.Ticket{PromptTokens: 30_000, Waited: 15 * time.Second}, 5 * time.Second},
		"has waited long already": {domain.Ticket{Waited: time.Minute}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g, ctx := setup(t, "m")
				turn := session(ctx, "chat")
				if host, after := wait(g, turn, &tc.ticket); host != "b" || after != tc.want || outcome(turn) != "repin" {
					t.Errorf("went to %s after %v, sticky %s", host, after, outcome(turn))
				}
				turn = session(ctx, "chat")
				g.take(turn, "b").Release()
				if outcome(turn) != "hit" {
					t.Errorf("the pin did not move: %s", outcome(turn))
				}
			})
		})
	}

	t.Run("no other place free", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			g, ctx := setup(t, "m")
			other := g.take(ctx, "b")
			got := g.waitAll(0, session(ctx, "chat"))
			time.Sleep(2 * time.Minute)
			if len(got) != 0 {
				t.Fatal("no place was free")
			}
			released := time.Now()
			other.Release()
			if <-got != 0 || time.Since(released) > time.Second {
				t.Errorf("took %v", time.Since(released))
			}
		})
	})

	t.Run("a move loads nothing", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			for _, loaded := range []string{"", "other"} {
				g, ctx := setup(t, loaded)
				if host, after := wait(g, session(ctx, "chat"), &domain.Ticket{}); after < 9*time.Minute {
					t.Errorf("with %q loaded it went to %s after %v", loaded, host, after)
				}
			}
		})
	})

	t.Run("from another Olla", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			g, ctx := setup(t, "m")
			if host, after := wait(g, domain.WithViaOlla(session(ctx, "chat")), &domain.Ticket{}); host != "b" || after != 0 {
				t.Errorf("went to %s after %v", host, after)
			}
		})
	})
}

func TestAdmission_NextTryKeepsItsAge(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 1)
		ctx := modelCtx(t, "m")
		first := g.take(ctx, "a")
		g.refused(ranked(session(ctx, "chat"), 2), 503)
		time.Sleep(time.Minute)
		got := g.waitAll(time.Second, ranked(session(ctx, "new"), 5), ranked(session(ctx, "chat"), 2))
		first.Release()
		if all := order(got, 2); !slices.Equal(all, []int{1, 0}) {
			t.Errorf("order %v", all)
		}
		time.Sleep(2 * time.Second)
	})
}

// Many requests come, run and leave at random. At no time may a limit be exceeded, and in
// the end every request must have been answered and everything given back.
func TestAdmission_Random(t *testing.T) {
	cfg := queueConfig()
	cfg.MaxWait = 5 * time.Minute // out of reach also for a busy machine under -race
	g := newGate(t, cfg, true, 4, 2, 2)
	g.endpoints[0].ReservedSlots, g.endpoints[1].ReservedSlots = 1, 1
	clients := []*domain.Client{
		{Name: "user", Keychain: map[string]domain.ClientCredential{"a": {}, "b": {}, "c": {}}},
		{Name: "agent", MaxConcurrent: 3, Keychain: map[string]domain.ClientCredential{"a": {}, "b": {MaxConcurrent: 1}, "c": {MaxConcurrent: 1}}},
	}
	var running [3]atomic.Int64
	var byClient [2]atomic.Int64
	var agentOn [3]atomic.Int64
	var served, left atomic.Int64

	churn, stop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(churn)
		for {
			select {
			case <-stop:
				g.set("c", false)
				return
			case <-time.After(3 * time.Millisecond):
				g.set("c", rand.IntN(2) == 0)
				g.report("m", "m", "m")
			}
		}
	}()

	var wg sync.WaitGroup
	for i := range 600 {
		wg.Go(func() {
			who := i % 2
			ctx, cancel := context.WithCancel(as(modelCtx(t, "m"), clients[who]))
			defer cancel()
			ctx = ranked(session(ctx, string(rune('A'+i%23))), 6-4*who)
			time.Sleep(time.Duration(rand.IntN(100)) * time.Millisecond)
			if rand.IntN(4) == 0 {
				time.AfterFunc(time.Duration(rand.IntN(40))*time.Millisecond, cancel)
			}
			ticket := &domain.Ticket{BodyBytes: 10}
			for range 1 + rand.IntN(2) {
				place, err := g.Admit(ctx, ticket, g.endpoints)
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						t.Errorf("refused: %v", err)
					}
					left.Add(1)
					return
				}
				host := slices.Index([]string{"a", "b", "c"}, place.Endpoint.Name)
				if n := running[host].Add(1); n > int64(place.Endpoint.MaxActive) {
					t.Errorf("%d running on %s", n, place.Endpoint.Name)
				}
				if n := byClient[who].Add(1); who == 1 && n > 3 {
					t.Errorf("%d running for the agent", n)
				}
				if who == 1 {
					limit := []int64{3, 1, 1}[host]
					if n := agentOn[host].Add(1); n > limit {
						t.Errorf("%d agent requests on %s", n, place.Endpoint.Name)
					}
				}
				time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
				if who == 1 {
					agentOn[host].Add(-1)
				}
				byClient[who].Add(-1)
				running[host].Add(-1)
				place.Release()
				place.Release()
				served.Add(1)
			}
		})
	}
	wg.Wait()
	close(stop)
	<-churn
	g.assertIdle()
	if served.Load() < 300 || left.Load() == 0 {
		t.Errorf("served %d, left %d", served.Load(), left.Load())
	}
}

func TestReservedSlotsWithoutQueue(t *testing.T) {
	f := newSwapFleet()
	WithReservedSlots(3)(f.selector)
	f.endpoints[0].ReservedSlots = 1
	f.report("m", "m", "m")
	f.selector.IncrementConnections(f.endpoints[0])
	ctx := modelCtx(t, "m")
	if got := f.pick(t, ranked(ctx, 2)); got != "b" {
		t.Errorf("rank 2 got %s", got)
	}
	if got := f.pick(t, ranked(ctx, 4)); got != "a" {
		t.Errorf("rank 4 got %s", got)
	}
	offers := []FleetOffer{{ID: "m", Candidates: map[string][]string{f.endpoints[0].URLString: {"m"}}}}
	for rank, want := range map[int]int{2: 0, 9: 1} {
		if report := f.selector.Fleet(ranked(t.Context(), rank), f.endpoints[:1], offers); report.Free != want || report.Models[0].Slots.Loaded != want {
			t.Errorf("rank %d: %+v", rank, report)
		}
	}
	for _, endpoint := range f.endpoints {
		endpoint.LoadedModelsURLString = ""
	}
	if got := f.pick(t, ranked(ctx, 2)); got != "b" {
		t.Errorf("without model reports rank 2 got %s", got)
	}
}
