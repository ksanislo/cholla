package balancer

import (
	"context"
	"strings"
	"testing"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// measured tells the selector how soon each host would give the first token, in seconds. A host
// that is not among them has been measured too little to judge.
type measured map[string]float64

func (m measured) FirstToken(_, host string, _, _ int64, _ bool) (float64, int) {
	seconds, ok := m[host]
	if !ok {
		return 0, 0
	}
	return seconds, 10
}

// reading stands in for what stats measures on a host: it reads prompt tokens at speed, waits
// waitS before the first token, and has read cached tokens of the chat already. Only a chat it
// is told is on the host counts as read there, as in stats.
type reading struct {
	speed  map[string]float64
	cached map[string]int64
	asked  map[string]int64 // the prompts each host was asked about
}

func (r *reading) FirstToken(_, host string, prompt, _ int64, held bool) (float64, int) {
	if r.asked == nil {
		r.asked = map[string]int64{}
	}
	r.asked[host] = prompt
	speed := r.speed[host]
	if speed <= 0 {
		return 0, 0
	}
	read := prompt
	if held {
		read = max(0, prompt-r.cached[host])
	}
	return float64(read)/speed + 0.1, 10
}

// soonestGate is a gate whose hosts all hold m, with the selector told how soon they answer.
func soonestGate(t *testing.T, soonest Soonest, limits ...int) *gate {
	t.Helper()
	g := newGate(t, queueConfig(), false, limits...)
	WithSoonest(soonest)(g.selector)
	g.report("m", "m")
	return g
}

// said is what the answer would name, or empty when nothing was named.
func said(ctx context.Context) string {
	if named := constants.GetHostChoice(ctx); named != nil {
		return strings.TrimSpace(named.Host + " " + named.Reason)
	}
	return ""
}

// asks admits a request of rank 9 that names a prompt of so many tokens, and says where it went.
func asks(g *gate, t *testing.T, prompt int64) (string, string) {
	t.Helper()
	ctx := constants.WithHostChoice(claims(modelCtx(t, "m"), 9))
	place, err := g.Admit(ctx, &domain.Ticket{NoWait: true, PromptTokens: prompt}, g.endpoints)
	if err != nil {
		t.Fatalf("no place: %v", err)
	}
	defer place.Release()
	return place.Endpoint.Name, said(ctx)
}

// The free host that reads the prompt soonest takes an urgent request, although another has a
// better priority.
func TestSoonest_TheFreeAndQuickHostWins(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := soonestGate(t, measured{"a": 2, "b": 0.5}, 1, 1)
		got, named := asks(g, t, 1000)
		if got != "b" {
			t.Fatalf("went to %s, want b: it is four times quicker", got)
		}
		if !strings.HasPrefix(named, "b ") || named == "b " {
			t.Errorf("the answer says %q, want b named with a reason", named)
		}
	})
}

// A quick host that its own measurements say is slow to begin does not win.
func TestSoonest_TheQuickAndBusyHostLoses(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := soonestGate(t, measured{"a": 0.5, "b": 3}, 1, 1)
		got, named := asks(g, t, 1000)
		if got != "a" {
			t.Errorf("went to %s, want a: b takes three seconds to begin", got)
		}
		if named != "" {
			t.Errorf("the answer names %q, and the order of the day was kept", named)
		}
	})
}

// Too little measured is no reason to think a host quick.
func TestSoonest_TooLittleMeasured(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		// a has the better priority and nothing measured; b is quick as far as it is known.
		g := soonestGate(t, measured{"b": 0.1}, 1, 1)
		if got, _ := asks(g, t, 1000); got != "a" {
			t.Errorf("went to %s, want a: there is nothing measured of b", got)
		}

		// The other way round, nothing can be said about the gain either.
		g = soonestGate(t, measured{"a": 2}, 1, 1)
		if got, _ := asks(g, t, 1000); got != "a" {
			t.Errorf("went to %s, want a: there is nothing measured of b", got)
		}
	})
}

// The order of the day stays unless the gain is clear: more than 0.3 s and more than 25 %.
func TestSoonest_TheGainMustBeClear(t *testing.T) {
	for _, tt := range []struct {
		name       string
		order, new float64
		want       string
	}{
		{"a little sooner", 2, 1.8, "a"},
		{"a small share", 2, 1.6, "a"},
		{"clear", 2, 0.5, "b"},
		{"clear enough", 0.4, 0.05, "b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := soonestGate(t, measured{"a": tt.order, "b": tt.new}, 1, 1)
				if got, _ := asks(g, t, 1000); got != tt.want {
					t.Errorf("went to %s, want %s", got, tt.want)
				}
			})
		})
	}
}

