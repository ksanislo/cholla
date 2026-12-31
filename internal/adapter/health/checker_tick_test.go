package health

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// fakeFleet answers probes per host. A black-holed host never answers, like a
// sleeping laptop, so its probe ends only when the check's own context does.
type fakeFleet struct {
	delay      map[string]time.Duration
	blackHoled map[string]bool
	refused    map[string]bool
	running    map[string]int
	maxRunning map[string]int
	mu         sync.Mutex
}

func newFakeFleet() *fakeFleet {
	return &fakeFleet{
		delay:      map[string]time.Duration{},
		blackHoled: map[string]bool{},
		refused:    map[string]bool{},
		running:    map[string]int{},
		maxRunning: map[string]int{},
	}
}

func (f *fakeFleet) blackHole(host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blackHoled[host] = true
}

func (f *fakeFleet) refuse(host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[host] = true
}

func (f *fakeFleet) revive(host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.blackHoled, host)
	delete(f.refused, host)
}

func (f *fakeFleet) Do(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	f.mu.Lock()
	f.running[host]++
	f.maxRunning[host] = max(f.maxRunning[host], f.running[host])
	dead, refused, delay := f.blackHoled[host], f.refused[host], f.delay[host]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running[host]--
		f.mu.Unlock()
	}()

	if refused {
		return nil, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	if dead {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	select {
	case <-time.After(delay):
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}}, nil
}

// copyingRepository hands out copies like the real repository, so checks that
// overlap a read do not share an Endpoint.
type copyingRepository struct{ *mockRepository }

func (r copyingRepository) GetAll(context.Context) ([]*domain.Endpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*domain.Endpoint, 0, len(r.endpoints))
	for _, ep := range r.endpoints {
		cp := *ep
		out = append(out, &cp)
	}
	return out, nil
}

// UpdateEndpoint leaves out what is older than what it knows, like the real repository.
func (r copyingRepository) UpdateEndpoint(ctx context.Context, endpoint *domain.Endpoint) error {
	r.mu.RLock()
	known := r.endpoints[endpoint.URLString].LastChecked
	r.mu.RUnlock()
	if endpoint.LastChecked.Before(known) {
		return domain.ErrOutdatedCheck
	}
	return r.mockRepository.UpdateEndpoint(ctx, endpoint)
}

func (r copyingRepository) status(host string) domain.EndpointStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.endpoints["http://"+host].Status
}

func (r copyingRepository) add(t *testing.T, host string, interval, timeout time.Duration) {
	t.Helper()
	u, err := url.Parse("http://" + host)
	require.NoError(t, err)
	r.endpoints[u.String()] = &domain.Endpoint{
		Name: host, URL: u, URLString: u.String(), HealthCheckURLString: u.String() + "/health",
		CheckInterval: interval, CheckTimeout: timeout,
		Status: domain.StatusHealthy, BackoffMultiplier: 1,
	}
}

func TestHealthTick_DetectionLatency(t *testing.T) {
	log := newHealthTestLogger(t)

	for _, tt := range []struct {
		name          string
		tick          time.Duration
		offlineBefore time.Duration
		healthyAt     time.Duration
	}{
		{name: "one second tick", tick: time.Second, offlineBefore: 5 * time.Second},
		// Unset keeps the original 30s cadence.
		{name: "default", healthyAt: 25 * time.Second, offlineBefore: 32 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
				// Several hosts already dead must not delay noticing the next one.
				for _, h := range []string{"dead-a", "dead-b"} {
					repo.add(t, h, 2*time.Second, time.Second)
					fleet.blackHole(h)
				}
				repo.add(t, "standby", 2*time.Second, time.Second)

				checker := NewHTTPHealthChecker(repo, log, fleet)
				checker.SetTickInterval(tt.tick)
				require.NoError(t, checker.StartChecking(t.Context()))
				defer func() { _ = checker.StopChecking(t.Context()) }()

				if tt.healthyAt == 0 {
					time.Sleep(20 * time.Second)
				}
				fleet.blackHole("standby")
				if tt.healthyAt > 0 {
					time.Sleep(tt.healthyAt)
					synctest.Wait()
					assert.Equal(t, domain.StatusHealthy, repo.status("standby"))
				}
				time.Sleep(tt.offlineBefore - tt.healthyAt)
				synctest.Wait()
				assert.Equal(t, domain.StatusOffline, repo.status("standby"))
			})
		})
	}
}

