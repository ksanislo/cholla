package health

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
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
		assert.Equal(t, tt.want, toleratesMiss(endpoint, tt.result), "%+v", tt)

		endpoint.Availability = domain.NewAvailability(nil, false, 0)
		endpoint.Availability.SetInstalled([]domain.InstalledModel{{Name: "m"}})
		endpoint.Availability.ExpectLoad("m")
		failed := tt.result == domain.StatusOffline || tt.result == domain.StatusUnhealthy
		assert.Equal(t, failed && tt.status.IsRoutable(), toleratesMiss(endpoint, tt.result), "while it loads a model: %+v", tt)
	}
}

func TestCheck_LoadingSaguaroIsPausedNotDown(t *testing.T) {
	for _, tt := range []struct {
		body, format string
		status       domain.EndpointStatus
		paused       string
	}{
		{`{"status":"loading"}`, domain.LoadedModelsSaguaro, domain.StatusHealthy, "loading"},
		{`{"status":"failed"}`, domain.LoadedModelsSaguaro, domain.StatusUnhealthy, ""},
		{`<html>`, domain.LoadedModelsSaguaro, domain.StatusUnhealthy, ""},
		{`{"status":"loading"}`, "", domain.StatusUnhealthy, ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(tt.body))
		}))
		endpoint := rlEndpoint(t, srv.URL)
		endpoint.LoadedModelsFormat, endpoint.Availability = tt.format, domain.NewAvailability(nil, false, 0)
		result, err := NewHealthClient(http.DefaultClient, NewCircuitBreaker()).Check(t.Context(), endpoint)
		srv.Close()
		require.NoError(t, err)
		assert.Equal(t, tt.status, result.Status, tt.body)
		assert.Equal(t, tt.paused, endpoint.Availability.Paused(), tt.body)
	}
}