// A chat that its host has read already costs only the rest, and that decides. A chat that no
// host has read costs the whole prompt everywhere, however much of the prompts of other chats a
// host has read there.
func TestSoonest_CachedChat(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		// a reads four times quicker, but b has read all but 100 tokens of this chat already.
		r := &reading{speed: map[string]float64{"a": 4000, "b": 1000}, cached: map[string]int64{"b": 1900}}
		g := newGate(t, queueConfig(), true, 1, 1)
		WithSoonest(r)(g.selector)
		g.report("m", "m")
		g.keeps("b", domain.ChatOnFile, 1900, "k")

		ask := func(chat string) string {
			ctx := constants.WithHostChoice(claims(modelCtx(t, "m"), 9))
			ctx = constants.WithStickyAffinity(ctx, domain.StickyAffinity{
				Key: chat, Source: "test", Lookup: []string{chat}, Tags: tagsOf(chat),
			})
			place, err := g.Admit(ctx, &domain.Ticket{NoWait: true, PromptTokens: 2000}, g.endpoints)
			if err != nil {
				t.Fatalf("no place: %v", err)
			}
			defer place.Release()
			return place.Endpoint.Name
		}

		if got := ask("k"); got != "b" {
			t.Errorf("went to %s, want b: it has the chat", got)
		}
		if r.asked["a"] != 2000 || r.asked["b"] != 2000 {
			t.Errorf("the hosts were asked about %v, want the whole prompt of each", r.asked)
		}

		// A chat that neither has seen goes to the quicker reader, although b has read most of
		// the prompts of other chats.
		if got := ask("else"); got != "a" {
			t.Errorf("went to %s, want a: neither has read this one", got)
		}
	})
}

// Rank 7 and below go as they did.
func TestSoonest_RankSevenStays(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := soonestGate(t, measured{"a": 2, "b": 0.5}, 1, 1)
		for _, rank := range []int{0, 5, 7} {
			ctx := claims(modelCtx(t, "m"), rank)
			g.take(ctx, "a").Release()
		}
	})
}

// A linked gateway counts with what was measured through it, the way included.
func TestSoonest_LinkedGateway(t *testing.T) {
	for _, tt := range []struct {
		name     string
		measured measured
		want     string
	}{
		{"the quicker one", measured{"a": 3, "b": 0.4}, "b"},
		{"the slower one", measured{"a": 0.4, "b": 3}, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := soonestGate(t, tt.measured, 1, 1)
				peer := g.endpoints[1]
				peer.Peer = true
				g.peerSays(peer, 1, false)
				if got, _ := asks(g, t, 1000); got != tt.want {
					t.Errorf("went to %s, want %s", got, tt.want)
				}
			})
		})
	}
}

// The hosts that a task prefers are still preferred.
func TestSoonest_PrefersStayStronger(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := soonestGate(t, measured{"a": 2, "b": 0.5}, 1, 1)
		ctx := constants.WithHostChoice(voice(t, 9, "a"))
		place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
		if err != nil {
			t.Fatal(err)
		}
		if place.Endpoint.Name != "a" {
			t.Errorf("went to %s, want a: the task prefers it", place.Endpoint.Name)
		}
		if named := said(ctx); named != "" {
			t.Errorf("the answer names %q, and the list decided", named)
		}
	})
}

// An urgent request is not sent to a host that has yet to load the model, however quick its
// measured reading is: a load costs seconds to minutes, and what was measured there may be of
// a model the host does not hold any more.
func TestSoonest_NotYetLoaded(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		// The model is loaded nowhere, and both hosts read at different speeds from before.
		g := soonestGate(t, measured{"a": 3, "b": 0.1}, 1, 1)
		g.report()
		ctx := constants.WithHostChoice(claims(modelCtx(t, "m"), 9))
		place, err := g.Admit(ctx, &domain.Ticket{NoWait: true, PromptTokens: 1000}, g.endpoints)
		if err != nil {
			t.Fatal(err)
		}
		defer place.Release()
		if place.Endpoint.Name != "a" {
			t.Errorf("went to %s, want a: b has yet to load the model", place.Endpoint.Name)
		}
		if named := said(ctx); named != "" {
			t.Errorf("the answer names %q, and the order of the day was kept", named)
		}
	})
}

// Nothing measured at all changes nothing, at any rank.
func TestSoonest_NothingMeasured(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := soonestGate(t, measured{}, 1, 1)
		for _, rank := range []int{7, 8, 9} {
			ctx := constants.WithHostChoice(claims(modelCtx(t, "m"), rank))
			place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
			if err != nil {
				t.Fatal(err)
			}
			if place.Endpoint.Name != "a" {
				t.Errorf("rank %d went to %s, want a", rank, place.Endpoint.Name)
			}
			place.Release()
			if named := said(ctx); named != "" {
				t.Errorf("rank %d names %q", rank, named)
			}
		}
	})
}

// A prompt that nobody counted is no reason to give up: the hosts are told apart by what a
// usual prompt of theirs cost.
func TestSoonest_WithoutACountedPrompt(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		r := &reading{speed: map[string]float64{"a": 4000, "b": 1000}}
		g := soonestGate(t, r, 1, 1)
		if got, _ := asks(g, t, 0); got != "a" {
			t.Errorf("went to %s, want a: nothing says how long the prompt is", got)
		}
	})
}
