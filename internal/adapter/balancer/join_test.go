package balancer

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// joinGate has m loaded everywhere; percent is each endpoint's join_at_percent.
func joinGate(t *testing.T, limits, percent []int) *gate {
	t.Helper()
	g := newGate(t, queueConfig(), true, limits...)
	for i, at := range percent {
		g.endpoints[i].JoinAtPercent = at
	}
	g.sticky.cfg.ReturnToPriority = true
	g.report("m", "m", "m")
	return g
}

// next is where a new conversation would go.
func (g *gate) next(ctx context.Context) string {
	g.t.Helper()
	place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
	if err != nil {
		return "none"
	}
	place.Release()
	return place.Endpoint.Name
}

func TestJoin_AtTheMark(t *testing.T) {
	for _, tt := range []struct {
		name    string
		limits  []int
		percent []int
		running []int
		want    string
	}{
		{"below the mark", []int{16, 2}, []int{0, 50}, []int{7, 0}, "a"},
		{"at the mark", []int{16, 2}, []int{0, 50}, []int{8, 0}, "b"},
		{"it is the fuller one then", []int{16, 2}, []int{0, 50}, []int{9, 2}, "a"},
		// Its second place waits for all of a, although b is the emptier by share.
		{"and the emptier one, but not its second place", []int{16, 2}, []int{0, 50}, []int{12, 1}, "a"},
		{"equal shares", []int{16, 2}, []int{0, 50}, []int{8, 1}, "a"},
		// With 7 of 16 running, its next is the eighth place, which opens at 73 % of a.
		{"a small host with a big one behind it", []int{2, 16}, []int{0, 50}, []int{1, 7}, "a"},
		{"all places of the others count", []int{16, 2, 4}, []int{0, 0, 50}, []int{8, 0, 0}, "a"},
		{"of two hosts", []int{16, 2, 4}, []int{0, 0, 50}, []int{9, 0, 0}, "c"},
		{"without the setting", []int{16, 2}, nil, []int{15, 0}, "a"},
		{"without the setting, full", []int{16, 2}, nil, []int{16, 0}, "b"},
		{"100 waits until they are full", []int{4, 2}, []int{0, 100}, []int{3, 0}, "a"},
		{"nobody has a higher priority", []int{4, 2}, []int{50, 0}, []int{0, 0}, "a"},
		{"two join, the higher one first", []int{4, 2, 2}, []int{0, 50, 50}, []int{2, 0, 0}, "b"},
		{"the first one counts for the second", []int{4, 4, 2}, []int{0, 50, 50}, []int{3, 0, 0}, "b"},
		{"the first is fuller than the main one", []int{4, 2, 2}, []int{0, 50, 50}, []int{2, 2, 0}, "c"},
		{"all full", []int{2, 2, 2}, []int{0, 50, 50}, []int{2, 2, 2}, "none"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := joinGate(t, tt.limits, tt.percent)
				for i, n := range tt.running {
					g.running(g.endpoints[i].Name, n)
				}
				if got := g.next(modelCtx(t, "m")); got != tt.want {
					t.Errorf("with the queue: %s, want %s", got, tt.want)
				}
				if tt.want == "none" {
					return
				}
				live := g.live()
				if got, err := g.selector.Select(modelCtx(t, "m"), live); err != nil || got.Name != tt.want {
					t.Errorf("without it: %v, %v, want %s", got, err, tt.want)
				}
				// The same when nobody says what is loaded.
				g.selector.loadedModels = nil
				if got, err := g.selector.Select(modelCtx(t, "m"), live); err != nil || got.Name != tt.want {
					t.Errorf("without reports: %v, %v, want %s", got, err, tt.want)
				}
			})
		})
	}
}