// A probe slower than the tick must still get its whole check_timeout, and must
// not be joined by a second probe of the same endpoint.
func TestHealthTick_SlowProbeKeepsItsTimeout(t *testing.T) {
	log := newHealthTestLogger(t)
	synctest.Test(t, func(t *testing.T) {
		fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
		repo.add(t, "slow", 5*time.Second, 4*time.Second)
		fleet.delay["slow"] = 3500 * time.Millisecond

		checker := NewHTTPHealthChecker(repo, log, fleet)
		checker.SetTickInterval(time.Second)
		require.NoError(t, checker.StartChecking(t.Context()))
		defer func() { _ = checker.StopChecking(t.Context()) }()

		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, domain.StatusHealthy, repo.status("slow"))
		assert.Equal(t, 1, fleet.maxRunning["slow"])
		assert.Equal(t, time.Second.String(), checker.GetSchedulerStats()["check_interval"])
	})
}

func TestHealthTick_StopDoesNotMarkOffline(t *testing.T) {
	log := newHealthTestLogger(t)
	synctest.Test(t, func(t *testing.T) {
		fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
		repo.add(t, "busy", 5*time.Second, 4*time.Second)
		fleet.delay["busy"] = 3 * time.Second

		checker := NewHTTPHealthChecker(repo, log, fleet)
		checker.SetTickInterval(time.Second)
		require.NoError(t, checker.StartChecking(t.Context()))
		time.Sleep(1500 * time.Millisecond)
		require.NoError(t, checker.StopChecking(t.Context()))
		synctest.Wait()
		assert.Equal(t, domain.StatusHealthy, repo.status("busy"))
	})
}

// How long a host is used after it has died, and how soon after it is back, whatever killed it.
func TestHealthTick_OutageAndReturn(t *testing.T) {
	log := newHealthTestLogger(t)
	const interval, timeout, tick = 4 * time.Second, 3 * time.Second, time.Second
	for _, tt := range []struct {
		name  string
		kill  func(*fakeFleet, string)
		stays time.Duration // it is still used so long after it died
		gone  time.Duration
	}{
		{"port closed", (*fakeFleet).refuse, 0, interval + 2*tick},
		{"no answer", (*fakeFleet).blackHole, 2 * interval, 3*(interval+tick) + timeout},
	} {
		for _, outage := range []time.Duration{25 * time.Second, 40 * time.Second, 10 * time.Minute} {
			t.Run(tt.name+" for "+outage.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
					repo.add(t, "host", interval, timeout)
					endpoint := repo.endpoints["http://host"]
					endpoint.OfflineAfter, endpoint.Availability = 3, domain.NewAvailability(nil, false, 0)
					checker := NewHTTPHealthChecker(repo, log, fleet)
					checker.SetTickInterval(tick)
					require.NoError(t, checker.StartChecking(t.Context()))
					defer func() { _ = checker.StopChecking(t.Context()) }()
					time.Sleep(21500 * time.Millisecond)

					died := time.Now()
					tt.kill(fleet, "host")
					time.Sleep(tt.stays)
					if tt.stays > 0 {
						assert.Equal(t, domain.StatusHealthy, repo.status("host"), "one missed check is no outage")
					}
					time.Sleep(tt.gone - tt.stays)
					synctest.Wait()
					assert.Equal(t, domain.StatusOffline, repo.status("host"))

					time.Sleep(outage - time.Since(died))
					fleet.revive("host")
					assert.False(t, endpoint.Availability.RecoveredSince(died))
					time.Sleep(2*interval + timeout + tick)
					synctest.Wait()
					assert.Equal(t, domain.StatusHealthy, repo.status("host"))
					assert.True(t, endpoint.Availability.RecoveredSince(died))
				})
			})
		}
	}
}

// A request finds a host dead while its check waits behind others. The check, which may be the
// first to miss, must not put it back into use.
func TestHealthTick_DemotedWhileWaitingForASlot(t *testing.T) {
	log := newHealthTestLogger(t)
	synctest.Test(t, func(t *testing.T) {
		fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
		repo.add(t, "host", 4*time.Second, 3*time.Second)
		repo.endpoints["http://host"].OfflineAfter = 3
		fleet.blackHole("host")
		checker := NewHTTPHealthChecker(repo, log, fleet)

		slots := make(chan struct{}, 1)
		slots <- struct{}{} // another host's check
		before, err := repo.GetAll(t.Context())
		require.NoError(t, err)
		go checker.checkWithSlot(t.Context(), before[0], slots)
		synctest.Wait()

		demoted := *before[0]
		demoted.Status, demoted.ConsecutiveFailures, demoted.LastChecked = domain.StatusOffline, 1, time.Now()
		require.NoError(t, repo.UpdateEndpoint(t.Context(), &demoted))
		time.Sleep(time.Second)
		<-slots
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, domain.StatusOffline, repo.status("host"))
	})
}

