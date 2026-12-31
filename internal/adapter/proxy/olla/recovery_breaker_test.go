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

// A breaker that an outage has opened must not keep requests from the host once a health check
// has found the host back, neither for the rest of its 30 seconds nor while the first is
// being answered.
func TestBreakerDoesNotOutlastTheOutage(t *testing.T) {
	const requests = 5
	arrived, answer := make(chan struct{}, requests), make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-answer
		_, _ = w.Write([]byte("ok"))
	}))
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
	done := make(chan error, requests)
	for range requests {
		go func() { done <- send() }()
	}
	unanswered := requests
	for range requests {
		select {
		case <-arrived:
		case err := <-done:
			unanswered--
			t.Errorf("turned away while the others are being answered: %v", err)
		}
	}
	close(answer)
	for range unanswered {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("no answer")
		}
	}
	require.False(t, breaker.Tripped())

	for range circuitBreakerThreshold - 1 {
		breaker.RecordFailure(0)
	}
	require.False(t, breaker.Tripped(), "the failures of the outage are forgotten")
	breaker.RecordFailure(0)
	require.Error(t, send(), "new ones count")
}
