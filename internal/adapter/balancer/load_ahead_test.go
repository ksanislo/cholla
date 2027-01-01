package balancer

import (
	"context"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// aheadGate is joinGate with a and b at the same priority, and c below them.
func aheadGate(t *testing.T, limits, percent []int, loaded ...string) *gate {
	t.Helper()
	g := joinGate(t, limits, percent)
	g.endpoints[1].Priority = g.endpoints[0].Priority
	g.models.LoadEmptyAt(50)
	g.report(loaded...)
	return g
}

// offers is a peer with two places on a host that has m loaded, or nothing.
func (g *gate) offers(i int, loaded bool) {
	g.endpoints[i].Peer, g.endpoints[i].Priority = true, 80
	slots := domain.FleetSlots{Empty: 2}
	if loaded {
		slots = domain.FleetSlots{Loaded: 2}
	}
	g.models.SetFleet(g.endpoints[i].URLString, &domain.FleetReport{Free: 2, Models: []domain.FleetModel{{ID: "m", Loaded: &loaded, Slots: slots}}}, time.Now())
}

// asks has a new conversation come, and returns where it goes and what is to be loaded for later.
func (g *gate) asks(ctx context.Context) (went string, ahead *domain.LoadAhead) {
	g.t.Helper()
	ahead = &domain.LoadAhead{}
	return g.next(domain.WithLoadAhead(ctx, ahead)), ahead
}

func (g *gate) wantAhead(ctx context.Context, went, loads string) *domain.LoadAhead {
	g.t.Helper()
	got, ahead := g.asks(ctx)
	var name string
	if ahead.Endpoint != nil {
		name = ahead.Endpoint.Name
	}
	if got != went || name != loads {
		g.t.Errorf("went to %q and %q loads, want %q and %q", got, name, went, loads)
	}
	return ahead
}

func TestLoadAhead_WhenItsTurnHasCome(t *testing.T) {
	for _, tt := range []struct {
		name    string
		limits  []int
		percent []int
		loaded  []string
		running []int
		setup   func(g *gate)
		went    string
		loads   string
	}{
		{"idle", []int{16, 2}, nil, []string{"m"}, []int{0}, nil, "a", ""},
		{"a request now and then", []int{16, 2}, nil, []string{"m"}, []int{1}, nil, "a", ""},
		{"just below half", []int{16, 2}, nil, []string{"m"}, []int{7}, nil, "a", ""},
		{"half", []int{16, 2}, nil, []string{"m"}, []int{8}, nil, "a", "b"},
		{"only a trial", []int{16, 2}, nil, []string{"m"}, []int{15}, func(g *gate) { g.endpoints[1].Availability = domain.NewAvailability(nil, false, 0).WithoutLoads() }, "a", ""},
		{"switched off", []int{16, 2}, nil, []string{"m"}, []int{15}, func(g *gate) { g.models.LoadEmptyAt(0) }, "a", ""},
		{"a small host answers one request alone", []int{2, 16}, nil, []string{"m"}, []int{0}, nil, "a", ""},
		{"and has help for the next", []int{2, 16}, nil, []string{"m"}, []int{1}, nil, "a", "b"},
		{"a host without a limit is never filled", []int{16, 2}, nil, []string{"m"}, []int{20}, func(g *gate) { g.endpoints[0].MaxActive = 0 }, "a", ""},

		{"join, below the mark", []int{16, 2, 2}, []int{0, 0, 50}, []string{"m", "m"}, []int{8, 0}, nil, "b", ""},
		{"join, at the mark", []int{16, 2, 2}, []int{0, 0, 50}, []string{"m", "m"}, []int{7, 2}, nil, "a", "c"},
		{"its own mark counts, not the general one", []int{16, 2, 2}, []int{0, 0, 80}, []string{"m", "m"}, []int{12, 1}, nil, "b", ""},
		{"the higher priority loads first", []int{16, 2, 2}, []int{0, 0, 50}, []string{"m"}, []int{9}, nil, "a", "b"},
		{"a lower one without a mark waits until the others are full", []int{16, 0, 2}, nil, []string{"m"}, []int{15}, nil, "a", ""},
		{"then the request has it loaded, as ever", []int{16, 0, 2}, nil, []string{"m"}, []int{16}, nil, "c", ""},
		{"work goes past it to a lower one", []int{16, 0, 2}, nil, []string{"", "", "m"}, []int{0, 0, 1}, nil, "c", "a"},
		{"but a single request is no work", []int{16, 0, 2}, nil, []string{"", "", "m"}, nil, nil, "c", ""},

		{"nothing is replaced", []int{16, 2}, nil, []string{"m", "x"}, []int{12}, nil, "a", ""},
		{"held or down", []int{16, 2}, nil, []string{"m"}, []int{12}, func(g *gate) { g.set("b", true) }, "a", ""},
		{"only when loaded", []int{16, 2}, nil, []string{"m"}, []int{12}, func(g *gate) {
			g.endpoints[1].Availability = domain.NewAvailability(nil, true, 0)
		}, "a", ""},
		{"it could not load the model lately", []int{16, 2}, nil, []string{"m"}, []int{12}, func(g *gate) {
			g.endpoints[1].Availability = domain.NewAvailability(nil, false, 0)
			g.endpoints[1].Availability.SetBackend(domain.BackendState{At: time.Now(), Paused: "failed", Coming: "m"})
		}, "a", ""},
		{"it refused to", []int{16, 2}, nil, []string{"m"}, []int{12}, func(g *gate) {
			g.endpoints[1].Availability = domain.NewAvailability(nil, false, 0)
			g.endpoints[1].Availability.DeclineLoad("m")
		}, "a", ""},
		{"it is busy with something it does not list", []int{16, 2}, nil, []string{"m"}, []int{12, 1}, nil, "a", ""},
		{"it has not said what it holds", []int{16, 2}, nil, []string{"m"}, []int{12}, func(g *gate) { g.models.Forget(g.endpoints[1].URLString) }, "a", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := aheadGate(t, tt.limits, tt.percent, tt.loaded...)
				for i, n := range tt.running {
					g.running(g.endpoints[i].Name, n)
				}
				if tt.setup != nil {
					tt.setup(g)
				}
				g.wantAhead(modelCtx(t, "m"), tt.went, tt.loads)
			})
		})
	}
}

