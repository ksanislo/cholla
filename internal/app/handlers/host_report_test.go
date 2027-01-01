package handlers

import (
	"hash/fnv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/version"
)

// It changes the version of this program, so it does not run next to others.
func TestHostStatus_Version(t *testing.T) {
	was := version.Version
	t.Cleanup(func() { version.Version = was })
	version.Version = "0.10.0"

	peer := &domain.Endpoint{Name: "p", Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	assert.Nil(t, hostStatus(peer), "an older one does not say its version")
	peer.Availability.SetVersion("0.10.4+2.g1a2b3c4")
	assert.Equal(t, &domain.HostStatus{Program: "Cholla", Version: "0.10.4+2.g1a2b3c4"}, hostStatus(peer))
	etag := func() uint64 {
		h := fnv.New64a()
		hashHostStatus(h, hostStatus(peer))
		return h.Sum64()
	}
	before := etag()
	peer.Availability.SetVersion("0.9.0")
	assert.Equal(t, &domain.HostStatus{Program: "Cholla", Version: "0.9.0", VersionDiffers: true}, hostStatus(peer))
	assert.NotEqual(t, before, etag(), "the page has to notice")

	host := &domain.Endpoint{Name: "s", Availability: domain.NewAvailability(nil, false, 0)}
	host.Availability.SetVersion("1.4.5")
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), PriorityRange: []int{0, 9}})
	assert.Equal(t, &domain.HostStatus{Program: "Saguaro", Version: "1.4.5", PriorityRange: []int{0, 9}}, hostStatus(host))

	require.NotNil(t, pausedStatus(t.Context(), peer).Host)
	asClient := domain.WithClient(t.Context(), &domain.Client{Name: "alice"})
	assert.Nil(t, pausedStatus(asClient, peer).Host, "versions of other programs are for the operator")
}

// A hold is this Olla's own. What the host says about itself stays apart from it.
func TestPausedStatus_HeldAndBusy(t *testing.T) {
	t.Parallel()
	holds := []domain.Hold{{Path: "/run/a.hold", Note: "a test"}}
	host := &domain.Endpoint{Name: "s", Availability: domain.NewAvailability(func() []domain.Hold { return holds }, false, 0)}
	etag := func() uint64 {
		h := fnv.New64a()
		status := pausedStatus(t.Context(), host)
		hashPausedStatus(h, &status)
		return h.Sum64()
	}
	got := pausedStatus(t.Context(), host)
	assert.Equal(t, []string{"held", ""}, []string{got.Paused, got.HostPaused})
	before := etag()
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), Paused: "loading", Coming: "m"})
	got = pausedStatus(t.Context(), host)
	assert.Equal(t, []string{"held", "loading"}, []string{got.Paused, got.HostPaused})
	assert.Len(t, got.Holds, 1)
	assert.NotEqual(t, before, etag(), "the page has to notice")
	assert.Empty(t, pausedStatus(domain.WithClient(t.Context(), &domain.Client{Name: "alice"}), host).HostPaused)

	free := &domain.Endpoint{Name: "s", Availability: domain.NewAvailability(nil, false, 0)}
	free.Availability.SetBackend(domain.BackendState{At: time.Now(), Paused: "loading"})
	got = pausedStatus(t.Context(), free)
	assert.Equal(t, []string{"loading", ""}, []string{got.Paused, got.HostPaused}, "nothing is said twice")
}
