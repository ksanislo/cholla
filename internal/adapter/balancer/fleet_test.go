package balancer

import (
	"slices"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func slotReport(id string, loaded bool, slots domain.FleetSlots) domain.FleetModel {
	return domain.FleetModel{ID: id, Loaded: &loaded, Slots: slots}
}

func TestWalkFleet(t *testing.T) {
	const none = domain.FleetNoLimit
	tests := []struct {
		name      string
		model     domain.FleetModel
		taken     int
		low       bool
		wantStep  string
		wantSlots int
	}{
		{"free and loaded", slotReport("m", true, domain.FleetSlots{Loaded: 2, Overflow: 2}), 0, false, "loaded", 2},
		{"some taken since", slotReport("m", true, domain.FleetSlots{Loaded: 2, Overflow: 2}), 1, false, "loaded", 1},
		{"taken into the next step", slotReport("m", true, domain.FleetSlots{Loaded: 2, Empty: 3}), 3, false, "empty", 2},
		{"overflow", slotReport("m", true, domain.FleetSlots{Overflow: 2}), 1, false, "overflow", 1},
		{"low rank skips overflow", slotReport("m", true, domain.FleetSlots{Overflow: 2, IdleSwap: 1}), 0, true, "idle_swap", 1},
		{"shared before a busy swap", slotReport("m", true, domain.FleetSlots{BusySwap: 4}), 0, false, "shared", 0},
		{"busy swap when loaded nowhere", slotReport("m", false, domain.FleetSlots{BusySwap: 4}), 0, false, "busy_swap", 4},
		{"full", slotReport("m", false, domain.FleetSlots{}), 0, false, "full", 0},
		{"no limit is never used up", slotReport("m", true, domain.FleetSlots{Loaded: none}), 500, false, "loaded", noLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			step, slots := walkFleet(&tt.model, tt.taken, tt.low)
			if step != tt.wantStep || slots != tt.wantSlots {
				t.Errorf("got %s %d, want %s %d", step, slots, tt.wantStep, tt.wantSlots)
			}
		})
	}
}

func TestPrioritySelector_Fleet(t *testing.T) {
	f := newSwapFleet() // a, b and c, two slots each
	f.report("m", "x", "")
	for range 3 {
		f.selector.IncrementConnections(f.endpoints[0])
	}
	f.selector.IncrementConnections(f.endpoints[1])

	on := func(models []string, hosts ...int) map[string][]string {
		candidates := map[string][]string{}
		for _, i := range hosts {
			candidates[f.endpoints[i].URLString] = models
		}
		return candidates
	}
	report := f.selector.Fleet(t.Context(), f.endpoints, []FleetOffer{
		{ID: "m", Candidates: on([]string{"m"}, 0, 1, 2)},
		{ID: "only-b", Candidates: on([]string{"y"}, 1)},
		{ID: "either", Candidates: on([]string{"y", "x"}, 1)},
		{ID: "nowhere"},
	})
	if !report.Available || report.Version != 1 || report.Free != 3 {
		t.Errorf("available %t, version %d, free %d", report.Available, report.Version, report.Free)
	}
	got := map[string]domain.FleetModel{}
	for _, m := range report.Models {
		got[m.ID] = m
	}
	if len(got) != 3 {
		t.Fatalf("got %d models, want 3", len(got))
	}
	if m := got["m"]; !*m.Loaded || m.Step != "empty" || m.Free != 2 || m.Slots != (domain.FleetSlots{Empty: 2, Overflow: 1, BusySwap: 1}) {
		t.Errorf("m: %+v", m)
	}
	if m := got["only-b"]; *m.Loaded || m.Step != "busy_swap" || m.Free != 1 {
		t.Errorf("only-b: %+v", m)
	}
	if m := got["either"]; !*m.Loaded || m.Step != "loaded" || m.Free != 1 {
		t.Errorf("either: %+v", m)
	}

	if empty := f.selector.Fleet(t.Context(), nil, nil); empty.Available || empty.Models == nil {
		t.Errorf("no hosts: %+v, want unavailable with an empty list", empty)
	}

	plain := NewPrioritySelector(NewTestStatsCollector())
	f.endpoints[0].MaxActive = 0
	m := plain.Fleet(t.Context(), f.endpoints[:1], []FleetOffer{{ID: "m", Candidates: on([]string{"m"}, 0)}}).Models[0]
	if m.Loaded != nil || m.Step != "empty" || m.Free != domain.FleetNoLimit {
		t.Errorf("host that reports nothing: %+v", m)
	}
}

