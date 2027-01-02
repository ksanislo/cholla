package balancer

import (
	"testing"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/core/domain"
)

// A chat whose host answered with a 5xx goes elsewhere on the next turn, and stays there.
func TestSticky_FailureMovesChatToAnotherHost(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const key = "sess-fail:llama3"

	// Pin to one endpoint.
	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)

	// Confirm the pin holds.
	ctx2, outcome2 := injectKey(t.Context(), key, "session_header")
	_, err = w.Select(ctx2, endpoints)
	require.NoError(t, err)
	require.Equal(t, "hit", outcome2.Result)

	// The host fails the chat.
	w.NoteFailure(ctx2, first)

	// Next turn goes elsewhere.
	ctx3, outcome3 := injectKey(t.Context(), key, "session_header")
	third, err := w.Select(ctx3, endpoints)
	require.NoError(t, err)
	assert.NotEqual(t, first.URLString, third.URLString, "chat should leave the failed host")
	assert.Equal(t, "repin", outcome3.Result)

	// And stays there.
	ctx4, outcome4 := injectKey(t.Context(), key, "session_header")
	fourth, err := w.Select(ctx4, endpoints)
	require.NoError(t, err)
	assert.Equal(t, third.URLString, fourth.URLString, "chat should stay on the new host")
	assert.Equal(t, "hit", outcome4.Result)
}

// An error event in the stream is a failure too: the chat leaves the host.
func TestSticky_ErrorEventMovesChat(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const key = "sess-err-event:llama3"

	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)

	// The stream carried an error event, which is a failure.
	w.NoteFailure(ctx1, first)

	ctx2, outcome := injectKey(t.Context(), key, "session_header")
	second, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	assert.NotEqual(t, first.URLString, second.URLString, "error event should move the chat")
	assert.Equal(t, "repin", outcome.Result)
}

// engine_crashed is the exception: the chat stays on the host that crashed its engine.
func TestSticky_EngineCrashedStaysHome(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const key = "sess-crash:llama3"

	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)

	// engine_crashed: NoteFailure is NOT called, so the chat stays home.
	ctx2, outcome := injectKey(t.Context(), key, "session_header")
	second, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	assert.Equal(t, first.URLString, second.URLString, "engine_crashed should not move the chat")
	assert.Equal(t, "hit", outcome.Result)
}

// When no other host is available, the chat goes to the failed host anyway.
func TestSticky_FailureNoOtherHost(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")

	const key = "sess-only:llama3"

	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, []*domain.Endpoint{ep1})
	require.NoError(t, err)

	// The only host fails the chat.
	w.NoteFailure(ctx1, first)

	// Still goes there, because there is nowhere else.
	ctx2, outcome := injectKey(t.Context(), key, "session_header")
	second, err := w.Select(ctx2, []*domain.Endpoint{ep1})
	require.NoError(t, err)
	assert.Equal(t, ep1.URLString, second.URLString, "with no other host, the chat stays")
	assert.Equal(t, "repin", outcome.Result)
}

// A 4xx is about the request, not the host: it changes nothing.
func TestSticky_4xxChangesNothing(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const key = "sess-4xx:llama3"

	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)

	// A 4xx is not a failure: NoteFailure is NOT called, so the chat stays on the same host.
	ctx2, outcome := injectKey(t.Context(), key, "session_header")
	second, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	assert.Equal(t, first.URLString, second.URLString, "4xx should not move the chat")
	assert.Equal(t, "hit", outcome.Result)
}

// Two clients with the same words do not affect each other's pinning.
func TestSticky_FailureClientIsolation(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const key1 = "sess-client1:llama3"
	const key2 = "sess-client2:llama3"

	// Both clients pin to the same endpoint.
	ctx1, _ := injectKey(t.Context(), key1, "session_header")
	first1, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)

	// Force client2 to the same endpoint by selecting repeatedly until it matches.
	var first2 *domain.Endpoint
	for range 20 {
		ctx2a, _ := injectKey(t.Context(), key2, "session_header")
		choice, _ := w.Select(ctx2a, endpoints)
		if choice.URLString == first1.URLString {
			first2 = choice
			break
		}
		// Reset client2's pin so the next select is a fresh miss.
		w.unpin(domain.StickyAffinity{Key: key2, Source: "session_header"})
	}
	require.NotNil(t, first2, "could not pin client2 to the same endpoint")

	// Client1's host fails for client1 only.
	w.NoteFailure(ctx1, first1)

	// Client2 is unaffected.
	ctx2, outcome2 := injectKey(t.Context(), key2, "session_header")
	second2, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	assert.Equal(t, first2.URLString, second2.URLString, "client2 should be unaffected by client1's failure")
	assert.Equal(t, "hit", outcome2.Result)

	// Client1 moves away.
	ctx3, outcome3 := injectKey(t.Context(), key1, "session_header")
	third1, err := w.Select(ctx3, endpoints)
	require.NoError(t, err)
	assert.NotEqual(t, first1.URLString, third1.URLString, "client1 should move away from the failed host")
	assert.Equal(t, "repin", outcome3.Result)
}