// A host answers a check, but while it did, a request has found it dead. It has not recovered
// then, and nobody may be told so.
func TestHealthTick_OutdatedCheckIsNoRecovery(t *testing.T) {
	log := newHealthTestLogger(t)
	synctest.Test(t, func(t *testing.T) {
		fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
		repo.add(t, "host", 4*time.Second, 3*time.Second)
		repo.endpoints["http://host"].Status = domain.StatusOffline
		fleet.delay["host"] = 2 * time.Second
		checker := NewHTTPHealthChecker(repo, log, fleet)
		recovered := make(chan struct{}, 2)
		checker.SetRecoveryCallback(RecoveryCallbackFunc(func(context.Context, *domain.Endpoint) error {
			recovered <- struct{}{}
			return nil
		}))
		check := func() {
			endpoints, err := repo.GetAll(t.Context())
			require.NoError(t, err)
			checker.checkWithSlot(t.Context(), endpoints[0], make(chan struct{}, 1))
		}

		go check()
		time.Sleep(time.Second)
		found, err := repo.GetAll(t.Context())
		require.NoError(t, err)
		found[0].LastChecked = time.Now()
		require.NoError(t, repo.UpdateEndpoint(t.Context(), found[0]))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Empty(t, recovered)
		assert.Equal(t, domain.StatusOffline, repo.status("host"))

		check()
		synctest.Wait()
		assert.Len(t, recovered, 1)
	})
}

// A closed port takes a host out at once, but what it held only counts as lost when a second
// check in a row has failed. A tunnel that reconnects closes the port just as briefly.
func TestHealthTick_WhatAHostHeldIsLostLater(t *testing.T) {
	log := newHealthTestLogger(t)
	const interval = 4 * time.Second
	for _, tt := range []struct {
		name         string
		kill         func(*fakeFleet, string)
		offlineAfter int
		found        bool // by a request, before the first check
		out          int  // checks after which it is out, and gone
		gone         int
	}{
		{"port closed", (*fakeFleet).refuse, 3, false, 1, 2},
		{"port closed, found by a request", (*fakeFleet).refuse, 3, true, 0, 2},
		{"no answer", (*fakeFleet).blackHole, 1, false, 1, 2},
		{"no answer, some misses allowed", (*fakeFleet).blackHole, 3, false, 3, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fleet, repo := newFakeFleet(), copyingRepository{newMockRepository()}
				repo.add(t, "host", interval, time.Second)
				available := domain.NewAvailability(nil, false, 0)
				repo.endpoints["http://host"].OfflineAfter, repo.endpoints["http://host"].Availability = tt.offlineAfter, available
				told := make(chan struct{}, 9)
				checker := NewHTTPHealthChecker(repo, log, fleet)
				checker.SetUnhealthyCallback(UnhealthyCallbackFunc(func(context.Context, *domain.Endpoint) { told <- struct{}{} }))
				state := func() *domain.Endpoint {
					endpoints, err := repo.GetAll(t.Context())
					require.NoError(t, err)
					return endpoints[0]
				}
				check := func() {
					time.Sleep(interval)
					checker.checkWithSlot(t.Context(), state(), make(chan struct{}, 1))
					synctest.Wait()
				}
				check()
				before := time.Now()
				tt.kill(fleet, "host")
				if tt.found {
					demoted := state()
					demoted.Status, demoted.ConsecutiveFailures, demoted.LastChecked = domain.StatusOffline, 1, time.Now()
					require.NoError(t, repo.UpdateEndpoint(t.Context(), demoted))
				}
				for n := 1; n <= 5; n++ {
					check()
					assert.Equal(t, n >= tt.out, !state().Status.IsRoutable(), "out after %d checks", n)
					assert.Equal(t, n >= tt.gone, available.Gone(), "gone after %d checks", n)
				}
				assert.Len(t, told, 1, "said once")

				fleet.revive("host")
				check()
				assert.False(t, available.Gone())
				assert.True(t, available.GoneSince(before))
				assert.False(t, available.GoneSince(time.Now()))
				tt.kill(fleet, "host")
				check()
				assert.False(t, available.Gone(), "it counts anew")
			})
		})
	}
}
