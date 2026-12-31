package constants

import "time"

// Retry and backoff constants
const (
	// An endpoint that is down is looked at every second check interval, so that it is used
	// again soon after it is back. One small request in that time is no burden to anybody.
	DefaultMaxBackoffMultiplier = 2

	// Maximum backoff duration for health checks and retries
	DefaultMaxBackoff = 60 * time.Second

	// Default base interval for retry attempts
	DefaultRetryInterval = 2 * time.Second

	// Connection retry backoff multiplier (linear: failures * 2 seconds)
	ConnectionRetryBackoffMultiplier = 2
)
