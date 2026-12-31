package health

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// Local constants aliasing the shared backoff defaults
const (
	maxBackoff           = constants.DefaultMaxBackoff
	maxBackoffMultiplier = constants.DefaultMaxBackoffMultiplier
)

func TestCalculateBackoff(t *testing.T) {
	tests := []struct {
		name               string
		endpoint           *domain.Endpoint
		success            bool
		expectedInterval   time.Duration
		expectedMultiplier int
		description        string
	}{
		{
			name: "success_resets_backoff",
			endpoint: &domain.Endpoint{
				CheckInterval:     5 * time.Second,
				BackoffMultiplier: 8,
			},
			success:            true,
			expectedInterval:   5 * time.Second,
			expectedMultiplier: 1,
			description:        "Successful check should reset backoff to normal interval",
		},
		{
			name: "first_failure_keeps_normal_interval",
			endpoint: &domain.Endpoint{
				CheckInterval:     5 * time.Second,
				BackoffMultiplier: 1,
			},
			success:            false,
			expectedInterval:   5 * time.Second, // First failure uses normal interval
			expectedMultiplier: 2,
			description:        "First failure should keep normal interval but set multiplier to 2",
		},
		{
			name: "later_failures_double_interval",
			endpoint: &domain.Endpoint{
				CheckInterval:     5 * time.Second,
				BackoffMultiplier: maxBackoffMultiplier,
			},
			success:            false,
			expectedInterval:   10 * time.Second,
			expectedMultiplier: maxBackoffMultiplier,
			description:        "A host that is back is noticed within two intervals, however long it was gone",
		},
		{
			name: "backoff_capped_at_max_seconds",
			endpoint: &domain.Endpoint{
				CheckInterval:     40 * time.Second,
				BackoffMultiplier: 2,
			},
			success:            false,
			expectedInterval:   maxBackoff,
			expectedMultiplier: maxBackoffMultiplier,
			description:        "Interval should be capped at MaxBackoff",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			interval, multiplier := calculateBackoff(tt.endpoint, tt.success)

			assert.Equal(t, tt.expectedInterval, interval,
				"Interval mismatch: %s", tt.description)
			assert.Equal(t, tt.expectedMultiplier, multiplier,
				"Multiplier mismatch: %s", tt.description)
		})
	}
}

// TestBackoffDoesNotUseConsecutiveFailures ensures we don't accidentally use ConsecutiveFailures
// instead of BackoffMultiplier for the calculation (this was the bug we fixed)
func TestBackoffDoesNotUseConsecutiveFailures(t *testing.T) {
	// This test specifically guards against the regression where we used
	// ConsecutiveFailures instead of BackoffMultiplier

	endpoint := &domain.Endpoint{
		CheckInterval:       5 * time.Second,
		BackoffMultiplier:   2,  // Exponential multiplier
		ConsecutiveFailures: 10, // This should NOT affect the calculation
	}

	interval, multiplier := calculateBackoff(endpoint, false)

	// With BackoffMultiplier=2, we use current multiplier for interval, which is the most there is
	assert.Equal(t, 10*time.Second, interval,
		"Backoff should use current BackoffMultiplier (2), not ConsecutiveFailures (10)")
	assert.Equal(t, 2, multiplier,
		"Multiplier should not be affected by ConsecutiveFailures")

	// If we were incorrectly using ConsecutiveFailures, we'd get:
	// interval = 5s * (10 * 2) = 100s (wrong!)
	assert.NotEqual(t, 100*time.Second, interval,
		"Interval should NOT be based on ConsecutiveFailures")
}