func TestJoin_WhichHostsCount(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint)
		want  string
	}{
		{"both, one is empty", func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint) { return ctx, g.endpoints }, "a"},
		{"offline", func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint) {
			g.set("a", true)
			return ctx, g.endpoints
		}, "c"},
		{"not for this key", func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint) {
			return ctx, g.endpoints[1:]
		}, "c"},
		{"the key has no place left there", func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint) {
			client := &domain.Client{Name: "u", Keychain: map[string]domain.ClientCredential{"a": {MaxConcurrent: 1}, "b": {}, "c": {}}}
			ctx = as(ctx, client)
			g.take(ctx, "a")
			return ctx, g.endpoints
		}, "c"},
		{"other model loaded", func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint) {
			g.report("x", "m", "m")
			return ctx, g.endpoints
		}, "c"},
		{"none left", func(g *gate, ctx context.Context) (context.Context, []*domain.Endpoint) {
			g.set("a", true)
			g.set("b", true)
			return ctx, g.endpoints
		}, "c"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				// b is at the mark, and a would bring the two far below it.
				g := joinGate(t, []int{16, 2, 2}, []int{0, 0, 50})
				g.running("b", 1)
				ctx, endpoints := tt.setup(g, modelCtx(t, "m"))
				place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, endpoints)
				if err != nil || place.Endpoint.Name != tt.want {
					t.Errorf("%v, %v, want %s", place, err, tt.want)
				}
			})
		})
	}
}

func TestJoin_ContextThatDoesNotFit(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinGate(t, []int{16, 2}, []int{0, 50})
		g.endpoints[0].Availability = domain.NewAvailability(nil, false, 0)
		g.endpoints[0].Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}, ContextUse: &domain.ContextUse{AsOf: time.Now(), Total: 1000, Active: 900}})
		for tokens, want := range map[int64]string{50: "a", 500: "b"} {
			place, err := g.Admit(modelCtx(t, "m"), &domain.Ticket{NoWait: true, Tokens: tokens}, g.endpoints)
			if err != nil || place.Endpoint.Name != want {
				t.Errorf("%d tokens: %v, %v, want %s", tokens, place, err, want)
				continue
			}
			place.Release()
		}
	})
}

func TestJoin_Peer(t *testing.T) {
	loaded := true
	for _, tt := range []struct {
		name string
		mine int // running there for us
		free int
		main int
		want string
	}{
		{"below the mark", 0, 2, 3, "a"},
		{"at the mark", 0, 2, 4, "b"},
		{"half of what it has for us is in use", 1, 1, 4, "a"},
		// What it has left is its second place, which waits for all of a.
		{"and the main host is fuller", 1, 1, 5, "a"},
		{"nothing left there", 0, 0, 7, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := joinGate(t, []int{8, 9}, []int{0, 50})
				peer := g.endpoints[1]
				peer.Peer, peer.MaxActive = true, 0
				g.running("a", tt.main)
				g.running("b", tt.mine)
				report := domain.FleetReport{Free: tt.free, Models: []domain.FleetModel{{ID: "m", Loaded: &loaded, Slots: domain.FleetSlots{Loaded: tt.free}}}}
				g.models.SetFleet(peer.URLString, &report, time.Now())
				if got := g.next(modelCtx(t, "m")); got != tt.want {
					t.Errorf("got %s, want %s", got, tt.want)
				}
			})
		})
	}
}

func TestJoin_FullPeerCounts(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		loaded := true
		g := joinGate(t, []int{4, 9, 2}, []int{0, 0, 50})
		peer := g.endpoints[1]
		peer.Peer, peer.MaxActive = true, 0
		g.running("a", 1)
		g.running("b", 4)
		g.models.SetFleet(peer.URLString, &domain.FleetReport{Models: []domain.FleetModel{{ID: "m", Loaded: &loaded}}}, time.Now())
		if got := g.next(modelCtx(t, "m")); got != "c" {
			t.Errorf("%s: 5 of 8 places are in use", got)
		}
	})
}

