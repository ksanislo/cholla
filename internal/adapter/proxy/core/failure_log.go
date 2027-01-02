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
	mu       sync.Mutex
	failures map[string][]failureRecord // by endpoint URL, oldest first
	// answered is when each host last answered a request well, zero if it never has. A failure
	// before that answer is not one of the failures that count together.
	answered map[string]time.Time
	// logged says the host has been reported since it last answered well.
	logged map[string]bool
	// now is time.Now unless a test sets it.
	now func() time.Time
}

// NewFailureTracker creates a new FailureTracker.
func NewFailureTracker() *FailureTracker {
	return &FailureTracker{
		failures: make(map[string][]failureRecord),
		answered: make(map[string]time.Time),
		logged:   make(map[string]bool),
		now:      time.Now,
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

	now := t.now()
	url := endpoint.URLString

	t.failures[url] = append(t.failures[url], failureRecord{chatKey: chatKey, timestamp: now, errorText: errorText})
	t.prune(url, now)

	recent := t.sinceLastAnswer(url)
	chats := make(map[string]bool, len(recent))
	for _, f := range recent {
		chats[f.chatKey] = true
	}
	if t.logged[url] || len(chats) < failureLogThreshold {
		return
	}
	t.logRepeatedFailures(endpoint, recent, logFn)
	t.logged[url] = true
}

// sinceLastAnswer is the failures of the host that came after it last answered a request well,
// which is what "none succeeded in between" means.
func (t *FailureTracker) sinceLastAnswer(url string) []failureRecord {
	kept := make([]failureRecord, 0, len(t.failures[url]))
	for _, f := range t.failures[url] {
		if f.timestamp.After(t.answered[url]) {
			kept = append(kept, f)
		}
	}
	return kept
}

// NoteSuccess records that the host answered a request well, which starts the count afresh and
// lets it be reported again if the failures come back.
func (t *FailureTracker) NoteSuccess(endpoint *domain.Endpoint) {
	if endpoint == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	url := endpoint.URLString
	t.answered[url] = now
	t.logged[url] = false
	t.prune(url, now)
}

// prune removes records older than the window.
func (t *FailureTracker) prune(url string, now time.Time) {
	cutoff := now.Add(-failureLogWindow)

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
}

// logRepeatedFailures writes a warning about the failures since the host last answered well,
// with what the last of them said.
func (t *FailureTracker) logRepeatedFailures(endpoint *domain.Endpoint, failures []failureRecord, logFn func(string, ...any)) {
	chats := make(map[string]bool, len(failures))
	latest := failureRecord{}
	for _, f := range failures {
		chats[f.chatKey] = true
		if !f.timestamp.Before(latest.timestamp) {
			latest = f
		}
	}

	// Cut to 200 runes, so that a multi-byte character is never split.
	runes := []rune(latest.errorText)
	if len(runes) > maxErrorTextLen {
		latest.errorText = string(runes[:maxErrorTextLen])
	}

	logFn("multiple chats failed on host, may be unwell",
		"endpoint", endpoint.Name,
		"endpoint_url", endpoint.URLString,
		"distinct_chats", len(chats),
		"window", failureLogWindow.String(),
		"error", latest.errorText)
}
