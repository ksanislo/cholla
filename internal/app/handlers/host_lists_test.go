package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// listFleet is two hosts just after a start. What they are known to have is from the last run: s
// had x and no longer has it, and b has got it since.
type listFleet struct {
	app    *Application
	s, b   *domain.Endpoint
	lookup func(ctx context.Context) []*domain.Endpoint
	asked  int
}

func newListFleet(t *testing.T, queue bool) *listFleet {
	t.Helper()
	host := func(name string) *domain.Endpoint {
		e := &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, LastChecked: time.Now(), Availability: &domain.Availability{}}
		e.Availability.AwaitFirstLook()
		e.Availability.Remember(time.Now().Add(-time.Hour))
		return e
	}
	f := &listFleet{s: host("s"), b: host("b")}
	all := []*domain.Endpoint{f.s, f.b}
	cfg := config.DefaultConfig()
	cfg.Proxy.Queue.Enabled = queue
	f.app = &Application{Config: cfg, repository: &mockStatusEndpointRepository{endpoints: all}, discoveryService: &mockDiscoveryService{}}
	return f
}

// listed is what happens when a host has said which models it has.
func listed(e *domain.Endpoint) {
	e.Availability.Recalled()
	e.Availability.FirstLookDone()
}

// knownFor is the registry: old lists first, then whatever the hosts have said.
func (f *listFleet) knownFor(context.Context) (has []*domain.Endpoint) {
	if !f.s.Availability.RememberedFrom().IsZero() {
		has = append(has, f.s)
	}
	if f.b.Availability.RememberedFrom().IsZero() {
		has = append(has, f.b)
	}
	return has
}

func (f *listFleet) ask(t *testing.T, length int64) (names []string, pr *proxyRequest) {
	t.Helper()
	pr = &proxyRequest{
		model: "x", method: http.MethodPost, targetPath: "/v1/chat/completions", contentLength: length,
		profile: domain.NewRequestProfile("/v1/chat/completions"), stats: &ports.RequestStats{StartTime: time.Now()},
	}
	endpoints, err := f.app.acceptingEndpoints(t.Context(), pr, func(ctx context.Context) ([]*domain.Endpoint, error) {
		f.asked++
		return f.lookup(ctx), nil
	})
	require.NoError(t, err)
	for _, e := range endpoints {
		names = append(names, e.Name)
	}
	return names, pr
}

// The new list comes after the model was looked up in the old one, and before anybody asks how old
// that was.
func TestHostLists_NewListRightAfterTheLookup(t *testing.T) {
	t.Parallel()
	for _, queue := range []bool{false, true} {
		for _, both := range []bool{false, true} {
			f := newListFleet(t, queue)
			f.lookup = func(ctx context.Context) []*domain.Endpoint {
				if f.asked > 1 {
					listed(f.b)
				}
				found := f.knownFor(ctx)
				listed(f.s)
				if both {
					listed(f.b)
				}
				return found
			}
			names, pr := f.ask(t, 100)
			assert.Equal(t, []string{"b"}, names, "queue %v, both %v", queue, both)
			assert.False(t, pr.paused)
		}
	}
}

func TestHostLists_OneThatFailedWaitsForTheOthers(t *testing.T) {
	t.Parallel()
	for _, queue := range []bool{false, true} {
		f := newListFleet(t, queue)
		f.lookup = f.knownFor
		f.s.Availability.ListFailed()

		// No room to wait: the client is told to come back, and does not get the 404 of s.
		f.app.heldBodies.Store(maxHeldBodies)
		names, pr := f.ask(t, 100)
		assert.Empty(t, names)
		assert.True(t, pr.paused)
		assert.Equal(t, newHostError, pr.pausedWhy)

		f.app.heldBodies.Store(0)
		time.AfterFunc(100*time.Millisecond, func() { listed(f.b) })
		names, pr = f.ask(t, 100)
		assert.Equal(t, []string{"b"}, names)
		assert.False(t, pr.paused)
	}
}

// Nothing can change for it, so no request waits, although it will be asked again.
func TestHostLists_OnlyOneThatFailed(t *testing.T) {
	t.Parallel()
	for name, settle := range map[string]func(f *listFleet){
		"the other has listed": func(f *listFleet) { listed(f.b) },
		"the other failed too": func(f *listFleet) { f.b.Availability.ListFailed() },
		"the other is down":    func(f *listFleet) { f.b.Status = domain.StatusOffline },
	} {
		f := newListFleet(t, false)
		f.lookup = func(context.Context) []*domain.Endpoint { return []*domain.Endpoint{f.s} }
		f.s.Availability.ListFailed()
		settle(f)
		began := time.Now()
		names, _ := f.ask(t, 100)
		assert.Equal(t, []string{"s"}, names, name)
		assert.Less(t, time.Since(began), firstLookWait/2, name)
		assert.Equal(t, 1, f.asked, name)
	}
}