func TestJoin_GoingBack(t *testing.T) {
	yes, no := true, false
	for _, tt := range []struct {
		name    string
		running int // of 10 on a
		own     *bool
		off     bool // sticky_sessions.return_to_priority
		want    string
	}{
		{"at the mark", 5, nil, false, "b"},
		{"a little below", 4, nil, false, "b"},
		{"clearly below", 3, nil, false, "a"},
		{"never from this one", 0, &no, false, "b"},
		{"only from this one", 0, &yes, true, "a"},
		{"switched off", 0, nil, true, "b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := joinGate(t, []int{10, 4, 4}, []int{0, 50, 0})
				g.sticky.cfg.ReturnToPriority = !tt.off
				g.endpoints[1].ReturnToPriority = tt.own
				g.running("a", 5)
				ctx := session(modelCtx(t, "m"), "k")
				g.take(ctx, "b").Release()
				for range 5 - tt.running {
					g.selector.DecrementConnections(g.endpoints[0])
				}
				if got := g.next(ctx); got != tt.want {
					t.Errorf("got %s, want %s", got, tt.want)
				}
				// A chat on a host without the setting goes back as ever.
				if tt.own == &no {
					g.running("a", 10)
					g.running("b", 4)
					other := session(modelCtx(t, "m"), "other")
					g.take(other, "c").Release()
					for range 10 {
						g.selector.DecrementConnections(g.endpoints[0])
					}
					if got := g.next(other); got != "a" {
						t.Errorf("the other chat is on %s", got)
					}
				}
			})
		})
	}
}

// A conversation must not get to a host below its mark on the way back from another one.
func TestJoin_NotAsAWayBack(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinGate(t, []int{4, 4, 4}, []int{0, 50, 0})
		g.report("", "", "m")
		ctx := session(modelCtx(t, "m"), "k")
		g.take(ctx, "c").Release()
		g.speeds("a", 500, 20) // not worth reading it again
		g.speeds("b", 9000, 90)
		g.speeds("c", 3000, 60)
		g.report("m", "m", "m")
		ask := func() string {
			place, err := g.Admit(ctx, &domain.Ticket{NoWait: true, PromptTokens: 10_000}, g.endpoints)
			if err != nil {
				t.Fatal(err)
			}
			place.Release()
			return place.Endpoint.Name
		}
		if got := ask(); got != "c" {
			t.Errorf("%s, but a is empty", got)
		}
		g.running("a", 2)
		if got := ask(); got != "b" {
			t.Errorf("%s, now that b may take it", got)
		}
	})
}

func TestJoin_NeverBelowTheMark(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinGate(t, []int{16, 2, 4}, []int{0, 0, 50})
		random := rand.New(rand.NewPCG(1, 2))
		used := func() int64 {
			return g.selector.activeRequests(g.endpoints[0]) + g.selector.activeRequests(g.endpoints[1])
		}
		var places []*domain.Place
		joined := 0
		for range 5000 {
			if len(places) > 0 && random.IntN(30) < len(places) {
				i := random.IntN(len(places))
				places[i].Release()
				places = append(places[:i], places[i+1:]...)
				continue
			}
			before := used()
			g.report("m", "m", "m")
			place, err := g.Admit(modelCtx(t, "m"), &domain.Ticket{NoWait: true}, g.endpoints)
			if err != nil {
				continue
			}
			places = append(places, place)
			if place.Endpoint.Name == "c" {
				joined++
				if before*2 < 18 {
					t.Fatalf("joined with %d of 18 places in use", before)
				}
			}
		}
		if joined == 0 {
			t.Error("it never joined")
		}
		for _, place := range places {
			place.Release()
		}
		g.assertIdle()
	})
}

// a holds the 18 places of the others in these tests, and b joins at 50, so b opens its
// places at 50, 67, 83 and 100 % of a, one after the other.
func joinStep(t *testing.T, places int) *gate {
	t.Helper()
	g := joinGate(t, []int{18, places, 0}, []int{0, 50, 0})
	return g
}

