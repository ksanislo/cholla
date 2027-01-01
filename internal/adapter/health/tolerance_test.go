package health

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

func TestToleratesMiss(t *testing.T) {
	for _, tt := range []struct {
		status, result domain.EndpointStatus
		failed, after  int
		want           bool
	}{
		{domain.StatusHealthy, domain.StatusOffline, 0, 0, false},
		{domain.StatusHealthy, domain.StatusOffline, 0, 1, false},
		{domain.StatusHealthy, domain.StatusOffline, 0, 3, true},
		{domain.StatusHealthy, domain.StatusUnhealthy, 1, 3, true},
		{domain.StatusHealthy, domain.StatusOffline, 2, 3, false},
		{domain.StatusOffline, domain.StatusOffline, 0, 3, false},
		{domain.StatusHealthy, domain.StatusHealthy, 0, 3, false},
	} {
		endpoint := &domain.Endpoint{Status: tt.status, ConsecutiveFailures: tt.failed, OfflineAfter: tt.after}
		result := &domain.HealthCheckResult{Status: tt.result}
		assert.Equal(t, tt.want, toleratesMiss(endpoint, result), "%+v", tt)

		refused := &domain.HealthCheckResult{Status: tt.result, Error: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
		assert.False(t, toleratesMiss(endpoint, refused), "a closed port is no miss: %+v", tt)

		endpoint.Availability = domain.NewAvailability(nil, false, 0)
		endpoint.Availability.SetInstalled([]domain.InstalledModel{{Name: "m"}})
		endpoint.Availability.ExpectLoad("m")
		failed := tt.result == domain.StatusOffline || tt.result == domain.StatusUnhealthy
		assert.Equal(t, failed && tt.status.IsRoutable(), toleratesMiss(endpoint, result), "while it loads a model: %+v", tt)
		assert.Equal(t, failed && tt.status.IsRoutable(), toleratesMiss(endpoint, refused), "its port is closed while it loads a model: %+v", tt)
	}
}

func TestCheck_LoadingSaguaroIsPausedNotDown(t *testing.T) {
	for _, tt := range []struct {
		body, format string
		status       domain.EndpointStatus
		paused       string
	}{
		{`{"status":"loading"}`, domain.LoadedModelsSaguaro, domain.StatusHealthy, "loading"},
		{`{"status":"failed"}`, domain.LoadedModelsSaguaro, domain.StatusHealthy, "failed"},
		{`<html>`, domain.LoadedModelsSaguaro, domain.StatusUnhealthy, ""},
		{`{"status":"loading"}`, "", domain.StatusUnhealthy, ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(tt.body))
		}))
		endpoint := rlEndpoint(t, srv.URL)
		endpoint.LoadedModelsFormat, endpoint.Availability = tt.format, domain.NewAvailability(nil, false, 0)
		result, err := NewHealthClient(http.DefaultClient).Check(t.Context(), endpoint)
		srv.Close()
		require.NoError(t, err)
		assert.Equal(t, tt.status, result.Status, tt.body)
		assert.Equal(t, tt.paused, endpoint.Availability.Paused(), tt.body)
	}
}

func TestCheck_PeerWithoutHostsIsAskedAsOften(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	for _, peer := range []bool{true, false} {
		repo := newMockRepository()
		checker := NewHTTPHealthChecker(repo, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)), http.DefaultClient)
		endpoint := rlEndpoint(t, srv.URL)
		endpoint.Peer, endpoint.CheckInterval, endpoint.BackoffMultiplier = peer, 2*time.Second, 1
		require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
		asked.Store(0)
		for range 5 {
			endpoints, err := repo.GetAll(t.Context())
			require.NoError(t, err)
			checker.checkEndpoint(t.Context(), endpoints[0])
		}
		endpoints, err := repo.GetAll(t.Context())
		require.NoError(t, err)
		wait := endpoints[0].NextCheckTime.Sub(endpoints[0].LastChecked)
		assert.Equal(t, peer, wait == 2*time.Second, "peer %v waits %v", peer, wait)
		assert.Equal(t, int64(5), asked.Load(), "every check asks")
		assert.Equal(t, 5, endpoints[0].ConsecutiveFailures)
	}
}
