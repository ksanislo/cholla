package olla

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// A breaker that an outage has opened must not keep requests from the host for the rest of its
// 30 seconds once a health check has found the host back.
func TestBreakerDoesNotOutlastTheOutage(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer backend.Close()
	u, err := url.Parse(backend.URL)
	require.NoError(t, err)
	endpoint := &domain.Endpoint{
		Name: "host", URL: u, URLString: backend.URL, Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0),
	}
	config := &Configuration{}
	config.StreamBufferSize = 8192
	svc, err := NewService(&mockDiscoveryService{}, &mockEndpointSelector{}, config, &mockStatsCollector{}, nil, createTestLogger())
	require.NoError(t, err)
	defer svc.Cleanup()
	send := func() error {
		return svc.ProxyRequestToEndpoints(t.Context(), httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody),
			[]*domain.Endpoint{endpoint}, &ports.RequestStats{StartTime: time.Now()}, createTestLogger())
	}

	endpoint.Availability.NoteRecovered(time.Now().Add(-time.Minute))
	breaker := svc.GetCircuitBreaker(endpoint.Name)
	for range circuitBreakerThreshold {
		breaker.RecordFailure(0)
	}
	require.Error(t, send(), "it opened after the last recovery")

	endpoint.Availability.NoteRecovered(time.Now())
	require.NoError(t, send())
	require.False(t, breaker.Tripped())
}
