package balancer

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// The queue looks for no place where all of a request's hosts are surely full, so they must be.
func TestSurelyFull_Peer(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	anySlots := func() int { return []int{0, 0, 0, 0, 1, 3, domain.FleetNoLimit}[random.IntN(7)] }
	var full, skipped int
	for range 5000 {
		f := newSwapFleet()
		peer := f.endpoints[0]
		peer.Peer, peer.MaxActive = true, random.IntN(3)
		loaded := random.IntN(2) == 0
		f.models.SetFleet(peer.URLString, &domain.FleetReport{Models: []domain.FleetModel{{ID: "m", Loaded: &loaded, Slots: domain.FleetSlots{
			Loaded: anySlots(), Empty: anySlots(), Overflow: anySlots(), IdleSwap: anySlots(), BusySwap: anySlots(),
		}}}}, time.Now())
		for range random.IntN(3) {
			f.selector.IncrementConnections(peer)
		}
		sure := f.selector.surelyFull(peer)
		// Both what it has, and what nobody has heard of.
		model := []string{"m", "other"}[random.IntN(2)]
		got := f.selector.selectPlace(ranked(modelCtx(t, model), random.IntN(domain.MaxRank+1)), f.endpoints[:1], placeOptions{
			blocked: func(*domain.Endpoint) bool { return false }, evictBusy: true, last: true,
		})
		if sure && got != nil {
			t.Fatalf("counts as full, but %s has a place there: %+v", model, f.models.hosts[peer.URLString].peer.models["m"].Slots)
		}
		if got == nil {
			full++
			if sure {
				skipped++
			}
		}
	}
	if skipped == 0 || full == skipped {
		t.Errorf("%d of %d full ones were recognised, want most", skipped, full)
	}
}

// Without a model in the request the peer's report says nothing about its place.
func TestFullPeer_RequestWithoutModel(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		g.take(t.Context(), "b").Release()
	})
}
