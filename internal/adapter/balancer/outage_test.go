package balancer

import (
	"context"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// A chat whose host goes out is answered elsewhere. It goes back if the host is there again
// before a second check has failed, and still has its model.
func TestSticky_BackAfterABriefOutage(t *testing.T) {
	const back, stays = "a", "b"
	for _, tt := range []struct {
		name string
		// during is what happens after the first turn elsewhere.
		during func(g *gate)
		want   string
	}{
		{"back before the second check", func(g *gate) {}, back},
		{"back with nothing loaded", func(g *gate) { g.models.SetLoaded(g.endpoints[0].URLString, nil, time.Now()) }, stays},
		{"back, but lost in between", func(g *gate) {
			g.endpoints[0].Availability.NoteCheck(false, false)
			g.endpoints[0].Availability.NoteCheck(false, false)
		}, stays},
		{"back, but started anew", func(g *gate) {
			g.endpoints[0].Availability.SetBackend(domain.BackendState{At: time.Now(), StartedAt: time.Now(), Loaded: []string{"m"}})
		}, stays},
	} {
		for _, queue := range []bool{true, false} {
			for source, affinity := range map[string]func(turn string) domain.StickyAffinity{
				"session": func(string) domain.StickyAffinity {
					return domain.StickyAffinity{Key: "id", Source: stickySourceSessionHeader}
				},
				"conversation": func(turn string) domain.StickyAffinity {
					return domain.StickyAffinity{Key: turn, Source: StickySourceConversation, Lookup: []string{turn[1:]}}
				},
			} {
				t.Run(tt.name+", "+source+map[bool]string{true: ", queue", false: ""}[queue], func(t *testing.T) {
					inBubble(t, func(t *testing.T) {
						cfg := queueConfig()
						cfg.Enabled = queue
						g := newGate(t, cfg, true, 2, 2)
						for _, endpoint := range g.endpoints {
							endpoint.Availability = domain.NewAvailability(nil, false, 0)
						}
						turns := "1"
						say := func(want string, endpoints []*domain.Endpoint) context.Context {
							t.Helper()
							turns = "x" + turns
							ctx := chat(modelCtx(t, "m"), affinity(turns))
							place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, endpoints)
							if err != nil || place.Endpoint.Name != want {
								t.Fatalf("got %v, %v, want %s", place, err, want)
							}
							time.Sleep(time.Second)
							place.Release()
							return ctx
						}
						g.report("m", "m")
						host := g.endpoints[0].Availability
						say("a", g.endpoints)

						g.set("a", true)
						host.SetOut(true)
						say("b", g.endpoints[1:2])
						say("b", g.endpoints[1:2])
						tt.during(g)
						g.set("a", false)
						host.SetOut(false)
						host.NoteCheck(true, true)
						if tt.want == back {
							// Before it says what it has loaded, it may as well have been restarted.
							say("b", g.endpoints)
							g.report("m", "m")
						}
						say(tt.want, g.endpoints)
						g.report("m", "m") // for somebody else, if it had lost it
						if got := outcome(say(tt.want, g.endpoints)); got != "hit" {
							t.Errorf("it is not at home there: %s", got)
						}
					})
				})
			}
		}
	}
}

// What a host had loaded before an outage does not draw new chats to it until it says so again:
// it may have been started anew. A linked gateway's report is about its hosts, and still counts.
func TestLoadedModels_NotTrustedAfterAnOutage(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		f := newSwapFleet()
		f.report("m", "m", "")
		host := domain.NewAvailability(nil, false, 0)
		f.endpoints[0].Availability = host
		if got := f.pick(t, modelCtx(t, "m")); got != "a" {
			t.Fatal(got)
		}
		time.Sleep(time.Second)
		host.SetOut(true)
		host.SetOut(false)
		if got := f.pick(t, modelCtx(t, "m")); got != "b" {
			t.Errorf("got %s before the host has said what it has", got)
		}
		time.Sleep(time.Second)
		f.report("m", "m", "")
		if got := f.pick(t, modelCtx(t, "m")); got != "a" {
			t.Errorf("got %s after that", got)
		}

		peer := &domain.Endpoint{Name: "p", URLString: "http://peer", Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
		loaded := true
		f.models.SetFleet(peer.URLString, &domain.FleetReport{Free: 3, Models: []domain.FleetModel{{ID: "m", Loaded: &loaded, Slots: domain.FleetSlots{Loaded: 3}}}}, time.Now())
		time.Sleep(time.Second)
		peer.Availability.SetOut(true)
		peer.Availability.SetOut(false)
		f.models.mu.Lock()
		c := f.selector.swapCandidate(modelCtx(t, "m"), f.models, peer, time.Now())
		f.models.mu.Unlock()
		if !c.hot {
			t.Error("the report of a linked gateway is forgotten")
		}
	})
}
