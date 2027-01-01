package balancer

import (
	"slices"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// keeps makes an endpoint report chats of model m, by key.
func (g *gate) keeps(name, where string, tokens int64, keys ...string) {
	g.t.Helper()
	i := slices.IndexFunc(g.endpoints, func(e *domain.Endpoint) bool { return e.Name == name })
	endpoint := g.endpoints[i]
	if endpoint.Availability == nil {
		endpoint.Availability = domain.NewAvailability(nil, false, 0)
	}
	chats := make([]domain.KeptChat, 0, len(keys))
	for _, key := range keys {
		chats = append(chats, domain.KeptChat{Tag: domain.ChatTag(key), Model: "m", Where: where, Tokens: tokens, LastUsed: time.Now()})
	}
	endpoint.Availability.SetChats(domain.NewChatList(chats, true, time.Now()))
}

func TestKeptChats_DecideWithoutAPin(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(g *gate)
		want  string
		sees  string
	}{
		{"nobody says", func(*gate) {}, "a", "miss"},
		{"memory beats priority", func(g *gate) { g.keeps("c", domain.ChatInRAM, 5, "k") }, "c", "hit"},
		{"the most of it", func(g *gate) {
			g.keeps("b", domain.ChatOnCard, 5, "k")
			g.keeps("c", domain.ChatInRAM, 9, "k")
		}, "c", "hit"},
		{"a chat that went another way", func(g *gate) {
			g.keeps("b", domain.ChatOnCard, 9, "k")
			g.keeps("c", domain.ChatOnCard, 90, "k")
			g.endpoints[2].Availability.SetChats(domain.NewChatList([]domain.KeptChat{
				{Tag: domain.ChatTag("k"), Model: "m", Where: domain.ChatOnCard, Tokens: 90, Position: 5},
			}, true, time.Now()))
		}, "b", "hit"},
		{"the latest turn first", func(g *gate) {
			g.keeps("b", domain.ChatOnCard, 5, "k")
			g.keeps("c", domain.ChatOnCard, 9, "older")
		}, "b", "hit"},
		{"a file does not beat priority", func(g *gate) { g.keeps("c", domain.ChatOnFile, 5, "k") }, "a", "miss"},
		{"a file between equals", func(g *gate) {
			g.keeps("c", domain.ChatOnFile, 5, "k")
			for _, e := range g.endpoints {
				e.Priority = 1
			}
		}, "c", "miss"},
		{"another chat", func(g *gate) { g.keeps("c", domain.ChatOnCard, 5, "else") }, "a", "miss"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 2, 2, 2)
				g.report("m", "m", "m")
				tt.setup(g)
				ctx := constants.WithStickyOutcome(constants.WithStickyAffinity(modelCtx(t, "m"), domain.StickyAffinity{
					Key: "next", Source: "test", Lookup: []string{"k", "older"}, Tags: tagsOf("next"),
				}), &domain.StickyOutcome{})
				place := g.take(ctx, tt.want)
				place.Release()
				if got := outcome(ctx); got != tt.sees {
					t.Errorf("%s, want %s", got, tt.sees)
				}
			})
		})
	}
}

func TestKeptChats_DroppedPin(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 1, 2)
		g.report("m", "m", "m")
		chat := func() *domain.Place {
			affinity := domain.StickyAffinity{Key: "k", Source: "test", Tags: tagsOf("k")}
			place, err := g.admit(constants.WithStickyAffinity(modelCtx(t, "m"), affinity))
			if err != nil {
				t.Fatal(err)
			}
			return place
		}
		full := g.take(modelCtx(t, "m"), "a")
		first := chat()
		full.Release()
		time.Sleep(time.Minute)
		g.keeps("b", domain.ChatOnCard, 1)
		second := chat()
		if first.Endpoint.Name != "b" || second.Endpoint.Name != "b" {
			t.Fatalf("%s then %s: a turn that still runs has not been dropped", first.Endpoint.Name, second.Endpoint.Name)
		}
		first.Release()
		second.Release()
		time.Sleep(5 * time.Second)
		g.keeps("b", domain.ChatOnCard, 1, "k")
		third := chat()
		third.Release()
		time.Sleep(5 * time.Second)
		g.keeps("b", domain.ChatOnCard, 1, "else")
		last := chat()
		last.Release()
		if third.Endpoint.Name != "b" || last.Endpoint.Name != "a" {
			t.Errorf("kept: %s, dropped: %s", third.Endpoint.Name, last.Endpoint.Name)
		}
	})
}

func TestFewestLost(t *testing.T) {
	g := &gate{swapFleet: newSwapFleet(), t: t}
	if got := fewestLost(g.endpoints); len(got) != 3 {
		t.Error("nothing is known")
	}
	g.keeps("a", domain.ChatOnCard, 9, "k")
	g.keeps("b", domain.ChatOnCard, 5, "k")
	if got := fewestLost(g.endpoints); len(got) != 3 {
		t.Error("one does not say")
	}
	g.keeps("c", domain.ChatOnFile, 99, "k")
	if got := fewestLost(g.endpoints); len(got) != 1 || got[0].Name != "c" {
		t.Errorf("%v", got)
	}
}

// Only a chat with earlier turns that nobody has listed or pinned has a reason to wait for
// another list after a restart.
func TestSeeksChat(t *testing.T) {
	for _, tt := range []struct {
		name     string
		affinity domain.StickyAffinity
		setup    func(g *gate)
		want     bool
	}{
		{"an unknown one", domain.StickyAffinity{Lookup: []string{"k", "older"}}, nil, true},
		{"a new chat", domain.StickyAffinity{Lookup: []string{}}, nil, false},
		{"one without a history", domain.StickyAffinity{}, nil, false},
		{"a listed one", domain.StickyAffinity{Lookup: []string{"k", "older"}}, func(g *gate) { g.keeps("b", domain.ChatOnCard, 5, "older") }, false},
		{"only its beginning is listed", domain.StickyAffinity{Lookup: []string{"k", "older", "first"}}, func(g *gate) { g.keeps("b", domain.ChatOnCard, 5, "first") }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 2, 2, 2)
				if tt.setup != nil {
					tt.setup(g)
				}
				tt.affinity.Key, tt.affinity.Source, tt.affinity.Tags = "next", "test", tagsOf("next")
				if got := g.sticky.SeeksChat(constants.WithStickyAffinity(modelCtx(t, "m"), tt.affinity), g.endpoints); got != tt.want {
					t.Errorf("%v, want %v", got, tt.want)
				}
			})
		})
	}
}
