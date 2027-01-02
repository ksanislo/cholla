package balancer

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func (g *gate) speeds(name string, read, write float64) {
	i := slices.IndexFunc(g.endpoints, func(e *domain.Endpoint) bool { return e.Name == name })
	g.endpoints[i].Availability = domain.NewAvailability(nil, false, 0)
	g.endpoints[i].Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}, Traits: map[string]domain.ModelTraits{"m": {ReadTPS: read, WriteTPS: write}}})
}

func TestReturnToPriority(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(g *gate)
		want  string
	}{
		{"speeds unknown", func(*gate) {}, "a"},
		{"switched off", func(g *gate) { g.sticky.cfg.ReturnToPriority = false }, "b"},
		{"same priority", func(g *gate) { g.endpoints[0].Priority = g.endpoints[1].Priority }, "b"},
		{"same priority, from a rear-loaded one", func(g *gate) {
			g.endpoints[0].Priority = g.endpoints[1].Priority
			g.endpoints[1].LoadClass = domain.ClassRearLoaded
		}, "a"},
		{"same priority, to a rear-loaded one", func(g *gate) {
			g.endpoints[0].Priority = g.endpoints[1].Priority
			g.endpoints[0].LoadClass = domain.ClassRearLoaded
		}, "b"},
		{"other model loaded", func(g *gate) { g.report("x", "m") }, "b"},
		{"nothing loaded", func(g *gate) { g.report("", "m") }, "b"},
		{"full", func(g *gate) { g.running("a", 2) }, "b"},
		{"down", func(g *gate) { g.set("a", true) }, "b"},
		{"faster", func(g *gate) {
			g.speeds("a", 3000, 60)
			g.speeds("b", 500, 20)
		}, "a"},
		{"slower", func(g *gate) {
			g.speeds("a", 500, 20)
			g.speeds("b", 3000, 60)
		}, "b"},
		{"too little faster", func(g *gate) {
			g.speeds("a", 1000, 21)
			g.speeds("b", 1000, 20)
		}, "b"},
		{"slower, but it has the chat", func(g *gate) {
			g.speeds("a", 500, 20)
			g.speeds("b", 3000, 60)
			g.keeps("a", domain.ChatInRAM, 60_000, "k")
		}, "a"},
		{"slower, and has only a file", func(g *gate) {
			g.speeds("a", 500, 20)
			g.speeds("b", 3000, 60)
			g.keeps("a", domain.ChatOnFile, 60_000, "k")
		}, "b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 2, 2)
				g.sticky.cfg.ReturnToPriority = true
				g.report("", "m")
				ctx := session(modelCtx(t, "m"), "k")
				say := func() string {
					place, err := g.Admit(ctx, &domain.Ticket{NoWait: true, PromptTokens: 100_000}, g.endpoints)
					if err != nil {
						t.Fatal(err)
					}
					place.Release()
					return place.Endpoint.Name
				}
				if got := say(); got != "b" {
					t.Fatalf("began on %s", got)
				}
				g.report("m", "m")
				tt.setup(g)
				if got := say(); got != tt.want {
					t.Errorf("got %s, want %s", got, tt.want)
				}
				if got := outcome(ctx); (got == "repin") != (tt.want == "a") {
					t.Error(got)
				}
			})
		})
	}
}

func TestReturnToPriority_NotTooOften(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 1, 2)
		g.sticky.cfg.ReturnToPriority, g.sticky.cfg.MaxWaitSeconds = true, 1
		g.report("m", "m")
		ctx := session(modelCtx(t, "m"), "k")
		say := func() string {
			place, err := g.admit(ctx)
			if err != nil {
				t.Fatal(err)
			}
			place.Release()
			return place.Endpoint.Name
		}
		if got := say(); got != "a" {
			t.Fatal(got)
		}
		full := g.take(modelCtx(t, "m"), "a")
		if got := say(); got != "b" {
			t.Fatalf("%s: it does not wait long for a full host", got)
		}
		full.Release()
		for range 4 {
			g.report("m", "m")
			if got := say(); got != "b" {
				t.Fatalf("%s: it has only just moved", got)
			}
			time.Sleep(time.Minute)
		}
		time.Sleep(time.Minute)
		g.report("m", "m")
		if got := say(); got != "a" {
			t.Errorf("%s, five minutes later", got)
		}
	})
}

