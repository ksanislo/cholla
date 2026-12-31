package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// testDiscoveryService for testing
type testDiscoveryService struct {
	updatedEndpoint *domain.Endpoint
}

func (t *testDiscoveryService) GetEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	return nil, nil
}

func (t *testDiscoveryService) GetHealthyEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	return nil, nil
}

func (t *testDiscoveryService) RefreshEndpoints(ctx context.Context) error {
	return nil
}

func (t *testDiscoveryService) UpdateEndpointStatus(ctx context.Context, endpoint *domain.Endpoint) error {
	// Capture the endpoint for verification
	t.updatedEndpoint = &domain.Endpoint{}
	*t.updatedEndpoint = *endpoint
	return nil
}

func TestMarkEndpointUnhealthyBackoffProgression(t *testing.T) {
	tests := []struct {
		name                       string
		initialBackoffMultiplier   int
		initialConsecutiveFailures int
		expectedBackoffMultiplier  int
		expectedBackoffInterval    time.Duration
	}{
		{
			name:                       "first_failure",
			initialBackoffMultiplier:   0, // uninitialized
			initialConsecutiveFailures: 0,
			expectedBackoffMultiplier:  2,
			expectedBackoffInterval:    5 * time.Second, // First failure uses normal interval
		},
		{
			name:                       "second_failure",
			initialBackoffMultiplier:   2,
			initialConsecutiveFailures: 1,
			expectedBackoffMultiplier:  2,                // capped
			expectedBackoffInterval:    10 * time.Second, // 5s * 2
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create test discovery service
			testDiscovery := &testDiscoveryService{}

			// Create test logger
			logConfig := &logger.Config{Level: "error"}
			log, _, _ := logger.New(logConfig)
			testLogger := logger.NewPlainStyledLogger(log)

			// Create retry handler
			handler := NewRetryHandler(testDiscovery, testLogger)

			// Create test endpoint
			endpoint := &domain.Endpoint{
				Name:                "test-endpoint",
				CheckInterval:       5 * time.Second,
				BackoffMultiplier:   tt.initialBackoffMultiplier,
				ConsecutiveFailures: tt.initialConsecutiveFailures,
			}

			// Mark endpoint as unhealthy
			handler.markEndpointUnhealthy(t.Context(), endpoint)

			// Verify the updated endpoint has correct values
			assert.NotNil(t, testDiscovery.updatedEndpoint)
			assert.Equal(t, tt.expectedBackoffMultiplier, testDiscovery.updatedEndpoint.BackoffMultiplier,
				"BackoffMultiplier should be %d", tt.expectedBackoffMultiplier)
			assert.Equal(t, tt.initialConsecutiveFailures+1, testDiscovery.updatedEndpoint.ConsecutiveFailures,
				"ConsecutiveFailures should increment")
			assert.Equal(t, domain.StatusOffline, testDiscovery.updatedEndpoint.Status,
				"Status should be Offline")

			// Verify NextCheckTime is set correctly
			actualBackoffInterval := testDiscovery.updatedEndpoint.NextCheckTime.Sub(time.Now())

			// Allow 1 second tolerance for test execution time
			assert.InDelta(t, tt.expectedBackoffInterval.Seconds(), actualBackoffInterval.Seconds(), 1,
				"Expected backoff interval ~%v, got %v", tt.expectedBackoffInterval, actualBackoffInterval)
		})
	}
}

func TestMarkEndpointUnhealthyNilEndpoint(t *testing.T) {
	// Create test discovery service
	testDiscovery := &testDiscoveryService{}

	// Create test logger
	logConfig := &logger.Config{Level: "error"}
	log, _, _ := logger.New(logConfig)
	testLogger := logger.NewPlainStyledLogger(log)

	// Create retry handler
	handler := NewRetryHandler(testDiscovery, testLogger)

	// Should not panic or call UpdateEndpointStatus with nil endpoint
	handler.markEndpointUnhealthy(t.Context(), nil)

	// Verify no update was made
	assert.Nil(t, testDiscovery.updatedEndpoint, "Should not update nil endpoint")
}

// A request that hung in an outage may fail long after the host is back, which is no reason to
// take the host out again.
func TestExecuteWithRetry_FailureFromBeforeARecoveryDoesNotDemote(t *testing.T) {
	t.Parallel()
	for _, recovers := range []bool{true, false} {
		discovery := &testDiscoveryService{}
		handler := newCapturingRetryHandler(t, discovery)
		host, other := namedEndpoint("host"), namedEndpoint("other")
		host.Availability = domain.NewAvailability(nil, false, 0)
		host.Availability.NoteRecovered(time.Now().Add(-time.Minute))
		var asked []string
		err := handler.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody),
			[]*domain.Endpoint{host, other}, &roundRobinSelector{}, &ports.RequestStats{},
			func(_ context.Context, _ http.ResponseWriter, _ *http.Request, endpoint *domain.Endpoint, _ *ports.RequestStats) error {
				asked = append(asked, endpoint.Name)
				if endpoint != host {
					return nil
				}
				if recovers {
					host.Availability.NoteRecovered(time.Now().Add(time.Millisecond))
				}
				return &connectionResetError{}
			})
		assert.NoError(t, err)
		assert.Equal(t, []string{"host", "other"}, asked)
		assert.Equal(t, recovers, discovery.updatedEndpoint == nil, "recovers: %v", recovers)
	}
}
