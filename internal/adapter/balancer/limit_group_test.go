package balancer

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func everyHost() map[string]domain.ClientCredential {
	return map[string]domain.ClientCredential{"a": {}, "b": {}, "c": {}}
}

// The clients of one limit_group have one limit between them, and each keeps its own as well.
func TestAdmission_LimitGroup(t *testing.T) {
	shared := func(most int, hosts map[string]int) *domain.LimitGroup {
		return &domain.LimitGroup{Name: "shared", MaxConcurrent: most, Hosts: hosts}
	}
	t.Run("one limit over both", func(t *testing.T) {
		g := newGate(t, config.QueueConfig{}, false, 9, 9, 9)
		g.report("m", "m", "m")
		group := shared(2, map[string]int{"a": 1})
		alice := as(modelCtx(t, "m"), &domain.Client{Name: "alice", Group: group, Keychain: everyHost()})
		bob := as(modelCtx(t, "m"), &domain.Client{Name: "bob", Group: group, Keychain: everyHost()})

		first, err := g.admit(alice)
		if err != nil || first.Endpoint.Name != "a" {
			t.Fatalf("got %v, %v, want a", first, err)
		}
		// a has the one place the group has there, so this one goes elsewhere.
		second, err := g.admit(bob)
		if err != nil || second.Endpoint.Name == "a" {
			t.Fatalf("got %v, %v, want another host", second, err)
		}
		g.refused(alice, http.StatusTooManyRequests)
		g.refused(bob, http.StatusTooManyRequests)
		// A client outside the group is not held back by it.
		voice := g.take(as(modelCtx(t, "m"), &domain.Client{Name: "voice", Keychain: everyHost()}), "a")

		first.Release()
		second.Release()
		// The group has both of its places again, for whoever asks first.
		again, err := g.admit(alice)
		if err != nil {
			t.Errorf("the group has a place again: %v", err)
		}
		other, err := g.admit(bob)
		if err != nil {
			t.Errorf("the group has another: %v", err)
		}
		g.refused(alice, http.StatusTooManyRequests)
		again.Release()
		other.Release()
		voice.Release()
	})
	t.Run("its own limit still counts", func(t *testing.T) {
		g := newGate(t, config.QueueConfig{}, false, 9, 9, 9)
		g.report("m", "m", "m")
		group := shared(3, nil)
		alice := as(modelCtx(t, "m"), &domain.Client{Name: "alice", MaxConcurrent: 1, Group: group, Keychain: everyHost()})
		g.take(alice, "a")
		g.refused(alice, http.StatusTooManyRequests)
		// Another of the group may still have its own.
		g.take(as(modelCtx(t, "m"), &domain.Client{Name: "bob", Group: group, Keychain: everyHost()}), "a")
	})
	t.Run("what waits at a peer counts", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			g := lineGate(t, queueConfig(), false, "b")
			defer g.Close()
			group := shared(2, nil)
			alice := as(modelCtx(t, "m"), &domain.Client{Name: "alice", Group: group, Keychain: everyHost()})
			bob := as(modelCtx(t, "m"), &domain.Client{Name: "bob", Group: group, Keychain: everyHost()})
			first, second := g.line(alice, &domain.Ticket{}), g.line(bob, &domain.Ticket{})
			wantLine(t, first, "b", 20*time.Second)
			wantLine(t, second, "b", 20*time.Second)
			if place := g.line(alice, &domain.Ticket{}); place != nil {
				t.Errorf("the group has both of its places in line, and still got %+v", place)
			}
			// Each gives back what it took once, and then there is room for another.
			first.Began()
			first.Release()
			third := g.line(bob, &domain.Ticket{})
			wantLine(t, third, "b", 20*time.Second)
			second.Release()
			third.Release()
			if all := g.Stats(nil, g.endpoints); all.Waiting != 0 || all.QueuedBytes != 0 {
				t.Errorf("left over: %+v", all)
			}
		})
	})
	// A request handed to a peer takes a place here by leaving that line, which adds nothing
	// to the group's count, so the group at exactly its limit still has room for it.
	t.Run("what waits at a peer takes a place here", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			g := lineGate(t, queueConfig(), false, "a", "b")
			defer g.Close()
			g.endpoints[0].MaxActive = 2
			group := shared(2, nil)
			alice := as(modelCtx(t, "m"), &domain.Client{Name: "alice", Group: group, Keychain: everyHost()})
			other := as(modelCtx(t, "m"), &domain.Client{Name: "other", Keychain: everyHost()})
			bob := as(modelCtx(t, "m"), &domain.Client{Name: "bob", Group: group, Keychain: everyHost()})
			first := g.take(alice, "a")
			// Both of a's places are taken, so bob goes to wait at the peer, and the group is
			// then at its limit.
			second := g.take(other, "a")
			away := g.inLine(bob, &domain.Ticket{})
			second.Release() // a has a place again, and taking it leaves the group as it was
			time.Sleep(aMoment)
			if !away.asked() {
				t.Error("the group at its limit will not take back a request that adds nothing to it")
			}
			away.Recalled(domain.RecallGivenBack)
			away.Release()
			first.Release()
			time.Sleep(reservedFor + time.Second)
			g.assertIdle()
		})
	})
	// A client that has left its group in the config leaves its counts there too, so that the
	// group is forgotten once what it held has ended, and a group of the same name later does
	// not take up where the old one left off.
	t.Run("a client that leaves the group", func(t *testing.T) {
		g := newGate(t, config.QueueConfig{}, false, 9, 9, 9)
		g.report("m", "m", "m")
		alice := &domain.Client{Name: "alice", Group: shared(2, nil), Keychain: everyHost()}
		domain.NewClientAccount(alice)
		running := g.take(as(modelCtx(t, "m"), alice), "a")
		require.Contains(t, g.groups, "shared")

		alone := &domain.Client{Name: "alice", Keychain: everyHost()}
		domain.NewClientAccount(alone)
		alice.Account().Update(alone)
		g.MembersChanged()
		require.Contains(t, g.groups, "shared", "what it runs still counts")
		running.Release()
		g.MembersChanged()
		require.Empty(t, g.groups, "nothing of the group is left")
	})

	t.Run("a change of the group takes effect", func(t *testing.T) {
		g := newGate(t, config.QueueConfig{}, false, 9, 9, 9)
		g.report("m", "m", "m")
		group := shared(1, nil)
		alice := &domain.Client{Name: "alice", Group: group, Keychain: everyHost()}
		domain.NewClientAccount(alice)
		aliceCtx := as(modelCtx(t, "m"), alice)
		running := g.take(aliceCtx, "a")
		g.refused(aliceCtx, http.StatusTooManyRequests)

		// The config has another limit now, as MembersChanged is told of it.
		wider := &domain.Client{Name: "alice", Group: shared(2, nil), Keychain: everyHost()}
		domain.NewClientAccount(wider)
		alice.Account().Update(wider)
		g.MembersChanged()
		if _, err := g.admit(as(modelCtx(t, "m"), wider)); err != nil {
			t.Errorf("the group has two places now: %v", err)
		}
		running.Release()
	})
}

// What a client may use of a host says what its group leaves it.
func TestShares_LimitGroup(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 4, 4, 4)
		g.report("m", "m", "m")
		group := &domain.LimitGroup{Name: "shared", Hosts: map[string]int{"a": 2}}
		alice := as(modelCtx(t, "m"), &domain.Client{Name: "alice", Group: group, Keychain: everyHost()})
		bob := as(modelCtx(t, "m"), &domain.Client{Name: "bob", Group: group, Keychain: everyHost()})
		share := func() *domain.FleetShare { return g.Shares(alice, g.endpoints[:1])["a"] }

		assert.Equal(t, 2, share().Places, "the group's own limit on a")
		assert.Equal(t, 2, share().Free)
		g.take(bob, "a")
		assert.Equal(t, 1, share().Free, "what the others of the group run is not free")
		assert.Equal(t, 2, share().Places)
	})
}