// An endpoint fills up one place at a time, so that two chats at once do not make a slow
// host slow for both.
func TestJoin_OnePlaceAtATime(t *testing.T) {
	for _, tt := range []struct {
		name    string
		places  int
		running [2]int // on a and on b
		want    string
	}{
		{"one place, an empty a", 1, [2]int{0, 0}, "a"},
		{"one place, below the mark", 1, [2]int{8, 0}, "a"},
		{"one place, at the mark", 1, [2]int{9, 0}, "b"},
		{"one place, the others nearly full", 1, [2]int{17, 0}, "b"},
		{"one place, the others full", 1, [2]int{18, 0}, "b"},
		{"two places, the first", 2, [2]int{9, 0}, "b"},
		{"two places, the second waits for all of them", 2, [2]int{9, 1}, "a"},
		{"two places, still waiting", 2, [2]int{17, 1}, "a"},
		{"two places, the second at last", 2, [2]int{18, 1}, "b"},
		{"three places, short of the second", 3, [2]int{13, 1}, "a"},
		{"three places, the second at 75 %", 3, [2]int{14, 1}, "b"},
		{"three places, the third waits", 3, [2]int{17, 2}, "a"},
		{"three places, the third at last", 3, [2]int{18, 2}, "b"},
		{"four places, short of the second", 4, [2]int{13, 1}, "a"},
		{"four places, the second at 75 %", 4, [2]int{14, 1}, "b"},
		{"four places, short of the third", 4, [2]int{15, 2}, "a"},
		{"four places, the third at 87.5 %", 4, [2]int{16, 2}, "b"},
		{"four places, the fourth waits", 4, [2]int{17, 3}, "a"},
		{"four places, the fourth at last", 4, [2]int{18, 3}, "b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := joinStep(t, tt.places)
				g.running(g.endpoints[0].Name, tt.running[0])
				g.running(g.endpoints[1].Name, tt.running[1])
				if got := g.next(modelCtx(t, "m")); got != tt.want {
					t.Errorf("with the queue: %s, want %s", got, tt.want)
				}
				// The same when nobody says what is loaded.
				g.selector.loadedModels = nil
				live := g.live()
				if got, err := g.selector.Select(modelCtx(t, "m"), live); err != nil || got.Name != tt.want {
					t.Errorf("without reports: %v, %v, want %s", got, err, tt.want)
				}
			})
		})
	}
}

// A chat that is at home keeps going there for its second turn as well; the marks of the
// higher places are for coming in, not for keeping a chat from where it is.
func TestJoin_AChatAtHomeKeepsGoing(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinStep(t, 2)
		g.running("a", 9) // at the mark, so that the chat may go to b
		ctx := session(modelCtx(t, "m"), "k")
		g.take(ctx, "b").Release()
		g.running("b", 1)
		if got := g.next(ctx); got != "b" {
			t.Errorf("the chat is on %s, want b although its second place is not open", got)
		}
		if got := g.next(session(modelCtx(t, "m"), "other")); got != "a" {
			t.Errorf("a new chat is on %s, want the emptier a", got)
		}
	})
}

// A request that only one endpoint can answer is never held back, whatever the others are
// at: the place is open.
func TestJoin_WhenTheOthersCannotAnswer(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinStep(t, 2)
		g.endpoints[0].Availability = domain.NewAvailability(nil, false, 0)
		g.endpoints[0].Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}, ContextUse: &domain.ContextUse{AsOf: time.Now(), Total: 1000, Active: 900}})
		place, err := g.Admit(modelCtx(t, "m"), &domain.Ticket{NoWait: true, Tokens: 500}, g.endpoints)
		if err != nil || place.Endpoint.Name != "b" {
			t.Errorf("%v, %v, want b although a is empty", place, err)
			return
		}
		place.Release()
	})
}

// One that is held back waits for its turn, and so does the one behind it; neither makes a
// request wait or fail.
func TestJoin_OneAfterAnother(t *testing.T) {
	for _, tt := range []struct {
		name    string
		running [2]int // on a and on b
		want    string
	}{
		{"neither has joined", [2]int{8, 0}, "a"},
		{"the first one", [2]int{9, 0}, "b"},
		{"then the second, once the two together are half full", [2]int{9, 1}, "c"},
		{"and the first again", [2]int{18, 0}, "b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := joinGate(t, []int{18, 2, 2}, []int{0, 50, 50})
				g.running("a", tt.running[0])
				g.running("b", tt.running[1])
				if got := g.next(modelCtx(t, "m")); got != tt.want {
					t.Errorf("got %s, want %s", got, tt.want)
				}
			})
		})
	}
}