// The fault: the peer's host had been restarted, and a host with a lower priority got its work.
func TestLoadAhead_Peer(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{16, 2, 2}, []int{0, 50, 50}, "m", "", "m")
		g.offers(1, false)
		g.endpoints[2].Priority = 60
		ctx := modelCtx(t, "m")
		g.running("a", 7)
		g.wantAhead(ctx, "a", "")
		g.running("a", 1)
		ahead := g.wantAhead(ctx, "c", "b")

		// The peer expects the load by now and calls the model loaded, but nobody is to wait for it.
		g.offers(1, true)
		g.wantAhead(ctx, "c", "")
		ahead.Done(false)
		g.wantAhead(ctx, "c", "")
		time.Sleep(time.Second)
		g.report("m", "", "m")
		g.offers(1, true)
		g.wantAhead(ctx, "b", "")
	})
}

// starts has an endpoint say that it is loading m.
func (g *gate) starts(i int) {
	g.models.SetLoaded(g.endpoints[i].URLString, []string{"m"}, time.Now(), "m")
}

// The fault: llama-swap lists a model from the moment it begins to load. That counted as loaded,
// so from the next poll on requests went there and sat through the load.
func TestLoadAhead_TheHostSaysThatItLoads(t *testing.T) {
	for name, tt := range map[string]struct{ ended, failed bool }{
		"the request that made it load waits": {}, "it was answered early": {ended: true}, "it was lost": {ended: true, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := aheadGate(t, []int{16, 2}, nil, "m")
				g.running("a", 8)
				ctx := modelCtx(t, "m")
				ahead := g.wantAhead(ctx, "a", "b")
				if tt.ended {
					ahead.Done(tt.failed)
				}
				for range 5 * 30 { // a large model
					time.Sleep(2 * time.Second)
					g.report("m")
					g.starts(1)
					g.wantAhead(ctx, "a", "")
				}
				if !tt.ended {
					ahead.Done(false)
				}
				g.report("m", "m")
				g.wantAhead(ctx, "b", "")
			})
		})
	}
}

func TestLoadAhead_WithoutTheQueue(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{16, 2}, nil, "m")
		g.running("a", 8)
		ahead := &domain.LoadAhead{}
		got, err := g.selector.Select(domain.WithLoadAhead(modelCtx(t, "m"), ahead), g.live())
		if err != nil || got.Name != "a" || ahead.Endpoint != g.endpoints[1] || ahead.Model != "m" {
			t.Errorf("%v, %v, %+v", got, err, ahead)
		}
	})
}