func TestReturnToPriority_NotToAWorseModel(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 2, 2)
		g.sticky.cfg.ReturnToPriority = true
		for _, tt := range []struct{ first, loaded, want string }{{"big", "mid", "b"}, {"mid", "big", "a"}} {
			g.report("", tt.first)
			ctx := session(t.Context(), tt.first)
			ask := func() string {
				asked, _ := g.atLeast(ctx, nil, "mid", "big")
				place, err := g.Admit(asked, &domain.Ticket{NoWait: true}, g.endpoints[:2])
				if err != nil {
					t.Fatal(err)
				}
				place.Release()
				return place.Endpoint.Name
			}
			if constants.GetStickyAffinity(ctx).Key == "" || ask() != "b" {
				t.Fatal("began elsewhere")
			}
			g.report(tt.loaded, tt.first)
			if got := ask(); got != tt.want {
				t.Errorf("%s to %s: %s", tt.first, tt.loaded, got)
			}
		}
	})
}

func TestReturnToPriority_AfterCompaction(t *testing.T) {
	for _, tt := range []struct {
		name   string
		tokens int64
		kept   int64 // on b, 0 for no list
		want   string
	}{
		{"goes on", 110_000, 0, "b"},
		{"a little shorter", 70_000, 0, "b"},
		{"compacted", 30_000, 0, "a"},
		{"its host has most of it", 110_000, 100_000, "b"},
		{"its host has little of it", 110_000, 20_000, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 1, 2)
				g.sticky.cfg.ReturnToPriority, g.sticky.cfg.MaxWaitSeconds = true, 1
				g.report("m", "m")
				ctx := chat(modelCtx(t, "m"), domain.StickyAffinity{Key: "k", Source: StickySourceConversation})
				say := func(tokens int64) string {
					place, err := g.Admit(ctx, &domain.Ticket{PromptTokens: tokens}, g.endpoints)
					if err != nil {
						t.Fatal(err)
					}
					place.Release()
					return place.Endpoint.Name
				}
				// It has only just moved to b, which is also the faster one.
				say(100_000)
				full := g.take(modelCtx(t, "m"), "a")
				if got := say(100_000); got != "b" {
					t.Fatal(got)
				}
				full.Release()
				g.speeds("a", 500, 20)
				g.speeds("b", 3000, 60)
				if tt.kept > 0 {
					g.keeps("b", domain.ChatOnCard, tt.kept, "k")
				}
				g.report("m", "m")
				if got := say(tt.tokens); got != tt.want {
					t.Errorf("got %s, want %s", got, tt.want)
				}
			})
		})
	}
}

func chat(ctx context.Context, affinity domain.StickyAffinity) context.Context {
	affinity.Tags = tagsOf(affinity.Key, affinity.Also)
	return constants.WithStickyOutcome(constants.WithStickyAffinity(ctx, affinity), &domain.StickyOutcome{})
}

// Two requests of different lengths take turns, while the main host is full now and then.
func TestReturnToPriority_ShorterIsNotAlwaysCompacted(t *testing.T) {
	const k, bytes = 1000, bytesPerToken * 1000
	own := func(key string, lookup ...string) domain.StickyAffinity {
		return domain.StickyAffinity{Key: key, Source: StickySourceConversation, Lookup: lookup}
	}
	shared := domain.StickyAffinity{Key: "k", Source: stickySourceSessionHeader}
	sharedFirst := domain.StickyAffinity{Key: "new", Source: StickySourceConversation, Lookup: []string{"id"}, Also: "id", AlsoFirst: true}
	after := domain.StickyAffinity{Key: "main", Source: StickySourceConversation, Lookup: []string{"main", "id"}, Also: "id"}
	title := domain.StickyAffinity{Key: "title", Source: StickySourceConversation, Lookup: []string{"id"}, Also: "id"}
	for _, tt := range []struct {
		name         string
		long, short  domain.StickyAffinity
		first, other domain.Ticket
		wantMoves    int // of the long one
	}{
		{"a shared session ID", shared, shared, domain.Ticket{PromptTokens: 100 * k}, domain.Ticket{PromptTokens: k}, 1},
		{"a session ID that counts first", sharedFirst, sharedFirst, domain.Ticket{PromptTokens: 100 * k}, domain.Ticket{PromptTokens: k}, 1},
		{"a title with the chat's ID", after, title, domain.Ticket{PromptTokens: 100 * k}, domain.Ticket{PromptTokens: k}, 1},
		{"guessed and counted", own("k", "k"), own("k", "k"), domain.Ticket{BodyBytes: 100 * bytes}, domain.Ticket{PromptTokens: 50 * k}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 1, 4)
				g.sticky.cfg.ReturnToPriority, g.sticky.cfg.MaxWaitSeconds = true, 1
				g.report("m", "m")
				say := func(affinity domain.StickyAffinity, ticket domain.Ticket) string {
					place, err := g.Admit(chat(modelCtx(t, "m"), affinity), &ticket, g.endpoints)
					if err != nil {
						t.Fatal(err)
					}
					place.Release()
					return place.Endpoint.Name
				}
				last, moves := say(tt.long, tt.first), 0
				for range 5 {
					g.report("m", "m")
					full := g.take(modelCtx(t, "m"), "a")
					for _, atA := range []bool{true, false} {
						at := say(tt.long, tt.first)
						if at != last {
							moves++
						}
						last = at
						if atA {
							full.Release()
							g.speeds("a", 500, 20)
							g.speeds("b", 3000, 60)
						}
						say(tt.short, tt.other)
					}
				}
				if moves > tt.wantMoves {
					t.Errorf("the long chat moved %d times", moves)
				}
			})
		})
	}
}