// The whole row from an empty fleet to a full one: a slow host with 16 places, a fast one
// with 2 at the same priority beside it, and a third with 2 that joins at 50.
func TestJoin_ARowOfChats(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinGate(t, []int{16, 2, 2}, []int{0, 0, 50})
		g.endpoints[1].Priority = g.endpoints[0].Priority // the fast one is as good as the slow
		var row []string
		for range 20 {
			place, err := g.Admit(modelCtx(t, "m"), &domain.Ticket{NoWait: true}, g.endpoints)
			if err != nil {
				t.Fatalf("only %d of 20 places went: %v", len(row), err)
			}
			row = append(row, place.Endpoint.Name)
		}
		t.Logf("the row: %v", row)
		chats := map[string][]int{}
		for i, name := range row {
			chats[name] = append(chats[name], i)
		}
		// what was running on the slow and the fast one before chat number i
		before := func(i int) (slow, fast int) {
			for _, name := range row[:i] {
				switch name {
				case "a":
					slow++
				case "b":
					fast++
				}
			}
			return slow, fast
		}
		if len(chats["b"]) < 2 || chats["b"][0] > 1 {
			t.Errorf("the fast one took %d chats early, want its first at once: %v", len(chats["b"]), chats["b"])
		}
		if slow, _ := before(chats["b"][1]); slow != 8 {
			t.Errorf("the fast one took its second chat with %d of 16 on the slow one", slow)
		}
		if slow, fast := before(chats["c"][0]); slow+fast != 9 {
			t.Errorf("the joiner took its first chat with %d of 18 on the others", slow+fast)
		}
		if slow, fast := before(chats["c"][1]); slow+fast != 18 {
			t.Errorf("the joiner took its second chat with %d of 18 on the others", slow+fast)
		}
	})
}

func TestJoin_ALoadGoesByPriority(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinGate(t, []int{16, 2}, []int{0, 50})
		g.report("", "", "")
		g.running("a", 1) // something that is not in its list
		if got := g.next(modelCtx(t, "m")); got != "a" {
			t.Errorf("%s loads the model, want a", got)
		}
	})
}

// Without a limit there are no places to fill one by one, and with a single one there is only the first.
func TestJoin_WithoutPlacesToCount(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := joinGate(t, []int{18, 9, 0}, []int{0, 50, 0})
		b := g.endpoints[1]
		b.MaxActive, b.ReservedSlots = 0, 0
		g.running("a", 9)
		g.running("b", 1)
		if got := g.next(modelCtx(t, "m")); got != "b" {
			t.Errorf("without a limit, one chat running there: %s, want b", got)
		}
	})
}

// However many places a slow host has, its last one is only for when the others are full, and no
// place opens before the one below it.
func TestJoin_TheLastPlaceIsForFullOthers(t *testing.T) {
	others := func(used int64) joinView {
		return joinView{endpoint: &domain.Endpoint{Priority: 100}, fill: newFill(used, 1000, 0), usable: true}
	}
	for _, percent := range []int{1, 20, 50, 90, 100} {
		for _, places := range []int64{2, 3, 4, 8, 16, 64, 500} {
			mark := int64(0)
			for taken := range places {
				self := joinView{endpoint: &domain.Endpoint{Priority: 50, JoinAtPercent: percent}, fill: newFill(taken, places, 0), usable: true}
				opens := int64(0)
				for opens < 1000 && !mayJoin(self, []joinView{others(opens), self}) {
					opens++
				}
				if taken == 0 && opens != int64(percent)*10 || opens < mark || !mayJoin(self, []joinView{others(1000), self}) {
					t.Fatalf("%d %%, %d places, %d taken: opens at %d of 1000, the one before at %d", percent, places, taken, opens, mark)
				}
				mark = opens
			}
			if mark != 1000 {
				t.Errorf("%d %%: the last of %d places opens at %d of 1000", percent, places, mark)
			}
		}
	}
}
