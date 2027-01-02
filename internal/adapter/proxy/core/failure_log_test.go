package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// trackerClock is a FailureTracker whose time a test sets, so that the window and the pauses
// between the failures are the test's to choose.
type trackerClock struct {
	tracker *FailureTracker
	at      time.Time
	// logs are what the tracker asked to have logged, one entry per time it did.
	logs []map[string]any
}

func newTrackerClock() *trackerClock {
	c := &trackerClock{tracker: NewFailureTracker(), at: time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)}
	c.tracker.now = func() time.Time { return c.at }
	return c
}

// step moves the clock on.
func (c *trackerClock) step(by time.Duration) {
	c.at = c.at.Add(by)
}

// fail is one chat failing on the host, ten seconds after the turn before it.
func (c *trackerClock) fail(chat, text string) {
	c.step(10 * time.Second)
	ctx := context.Background()
	if chat != "" {
		ctx = constants.WithStickyAffinity(ctx, domain.StickyAffinity{Key: chat, Source: "session_header"})
	}
	c.tracker.NoteFailure(ctx, &domain.Endpoint{Name: "a", URLString: "http://backend1:8080"}, text,
		func(message string, args ...any) {
			c.logs = append(c.logs, fieldsOf(message, args...))
		})
}

// fieldsOf turns a log call into the fields it named.
func fieldsOf(message string, args ...any) map[string]any {
	fields := map[string]any{"message": message}
	for i := 0; i+1 < len(args); i += 2 {
		fields[args[i].(string)] = args[i+1]
	}
	return fields
}

// succeed is a turn that the host answered well.
func (c *trackerClock) succeed() {
	c.step(10 * time.Second)
	c.tracker.NoteSuccess(&domain.Endpoint{Name: "a", URLString: "http://backend1:8080"})
}

// Rule 5: three different chats failing on one host within five minutes, and none succeeding in
// between, are said once. Nothing else is.
func TestFailureTracker_SeveralChatsSaidOnce(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// turns are the chats that failed, "-" for a turn that succeeded there.
		turns []string
		want  int
		// chats is how many the log counts, 0 when it says nothing.
		chats int
	}{
		{name: "two chats say nothing", turns: []string{"one", "two"}},
		{name: "the same chat three times says nothing", turns: []string{"one", "one", "one"}},
		{name: "three chats say it once", turns: []string{"one", "two", "three"}, want: 1, chats: 3},
		{name: "a fourth does not say it again", turns: []string{"one", "two", "three", "four"}, want: 1, chats: 3},
		{name: "a success in between starts afresh", turns: []string{"one", "two", "-", "three", "four", "five"}, want: 1, chats: 3},
		{name: "a success after the three says nothing more", turns: []string{"one", "two", "three", "-", "four", "five"}, want: 1, chats: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := newTrackerClock()
			for _, turn := range tc.turns {
				if turn == "-" {
					clock.succeed()
					continue
				}
				clock.fail(turn, "non-finite logits")
			}
			assert.Len(t, clock.logs, tc.want, "the log: %v", clock.logs)
			if tc.chats > 0 {
				require.Contains(t, clock.logs[0], "distinct_chats", "the log says how many chats failed")
				assert.Equal(t, tc.chats, clock.logs[0]["distinct_chats"])
				assert.Equal(t, "http://backend1:8080", clock.logs[0]["endpoint_url"])
				assert.Equal(t, "non-finite logits", clock.logs[0]["error"])
			}
		})
	}
}

// Once the window has passed the failures no longer count together.
func TestFailureTracker_WindowPasses(t *testing.T) {
	t.Parallel()

	clock := newTrackerClock()
	clock.fail("one", "first")
	clock.fail("two", "second")
	clock.step(failureLogWindow)
	clock.fail("three", "third")

	assert.Empty(t, clock.logs, "the first two are outside the window")
}

// A request with no chat identity says nothing: there is no way to tell one chat from another.
func TestFailureTracker_NoChatSaysNothing(t *testing.T) {
	t.Parallel()

	clock := newTrackerClock()
	for range failureLogThreshold {
		clock.fail("", "no chat")
	}
	assert.Empty(t, clock.logs)
}
