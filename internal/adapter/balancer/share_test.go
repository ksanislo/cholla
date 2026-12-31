package balancer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/core/domain"
)

func hostGate(t *testing.T, limits ...int) *gate {
	t.Helper()
	g := newGate(t, queueConfig(), true, limits...)
	g.report("m", "m", "m")
	return g
}

func forHosts(ctx context.Context, names ...string) context.Context {
	return domain.WithNamedHosts(ctx, names)
}

// A request for one host never gets another, however free that is.
func TestNamedHosts_WaitForThose(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := hostGate(t, 1, 1, 1)
		defer g.Close()
		ctx := as(modelCtx(t, "m"), &domain.Client{Name: "k"})
		a := g.take(forHosts(ctx, "a"), "a")
		g.refused(domain.WithViaOlla(forHosts(ctx, "a")), 503)

		// One place in one line for both hosts of a list, and the first that is free takes it.
		asked := domain.WithPeerWait(domain.WithViaOlla(ctx), domain.PeerWait{ID: "x", Longest: 20 * time.Second})
		b := g.take(forHosts(ctx, "b"), "b")
		both, only := g.waitAll(time.Second, forHosts(asked, "a", "b")), g.waitAll(time.Second, forHosts(ctx, "a"))
		assert.Equal(t, 2, g.Stats(nil, nil).Waiting)
		time.Sleep(time.Second)
		assert.Empty(t, both)
		assert.Empty(t, only, "c is free, but was not named")
		b.Release()
		assert.Equal(t, 0, <-both)
		assert.Equal(t, 1, g.Stats(nil, nil).Waiting)
		assert.Empty(t, only)
		a.Release()
		assert.Equal(t, 0, <-only)
	})
}

// The recall of a request that names its hosts is that of any other.
func TestNamedHosts_GiveBack(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := hostGate(t, 1, 1)
		defer g.Close()
		client := &domain.Client{Name: "k"}
		ctx := as(modelCtx(t, "m"), client)
		a := g.take(forHosts(ctx, "a"), "a")
		asked := forHosts(domain.WithPeerWait(domain.WithViaOlla(ctx), domain.PeerWait{ID: "x", Longest: 20 * time.Second}), "a")
		first := g.waitAll(time.Second, asked)
		assert.True(t, g.GiveBack(client, "x"))
		assert.Equal(t, -1, <-first)
		// It keeps its turn before one that came later, also when it now names other hosts.
		second := g.waitAll(time.Second, forHosts(ctx, "a"))
		again := g.waitAll(time.Second, forHosts(domain.WithPeerWait(domain.WithViaOlla(ctx), domain.PeerWait{ID: "x", Longest: 20 * time.Second}), "a", "z"))
		a.Release()
		assert.Equal(t, 0, <-again)
		assert.Empty(t, second)
		assert.Equal(t, 0, <-second)
	})
}

func TestShares(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := hostGate(t, 4, 2, 3)
		defer g.Close()
		g.endpoints[0].ReservedSlots = 1
		client := &domain.Client{Name: "k", MaxConcurrent: 3, Keychain: map[string]domain.ClientCredential{"a": {}, "b": {}, "c": {MaxConcurrent: 1}}}
		ctx := as(modelCtx(t, "m"), client)
		free := func(ctx context.Context) (free, places []int) {
			shares := g.Shares(ctx, g.endpoints[:3])
			for _, name := range []string{"a", "b", "c"} {
				free, places = append(free, shares[name].Free), append(places, shares[name].Places)
			}
			return free, places
		}
		got, most := free(ctx)
		assert.Equal(t, []int{3, 2, 1}, got, "the whole limit, the host's places, the limit there")
		assert.Equal(t, []int{3, 2, 1}, most)
		_, most = free(ranked(modelCtx(t, "m"), 1))
		assert.Equal(t, []int{3, 2, 3}, most, "the place kept for more important ones is not for this one")

		other := g.take(forHosts(as(modelCtx(t, "m"), &domain.Client{Name: "other"}), "b"), "b")
		c := g.take(forHosts(ctx, "c"), "c")
		got, most = free(ctx)
		assert.Equal(t, []int{2, 1, 0}, got)
		assert.Equal(t, []int{3, 2, 1}, most, "what it has there is still its own")
		got, _ = free(modelCtx(t, "m"))
		assert.Equal(t, []int{4, 1, 2}, got, "without a key there is no limit but the host's")
		c.Release()
		other.Release()
	})
}