func TestLoadAhead_OneAtATimeAndNotAgainAtOnce(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{16, 2, 2}, nil, "m", "", "x")
		ctx := modelCtx(t, "m")
		g.running("a", 8)
		ahead := g.wantAhead(ctx, "a", "b")
		g.wantAhead(ctx, "a", "")
		// Another model must not end the load.
		if got := g.next(modelCtx(t, "y")); got != "c" {
			t.Errorf("y went to %s", got)
		}
		g.report("m", "", "x")
		time.Sleep(time.Minute) // never loaded
		g.report("m", "", "x")
		g.wantAhead(ctx, "a", "")
		ahead.Done(false)
		time.Sleep(domain.FailedLoadPause - time.Second)
		g.report("m", "", "x")
		g.wantAhead(ctx, "a", "")
		time.Sleep(time.Second)
		g.wantAhead(ctx, "a", "b")
	})
}

// The places of a host that is loading count for the next one's mark.
func TestLoadAhead_TheNextHostIsNotLoadedForTheSameWork(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{16, 2, 2}, []int{0, 0, 50}, "m")
		ctx := modelCtx(t, "m")
		g.running("a", 8)
		g.wantAhead(ctx, "a", "b")
		g.running("b", 1) // the request that makes it load
		g.wantAhead(ctx, "a", "")
		g.running("a", 1)
		g.wantAhead(ctx, "a", "c")
	})
}

// A host that unloads when it is idle gets loaded once for the work there is, not over and over
// for single requests.
func TestLoadAhead_LittleWorkLeavesItEmpty(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{16, 2}, nil, "m")
		for range 100 {
			time.Sleep(3 * time.Minute)
			g.report("m")
			g.wantAhead(modelCtx(t, "m"), "a", "")
		}
	})
}

// A chat's next turn stays where it is, and is no reason to load anything.
func TestLoadAhead_NotForPinnedChats(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{16, 2}, nil, "m")
		chat := session(modelCtx(t, "m"), "chat")
		g.take(chat, "a").Release()
		g.running("a", 12)
		g.wantAhead(chat, "a", "")
	})
}

func TestLoadAhead_PauseAfterwards(t *testing.T) {
	const short = domain.FailedLoadPause
	for _, tt := range []struct {
		name   string
		failed bool
		then   func(g *gate) // after the answer
		pause  time.Duration
	}{
		{"it worked", false, func(g *gate) { g.report("m", "m") }, loadedAheadPause},
		{"it loads after its answer", false, func(g *gate) {
			g.report("m", "")
			time.Sleep(time.Minute)
			g.report("m", "m")
		}, loadedAheadPause},
		{"it failed", true, func(g *gate) { g.report("m", "") }, short},
		{"it never got the model", false, func(g *gate) { g.report("m", "") }, short},
		{"it failed, and a request had it loaded", true, func(g *gate) { g.report("m", "m") }, short},
		{"it was restarted since", false, func(g *gate) {
			g.report("m", "m")
			g.models.Forget(g.endpoints[1].URLString)
		}, short},
		{"a peer", false, func(g *gate) { g.offers(1, true) }, loadedAheadPause},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := aheadGate(t, []int{16, 2}, nil, "m")
				empty := func() { g.report("m", "") }
				if tt.name == "a peer" {
					g.endpoints[1].JoinAtPercent = 50
					empty = func() { g.report("m", ""); g.offers(1, false) }
				}
				empty()
				g.running("a", 12)
				ctx := modelCtx(t, "m")
				ahead := g.wantAhead(ctx, "a", "b")
				time.Sleep(30 * time.Second)
				ahead.Done(tt.failed)
				ended := time.Now()
				tt.then(g)
				time.Sleep(tt.pause - time.Since(ended) - time.Second)
				empty()
				g.wantAhead(ctx, "a", "")
				time.Sleep(time.Second)
				empty()
				g.wantAhead(ctx, "a", "b")
			})
		})
	}
}

// Only a load that nobody waited for starts the long pause.
func TestLoadAhead_ARequestsOwnLoadDoesNotCount(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := aheadGate(t, []int{4, 2}, nil, "m")
		ctx := modelCtx(t, "m")
		g.running("a", 4)
		g.take(ctx, "b").Release()
		g.report("m", "m")
		g.selector.DecrementConnections(g.endpoints[0])
		g.report("m", "")
		g.wantAhead(ctx, "a", "b")
	})
}

// A request must not be refused while the load it waits for may still succeed.
func TestTheLongestWaitOutlastsALoad(t *testing.T) {
	if wait := config.DefaultConfig().Proxy.Queue.MaxWait; wait <= pendingLoadMax {
		t.Errorf("a request waits %v at most, a load may take %v", wait, pendingLoadMax)
	}
}