func TestReturnToPriority_HomeUntilAccepted(t *testing.T) {
	for _, tt := range []struct {
		name   string
		refuse func(g *gate, ticket *domain.Ticket)
	}{
		{"declined", func(g *gate, ticket *domain.Ticket) {
			ticket.Decline(g.endpoints[0].URLString, time.Now().Add(time.Minute))
		}},
		{"not reached", func(g *gate, _ *domain.Ticket) { g.set("a", true) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 2, 2, 2)
				g.sticky.cfg.ReturnToPriority = true
				g.report("", "", "m")
				first := domain.StickyAffinity{Key: "1", Source: StickySourceConversation, Lookup: []string{"id"}, Also: "id"}
				next := domain.StickyAffinity{Key: "2", Source: StickySourceConversation, Lookup: []string{"1", "id"}, Also: "id"}
				g.take(chat(modelCtx(t, "m"), first), "c").Release()
				g.report("m", "m", "m")

				// A better host is free, but does not take it. Neither does b get it then.
				ctx, ticket := chat(modelCtx(t, "m"), next), &domain.Ticket{NoWait: true}
				place, err := g.Admit(ctx, ticket, g.endpoints)
				if err != nil || place.Endpoint.Name != "a" {
					t.Fatal(place, err)
				}
				tt.refuse(g, ticket)
				place.Refused()
				place.Release()
				if home := g.sticky.pinFor(ctx, g.endpoints); home.url != g.endpoints[2].URLString || !home.moved.IsZero() {
					t.Errorf("pinned to %s", home.url)
				}
				place, err = g.Admit(ctx, ticket, g.endpoints)
				if err != nil || place.Endpoint.Name != "c" || outcome(ctx) != "hit" {
					t.Fatalf("%v %v %s, want its old host", place, err, outcome(ctx))
				}
				place.Release()
			})
		})
	}
}

func TestSettle_UndoOnlyItsOwn(t *testing.T) {
	s := NewStickySessionWrapper(newSwapFleet().selector, defaultStickyConfig())
	affinity := domain.StickyAffinity{Key: "k", Source: StickySourceConversation, Also: "id"}
	ctx, home := chat(t.Context(), affinity), chatHome{url: "old"}
	s.pin(ctx, affinity, pin{url: "old"})
	_, undo := s.settle(ctx, home, &domain.Endpoint{URLString: "new"}, promptLength{})
	_, _ = s.settle(chat(t.Context(), domain.StickyAffinity{Key: "id", Source: "s"}), home, &domain.Endpoint{URLString: "newer"}, promptLength{})
	undo()
	if k, id := s.store.Get("k").Value().url, s.store.Get("id").Value().url; k != "old" || id != "newer" {
		t.Error(k, id)
	}
	if _, undo = s.settle(ctx, chatHome{url: "old"}, &domain.Endpoint{URLString: "old"}, promptLength{}); undo != nil {
		t.Error("it has not moved")
	}
}