func TestPrioritySelector_RanksPeer(t *testing.T) {
	// a is a host of ours with two slots. The peer has a lower priority.
	type slots = domain.FleetSlots
	tests := []struct {
		name     string
		aHolds   string
		aActive  int
		report   []domain.FleetModel
		peerCap  int
		peerBusy int
		low      bool
		want     string
	}{
		{name: "equal goes home", aHolds: "m", report: []domain.FleetModel{slotReport("m", true, slots{Loaded: 4})}, want: "a"},
		{name: "loaded on the peer beats a swap at home", aHolds: "x", report: []domain.FleetModel{slotReport("m", true, slots{Loaded: 4})}, want: "peer"},
		{name: "free on the peer beats overflow at home", aHolds: "m", aActive: 2, report: []domain.FleetModel{slotReport("m", true, slots{Loaded: 1})}, want: "peer"},
		{name: "busy peer: idle swap at home", aHolds: "x", report: []domain.FleetModel{slotReport("m", true, slots{BusySwap: 1})}, want: "a"},
		{name: "overflow on the peer beats a swap at home", aHolds: "x", report: []domain.FleetModel{slotReport("m", true, slots{Overflow: 1})}, want: "peer"},
		{name: "low rank swaps an idle host instead", aHolds: "x", low: true, report: []domain.FleetModel{slotReport("m", true, slots{Overflow: 1})}, want: "a"},
		{name: "our own limit on the peer", aHolds: "x", peerCap: 1, peerBusy: 3, report: []domain.FleetModel{slotReport("m", true, slots{Loaded: 9})}, want: "a"},
		{name: "model gone from the peer", aHolds: "x", aActive: 2, report: []domain.FleetModel{slotReport("z", true, slots{Loaded: 9})}, want: "a"},
		{name: "no report counts as unknown", aHolds: "x", want: "peer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, peer := peerFleet(tt.peerCap)
			f.report(tt.aHolds)
			f.models.Forget(peer.URLString) // report covers every endpoint
			for range tt.aActive {
				f.selector.IncrementConnections(f.endpoints[0])
			}
			for range tt.peerBusy {
				f.selector.IncrementConnections(peer)
			}
			if tt.report != nil {
				f.models.SetFleet(peer.URLString, &domain.FleetReport{Models: tt.report}, time.Now())
			}
			ctx := modelCtx(t, "m")
			if tt.low {
				ctx = rankCtx(ctx, domain.RankBandLow)
			}
			if got := f.pick(t, ctx); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

// peerFleet returns one host of ours, a, and a peer without a report.
func peerFleet(peerCap int) (*swapFleet, *domain.Endpoint) {
	f := newSwapFleet()
	f.endpoints = f.endpoints[:2]
	peer := f.endpoints[1]
	peer.Name, peer.Peer, peer.MaxActive = "peer", true, peerCap
	f.models.Forget(peer.URLString)
	return f, peer
}

func TestPrioritySelector_PeerBurst(t *testing.T) {
	f, peer := peerFleet(0)
	f.report("m")
	for range 2 {
		f.selector.IncrementConnections(f.endpoints[0])
	}
	report := &domain.FleetReport{Models: []domain.FleetModel{slotReport("m", true, domain.FleetSlots{Loaded: 2})}}
	f.models.SetFleet(peer.URLString, report, time.Now())

	burst := func(n int) []string {
		var got []string
		for range n {
			got = append(got, f.pick(t, modelCtx(t, "m")))
		}
		return got
	}
	// The peer has two slots; after that home overflows.
	if got := burst(3); !slices.Equal(got, []string{"peer", "peer", "a"}) {
		t.Errorf("burst: %v", got)
	}
	// A report asked for straight away may not count them yet.
	f.models.SetFleet(peer.URLString, report, time.Now())
	if got := burst(1); got[0] != "a" {
		t.Errorf("right after a report: %v", got)
	}
	// One that ends frees its slot without waiting for a report.
	f.selector.IncrementConnections(peer)
	f.selector.DecrementConnections(peer)
	if got := burst(1); got[0] != "peer" {
		t.Errorf("after one ended: %v", got)
	}
	f.models.SetFleet(peer.URLString, report, time.Now().Add(time.Second))
	if got := burst(2); !slices.Equal(got, []string{"peer", "peer"}) {
		t.Errorf("after a later report: %v", got)
	}
}

func TestPrioritySelector_PicksTheModelLoadedOnThePeer(t *testing.T) {
	f, peer := peerFleet(0)
	f.report("x")
	f.models.SetFleet(peer.URLString, &domain.FleetReport{Models: []domain.FleetModel{
		slotReport("big", false, domain.FleetSlots{BusySwap: 1}),
		slotReport("full", true, domain.FleetSlots{Overflow: 1}),
		slotReport("Small", true, domain.FleetSlots{Loaded: 1}),
	}}, time.Now())
	all := []string{"big", "full", "Small"}
	choice := domain.NewModelChoice(map[string][]string{f.endpoints[0].URLString: all, peer.URLString: all}, nil)
	ctx := constants.WithModelChoice(modelCtx(t, "default"), choice)
	if got := f.pick(t, ctx); got != "peer" {
		t.Fatalf("got %s, want peer", got)
	}
	if model, _ := choice.Model(peer.URLString); model != "Small" {
		t.Errorf("got %s, want Small", model)
	}
}

func TestSetFleet_Watched(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		peer := g.endpoints[0]
		peer.Peer = true
		full := domain.FleetReport{Revision: "full", Models: []domain.FleetModel{slotReport("m", true, domain.FleetSlots{})}}
		free := domain.FleetReport{Revision: "free", Models: []domain.FleetModel{slotReport("m", true, domain.FleetSlots{Loaded: 1})}}
		if g.models.SetFleet(peer.URLString, &free, time.Now()) {
			t.Error("nothing is on its way")
		}
		time.Sleep(domain.FleetWait)
		place := g.take(modelCtx(t, "m"), "a") // the report is still good
		if !g.models.SetFleet(peer.URLString, &full, time.Now()) {
			t.Error("the report may not have counted what was just sent")
		}
		time.Sleep(settleTime)
		if g.models.SetFleet(peer.URLString, &full, time.Now()) {
			t.Error("a later one has")
		}
		place.Release()

		// A request that the peer refused goes there again as soon as that has a place, and
		// not after the two seconds it was told.
		got, start := make(chan time.Duration), time.Now()
		go func() {
			ticket := &domain.Ticket{}
			ticket.Decline(peer.URLString, time.Now().Add(2*time.Second))
			place, err := g.Admit(modelCtx(t, "m"), ticket, g.endpoints)
			if err != nil {
				t.Error(err)
				return
			}
			got <- time.Since(start)
			place.Release()
		}()
		time.Sleep(100 * time.Millisecond)
		g.models.SetFleet(peer.URLString, &free, time.Now())
		if took := <-got; took != 100*time.Millisecond {
			t.Errorf("after %v", took)
		}

		time.Sleep(loadedStateTTL + time.Second)
		g.models.FleetStale(peer.URLString)
		if _, ok := g.selector.PeerFree(peer); ok {
			t.Error("nobody tells of changes any more, so the report is too old")
		}
	})
}

func TestRoomFor(t *testing.T) {
	f, peer := peerFleet(0)
	own := f.endpoints[0]
	own.MaxActive = 3
	f.selector.IncrementConnections(own)
	if room := f.selector.RoomFor(own, "m"); room.Loaded != nil || room.Free == nil || *room.Free != 2 {
		t.Errorf("own host: %+v", room)
	}
	own.MaxActive = 1
	f.selector.IncrementConnections(own)
	if room := f.selector.RoomFor(own, "m"); *room.Free != 0 {
		t.Errorf("over its limit: %d", *room.Free)
	}
	own.MaxActive = 0
	if room := f.selector.RoomFor(own, "m"); room.Free != nil {
		t.Error("it has no limit")
	}

	if room := f.selector.RoomFor(peer, "Big"); room != (domain.ModelRoom{}) {
		t.Errorf("before its first report: %+v", room)
	}
	f.models.SetFleet(peer.URLString, &domain.FleetReport{Models: []domain.FleetModel{
		slotReport("big", true, domain.FleetSlots{Loaded: 4, Empty: 2}), slotReport("open", true, domain.FleetSlots{Loaded: domain.FleetNoLimit}), {ID: "silent"},
	}}, time.Now())
	if room := f.selector.RoomFor(peer, "Big"); room.Loaded == nil || !*room.Loaded || *room.Free != 4 {
		t.Errorf("peer: %+v", room)
	}
	if room := f.selector.RoomFor(peer, "open"); room.Free != nil {
		t.Error("no limit is not a number of places")
	}
	if room := f.selector.RoomFor(peer, "silent"); room.Loaded != nil {
		t.Error("it does not say whether that is loaded")
	}
}

const settleTime = 2 * peerReportLag

func TestSignal(t *testing.T) {
	var s signal
	s.notify()
	first := s.next()
	if s.next() != first {
		t.Error("all wait for the same change")
	}
	s.notify()
	<-first
	select {
	case <-s.next():
		t.Error("nothing has changed since")
	default:
	}
}