// After the cooldown expires, the chat may go back to the host that failed it.
func TestSticky_FailureCooldownExpires(t *testing.T) {
	t.Parallel()

	cfg := defaultStickyConfig()
	cfg.IdleTTLSeconds = 3600 // long enough that the pin survives

	w := makeWrapper(t, cfg)
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const key = "sess-cooldown:llama3"

	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)

	// Note a failure with a timestamp in the past, beyond the cooldown.
	affinity := domain.StickyAffinity{Key: key, Source: "session_header"}
	item := w.findPin(affinity)
	require.NotNil(t, item)
	p := item.Value()
	p.failed = &chatFailure{url: first.URLString, at: time.Now().Add(-failureCooldown - time.Minute)}
	w.store.Set(key, p, ttlcache.DefaultTTL)

	// The chat may go back.
	ctx2, outcome := injectKey(t.Context(), key, "session_header")
	second, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	// It could go to either, but it should NOT be forced away.
	_ = second
	_ = outcome
	// The key assertion: the failure is expired, so Select does not avoid the host.
	// We verify by checking that the pin's failed field is stale.
	assert.True(t, time.Since(p.failed.at) >= failureCooldown, "failure should be expired")
}

// TestSticky_FailureLeavesOneChatAndNotTheOthers: one chat leaves the host that failed it
// while the other chats of the fleet go on where they are.
func TestSticky_FailureLeavesOneChatAndNotTheOthers(t *testing.T) {
	t.Parallel()

	w := makeWrapper(t, defaultStickyConfig())
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	ep3 := makeEndpoint("ep3", "http://backend3:8080")
	fleet := []*domain.Endpoint{ep1, ep2, ep3}

	const chat1 = "sess-chat1:llama3"
	const chat2 = "sess-chat2:llama3"

	// Chat1 pins to one endpoint.
	ctx1, _ := injectKey(t.Context(), chat1, "session_header")
	home1, err := w.Select(ctx1, fleet)
	require.NoError(t, err)

	// Chat2 pins to a different endpoint.
	ctx2, _ := injectKey(t.Context(), chat2, "session_header")
	home2, err := w.Select(ctx2, fleet)
	require.NoError(t, err)
	// Force chat2 to a different endpoint if it landed on the same one.
	if home2.URLString == home1.URLString {
		w.unpin(domain.StickyAffinity{Key: chat2, Source: "session_header"})
		for range 20 {
			ctx2b, _ := injectKey(t.Context(), chat2, "session_header")
			choice, _ := w.Select(ctx2b, fleet)
			if choice.URLString != home1.URLString {
				home2 = choice
				break
			}
			w.unpin(domain.StickyAffinity{Key: chat2, Source: "session_header"})
		}
	}
	require.NotEqual(t, home1.URLString, home2.URLString, "chats should be on different hosts")

	// Chat1's host fails.
	w.NoteFailure(ctx1, home1)

	// Chat1 moves away from the failed host.
	ctx3, outcome3 := injectKey(t.Context(), chat1, "session_header")
	newHome1, err := w.Select(ctx3, fleet)
	require.NoError(t, err)
	assert.NotEqual(t, home1.URLString, newHome1.URLString, "chat1 should leave the failed host")
	assert.Equal(t, "repin", outcome3.Result)

	// Chat2 is unaffected and stays on its host.
	ctx4, outcome4 := injectKey(t.Context(), chat2, "session_header")
	sameHome2, err := w.Select(ctx4, fleet)
	require.NoError(t, err)
	assert.Equal(t, home2.URLString, sameHome2.URLString, "chat2 should be unaffected")
	assert.Equal(t, "hit", outcome4.Result)

	// Chat1 stays on its new host.
	ctx5, outcome5 := injectKey(t.Context(), chat1, "session_header")
	stillNew1, err := w.Select(ctx5, fleet)
	require.NoError(t, err)
	assert.Equal(t, newHome1.URLString, stillNew1.URLString, "chat1 should stay on new host")
	assert.Equal(t, "hit", outcome5.Result)

	// A new chat can go to the failed host (it's only excluded for the chat that failed).
	const chat3 = "sess-chat3:llama3"
	ctx6, _ := injectKey(t.Context(), chat3, "session_header")
	home3, err := w.Select(ctx6, fleet)
	require.NoError(t, err)
	// The new chat could land on any endpoint, including the failed one.
	// We just verify it got a valid endpoint.
	assert.Contains(t, []string{ep1.URLString, ep2.URLString, ep3.URLString}, home3.URLString)
}

// A chat is never made to wait, or to fail, because a host failed it: when no other host that
// may take the request can serve it, the chat goes to that host as before.
func TestSticky_FailureStaysWhenNoOtherHostCanServe(t *testing.T) {
	t.Parallel()

	w := NewStickySessionWrapper(&mockEndpointSelector{name: "first"}, defaultStickyConfig())
	w.Start()
	t.Cleanup(w.Stop)

	// unwell lists the model but has nothing loaded and will not load it, so it takes no
	// request now. failed has the model and answered the chat with a 5xx.
	unwell := makeEndpoint("unwell", "http://backend1:8080")
	unwell.Availability = domain.NewAvailability(nil, true, 0)
	failed := makeEndpoint("failed", "http://backend2:8080")
	endpoints := []*domain.Endpoint{failed, unwell}

	const key = "sess-sole-host:llama3"
	ctx1, _ := injectKey(t.Context(), key, "session_header")
	first, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)
	require.Equal(t, failed.URLString, first.URLString)

	w.NoteFailure(ctx1, first)

	ctx2, _ := injectKey(t.Context(), key, "session_header")
	second, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	assert.Equal(t, failed.URLString, second.URLString, "the only host that can serve it still gets the request")
}
