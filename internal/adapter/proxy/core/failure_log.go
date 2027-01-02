package core

import (
	"context"
	"sync"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// failureLogWindow is how long we look back for repeated failures.
	failureLogWindow = 5 * time.Minute
	// failureLogThreshold is how many distinct chats must fail to trigger a log.
	failureLogThreshold = 3
	// maxErrorTextLen caps the error text in the log message.
	maxErrorTextLen = 200
)

// failureRecord is one chat's failure on one host.
type failureRecord struct {
	chatKey   string
	timestamp time.Time
	errorText string
}

// FailureTracker logs when several chats fail on one host in a short window.
type FailureTracker struct {
	mu        sync.Mutex
	failures  map[string][]failureRecord // by endpoint URL
	successes map[string][]time.Time     // by endpoint URL
	logged    map[string]bool            // endpoints we've already logged for
}

// NewFailureTracker creates a new FailureTracker.
func NewFailureTracker() *FailureTracker {
	return &FailureTracker{
		failures:  make(map[string][]failureRecord),
		successes: make(map[string][]time.Time),
		logged:    make(map[string]bool),
	}
}

// NoteFailure records a chat's failure on an endpoint.
func (t *FailureTracker) NoteFailure(ctx context.Context, endpoint *domain.Endpoint, errorText string, logFn func(string, ...any)) {
	if endpoint == nil {
		return
	}
	affinity := constants.GetStickyAffinity(ctx)
	chatKey := affinity.Key
	if chatKey == "" {
		// No chat identity, so we can't tell if it's a different chat.
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	url := endpoint.URLString

	// Add this failure.
	t.failures[url] = append(t.failures[url], failureRecord{
		chatKey:   chatKey,
		timestamp: now,
		errorText: errorText,
	})

	// Prune old failures and successes.
	t.prune(url, now)

	// Check if we should log.
	if t.logged[url] {
		return
	}

	// Count distinct chats in the window.
	unique := make(map[string]bool)
	var oldest time.Time
	for _, f := range t.failures[url] {
		unique[f.chatKey] = true
		if oldest.IsZero() || f.timestamp.Before(oldest) {
			oldest = f.timestamp
		}
	}

	if len(unique) < failureLogThreshold {
		return
	}

	// Check if any success occurred in the window.
	for _, s := range t.successes[url] {
		if s.After(oldest) {
			// A success happened after the first failure, so don't log.
			return
		}
	}

	// Log once.
	t.logRepeatedFailures(endpoint, t.failures[url], oldest, logFn)
	t.logged[url] = true
}

// NoteSuccess records a chat's success on an endpoint.
func (t *FailureTracker) NoteSuccess(endpoint *domain.Endpoint) {
	if endpoint == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	url := endpoint.URLString
	t.successes[url] = append(t.successes[url], time.Now())
	t.prune(url, time.Now())

	// A success means we can log again if failures happen later.
	t.logged[url] = false
}

// prune removes records older than the window.
func (t *FailureTracker) prune(url string, now time.Time) {
	cutoff := now.Add(-failureLogWindow)

	// Prune failures.
	failures := t.failures[url][:0]
	for _, f := range t.failures[url] {
		if f.timestamp.After(cutoff) {
			failures = append(failures, f)
		}
	}
	if len(failures) == 0 {
		delete(t.failures, url)
	} else {
		t.failures[url] = failures
	}

	// Prune successes.
	successes := t.successes[url][:0]
	for _, s := range t.successes[url] {
		if s.After(cutoff) {
			successes = append(successes, s)
		}
	}
	if len(successes) == 0 {
		delete(t.successes, url)
	} else {
		t.successes[url] = successes
	}
}

// logRepeatedFailures writes a warning about repeated failures.
func (t *FailureTracker) logRepeatedFailures(endpoint *domain.Endpoint, failures []failureRecord, _ time.Time, logFn func(string, ...any)) {
	// Count distinct chats and use the most recent error text for each.
	unique := make(map[string]failureRecord) // chatKey -> most recent failure
	for _, f := range failures {
		if existing, exists := unique[f.chatKey]; !exists || f.timestamp.After(existing.timestamp) {
			unique[f.chatKey] = f
		}
	}

	// Use the most recent error text across all chats for the log message.
	var errorText string
	var mostRecent time.Time
	for _, f := range unique {
		if f.timestamp.After(mostRecent) {
			mostRecent = f.timestamp
			errorText = f.errorText
		}
	}

	// Cut to 200 runes (characters), not bytes, to avoid splitting multi-byte runes.
	runes := []rune(errorText)
	if len(runes) > maxErrorTextLen {
		errorText = string(runes[:maxErrorTextLen])
	}

	logFn("multiple chats failed on host, may be unwell",
		"endpoint", endpoint.Name,
		"endpoint_url", endpoint.URLString,
		"distinct_chats", len(unique),
		"window", failureLogWindow.String(),
		"error", errorText)
}
