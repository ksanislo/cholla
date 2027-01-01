package balancer

import (
	"context"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// voice is an urgent request of a task that lists hosts to use first.
func voice(t *testing.T, rank int, hosts ...string) context.Context {
	t.Helper()
	return claims(domain.WithRequestTask(modelCtx(t, "m"), &domain.RequestTask{Name: "voice", PreferHosts: hosts}), rank)
}

func TestOvertake_PreferredHost(t *testing.T) {
	// a has two places, both taken by streamed, whole and ours. b and c are free, with one each.
	for _, tt := range []struct {
		name     string
		prefers  []string
		streamed []int
		whole    []int
		rank     int
		want     string // the hosts that requests one after the other get
	}{
		{name: "both make way, then the next on the list", prefers: []string{"A", "c"}, streamed: []int{2, 2}, rank: 9, want: "aacb"},
		{name: "the first of the list is free", prefers: []string{"c", "a"}, streamed: []int{2, 2}, rank: 9, want: "caab"},
		{name: "no list", streamed: []int{2, 2}, rank: 9, want: "bcaa"},
		{name: "not on the list", prefers: []string{"c"}, streamed: []int{2, 2}, rank: 9, want: "cbaa"},
		{name: "a name that is no host", prefers: []string{"x", "a"}, streamed: []int{2, 2}, rank: 8, want: "aabc"},
		{name: "nobody waits for it", prefers: []string{"a"}, streamed: []int{2, 2}, rank: 7, want: "bcaa"},
		{name: "as important", prefers: []string{"a"}, streamed: []int{9, 9}, rank: 9, want: "bc"},
		{name: "one is as important", prefers: []string{"a"}, streamed: []int{2, 9}, rank: 9, want: "abc"},
		{name: "in one piece", prefers: []string{"a"}, whole: []int{2, 2}, rank: 9, want: "bc"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 2, 1, 1)
				g.report("m", "m", "m")
				g.elsewhere(0, 2, tt.streamed, tt.whole)
				got := ""
				for range 5 {
					place, err := g.Admit(voice(t, tt.rank, tt.prefers...), &domain.Ticket{NoWait: true}, g.endpoints)
					if err != nil {
						break
					}
					got += place.Endpoint.Name
				}
				if got != tt.want {
					t.Errorf("went to %s, want %s", got, tt.want)
				}
			})
		})
	}
}

// A full host that only waits for its model to be loaded would answer much later.
func TestOvertake_PreferredHostStillLoads(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 1)
		g.report("", "m")
		g.elsewhere(0, 1, []int{2}, nil)
		g.models.mu.Lock()
		g.models.host(g.endpoints[0].URLString).pending["m"] = &pendingLoad{since: time.Now()}
		g.models.mu.Unlock()
		g.take(voice(t, 9, "a"), "b")
	})
}

// A linked gateway can be the preferred host as well.
func TestOvertake_PreferredPeer(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 9)
		g.report("m")
		peer := g.endpoints[1]
		peer.Peer = true
		loaded := true
		g.models.SetFleet(peer.URLString, &domain.FleetReport{Waits: true, Recalls: true, Revision: "r", Models: []domain.FleetModel{
			{ID: "m", Loaded: &loaded, Places: 1, Overtake: []int{0, 0, 0, 1, 1, 1, 1, 1, 1, 1}},
		}}, time.Now())
		g.take(voice(t, 9, "b"), "b")
		g.take(voice(t, 9, "b"), "a")
	})
}

// The list only decides among hosts whose models suit as well.
func TestOvertake_PreferredHostWithWorseModel(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 1)
		g.report("far", "near")
		g.endpoints[0].Availability = domain.NewAvailability(nil, false, 0)
		g.elsewhere(0, 1, []int{2}, nil)
		levels := domain.NewModelChoice(map[string][]string{
			g.endpoints[0].URLString: {"near", "far"}, g.endpoints[1].URLString: {"near", "far"},
		}, nil).WithLevels(&domain.ModelLevels{Level: map[string]int{"near": 0, "far": 3}})
		ctx := constants.WithModelChoice(voice(t, 9, "a"), levels)
		g.take(ctx, "b")
	})
}

// One whose turn is first at the preferred host, because it has waited for long, is not passed
// there, except by the highest rank.
func TestOvertake_PreferredHostWaitedFor(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1, 1)
		says := func() {
			g.report("m", "m")
			g.elsewhere(0, 1, []int{5}, nil)
		}
		says()
		ctx, cancel := context.WithCancel(claims(modelCtx(t, "m"), 5))
		defer cancel()
		go func() { _, _ = g.Admit(ctx, &domain.Ticket{}, g.endpoints[:1]) }()
		for range 250 { // each minute raises it by a rank
			time.Sleep(time.Second)
			says()
		}
		g.take(voice(t, 8, "a"), "b")
		g.take(voice(t, 9, "a"), "a")
	})
}

// What the host makes of the rank counts, not what the request asks for.
func TestOvertake_RankThere(t *testing.T) {
	limited := func(e *domain.Endpoint) {
		domain.NewSentRank(e, nil, 9).Note(domain.Known[int64](5))
	}
	for name, tt := range map[string]struct {
		change  func(e *domain.Endpoint)
		running int
		want    string
	}{
		"full rank":                    {change: func(*domain.Endpoint) {}, running: 5, want: "a"},
		"the key is limited":           {change: limited, running: 5, want: "b"},
		"which is enough here":         {change: limited, running: 4, want: "a"},
		"fixed in the config":          {change: func(e *domain.Endpoint) { e.Headers = map[string]string{"X-Saguaro-Rank": "5"} }, running: 5, want: "b"},
		"fixed, and enough":            {change: func(e *domain.Endpoint) { e.Headers = map[string]string{"X-Saguaro-Rank": "5"} }, running: 4, want: "a"},
		"fixed, and limited even more": {change: func(e *domain.Endpoint) { limited(e); e.Headers = map[string]string{"X-Saguaro-Rank": "high"} }, running: 5, want: "b"},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 1, 1)
				g.report("m", "m")
				g.elsewhere(0, 1, []int{tt.running}, nil)
				tt.change(g.endpoints[0])
				offers := []FleetOffer{{ID: "m", Candidates: map[string][]string{g.endpoints[0].URLString: {"m"}}}}
				byRank := g.selector.Fleet(t.Context(), g.endpoints[:1], offers).Models[0].Overtake
				if told := byRank != nil && byRank[9] > 0; told != (tt.want == "a") {
					t.Errorf("another Olla is told %v", byRank)
				}
				g.take(voice(t, 9, "a"), tt.want)
			})
		})
	}
}

// One that runs with less than it asked for makes way like others of that rank.
func TestOvertake_LimitedOnesMakeWay(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		g.report("m")
		g.elsewhere(0, 1, nil, nil)
		domain.NewSentRank(g.endpoints[0], nil, 9).Note(domain.Known[int64](5))
		g.take(claims(modelCtx(t, "m"), 9), "a")
		if _, err := g.Admit(claims(modelCtx(t, "m"), 5), &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
			t.Error("both have rank 5 there")
		}
		g.endpoints[0].Availability.ForgetRankLimits()
		g.take(claims(modelCtx(t, "m"), 9), "a")
	})
}
