package balancer

import (
	"context"
	"testing"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// firstFit is a wrapper whose inner selector takes the first endpoint it is given, so that a
// test says where a chat goes without depending on how a balancer breaks a tie.
func firstFit(t *testing.T) *StickySessionWrapper {
	t.Helper()
	w := NewStickySessionWrapper(&mockEndpointSelector{name: "first"}, defaultStickyConfig())
	w.Start()
	t.Cleanup(w.Stop)
	return w
}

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

// Two chats at the same host do not affect each other: only the one that was failed leaves it.
func TestSticky_FailureClientIsolation(t *testing.T) {
	t.Parallel()

	w := firstFit(t)
	ep1 := makeEndpoint("ep1", "http://backend1:8080")
	ep2 := makeEndpoint("ep2", "http://backend2:8080")
	endpoints := []*domain.Endpoint{ep1, ep2}

	const (
		key1 = "sess-client1:llama3"
		key2 = "sess-client2:llama3"
	)

	// Both chats are at the same host, which fails the first of them.
	ctx1, _ := injectKey(t.Context(), key1, "session_header")
	first1, err := w.Select(ctx1, endpoints)
	require.NoError(t, err)
	ctx2, _ := injectKey(t.Context(), key2, "session_header")
	first2, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	require.Equal(t, first1.URLString, first2.URLString, "the test needs both chats at one host")

	w.NoteFailure(ctx1, first1)

	ctx2b, outcome2 := injectKey(t.Context(), key2, "session_header")
	second2, err := w.Select(ctx2b, endpoints)
	require.NoError(t, err)
	assert.Equal(t, first2.URLString, second2.URLString, "the other chat is unaffected")
	assert.Equal(t, "hit", outcome2.Result)

	ctx3, outcome3 := injectKey(t.Context(), key1, "session_header")
	third1, err := w.Select(ctx3, endpoints)
	require.NoError(t, err)
	assert.Equal(t, ep2.URLString, third1.URLString, "the failed chat moves away")
	assert.Equal(t, "repin", outcome3.Result)
}

// A chat is kept away from the host that failed it for the cooldown, and may go back once that
// has passed.
func TestSticky_FailureCooldown(t *testing.T) {
	t.Parallel()

	w := firstFit(t)
	failed := makeEndpoint("failed", "http://backend1:8080")
	other := makeEndpoint("other", "http://backend2:8080")
	endpoints := []*domain.Endpoint{failed, other}

	const fresh = "sess-fresh:llama3"
	ctx, _ := injectKey(t.Context(), fresh, "session_header")
	chosen, err := w.Select(ctx, endpoints)
	require.NoError(t, err)
	require.Equal(t, failed.URLString, chosen.URLString)

	w.NoteFailure(ctx, chosen)
	ctxFresh, _ := injectKey(t.Context(), fresh, "session_header")
	next, err := w.Select(ctxFresh, endpoints)
	require.NoError(t, err)
	assert.Equal(t, other.URLString, next.URLString, "a failure that just happened moves the chat")

	const stale = "sess-stale:llama3"
	ctx2, _ := injectKey(t.Context(), stale, "session_header")
	back, err := w.Select(ctx2, endpoints)
	require.NoError(t, err)
	require.Equal(t, failed.URLString, back.URLString)
	affinity := domain.StickyAffinity{Key: stale, Source: "session_header"}
	item := w.findPin(affinity)
	require.NotNil(t, item)
	p := item.Value()
	p.failed = &chatFailure{url: failed.URLString, at: time.Now().Add(-failureCooldown - time.Minute)}
	w.store.Set(stale, p, ttlcache.DefaultTTL)

	ctxStale, _ := injectKey(t.Context(), stale, "session_header")
	last, err := w.Select(ctxStale, endpoints)
	require.NoError(t, err)
	assert.Equal(t, failed.URLString, last.URLString, "the cooldown is over, so the chat may go back")
}

// One chat leaves the host that failed it while the other chats of the fleet go on where they
// are, and a chat that has not been there is not kept off it.
func TestSticky_FailureLeavesOneChatAndNotTheOthers(t *testing.T) {
	t.Parallel()

	w := firstFit(t)
	fleet := []*domain.Endpoint{
		makeEndpoint("ep1", "http://backend1:8080"),
		makeEndpoint("ep2", "http://backend2:8080"),
		makeEndpoint("ep3", "http://backend3:8080"),
	}

	const chat1, chat2 = "sess-chat1:llama3", "sess-chat2:llama3"

	ctx1, _ := injectKey(t.Context(), chat1, "session_header")
	home1, err := w.Select(ctx1, fleet)
	require.NoError(t, err)
	ctx2, _ := injectKey(t.Context(), chat2, "session_header")
	home2, err := w.Select(ctx2, fleet)
	require.NoError(t, err)
	require.Equal(t, home1.URLString, home2.URLString, "the test needs both chats at one host")

	w.NoteFailure(ctx1, home1)

	ctx3, outcome3 := injectKey(t.Context(), chat1, "session_header")
	newHome1, err := w.Select(ctx3, fleet)
	require.NoError(t, err)
	assert.NotEqual(t, home1.URLString, newHome1.URLString, "chat1 leaves the failed host")
	assert.Equal(t, "repin", outcome3.Result)

	ctx4, outcome4 := injectKey(t.Context(), chat2, "session_header")
	sameHome2, err := w.Select(ctx4, fleet)
	require.NoError(t, err)
	assert.Equal(t, home2.URLString, sameHome2.URLString, "chat2 is unaffected")
	assert.Equal(t, "hit", outcome4.Result)

	ctx5, outcome5 := injectKey(t.Context(), chat1, "session_header")
	stillNew1, err := w.Select(ctx5, fleet)
	require.NoError(t, err)
	assert.Equal(t, newHome1.URLString, stillNew1.URLString, "chat1 stays on its new host")
	assert.Equal(t, "hit", outcome5.Result)
}

// A chat is never made to wait, or to fail, because a host failed it: when no other host that
// may take the request can serve it, the chat goes to that host as before.
func TestSticky_FailureStaysWhenNoOtherHostCanServe(t *testing.T) {
	t.Parallel()

	w := firstFit(t)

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

// Two chats that begin alike share the key of their beginning. A failure of the one is noted
// there without the rest of its pin, so the other still goes where it was answered.
func TestSticky_FailureLeavesTheSharedBeginningWhereItWas(t *testing.T) {
	t.Parallel()

	w := firstFit(t)
	shared := pin{url: "http://backend2:8080", model: "llama3"}
	w.store.Set("beginning", shared, ttlcache.DefaultTTL)
	w.store.Set("chat", pin{url: "http://backend1:8080", model: "llama3"}, ttlcache.DefaultTTL)

	ctx := constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{
		Key: "chat", Source: StickySourceConversation, Lookup: []string{"chat", "beginning", "never seen"},
	})
	w.NoteFailure(ctx, makeEndpoint("ep1", "http://backend1:8080"))

	require.NotNil(t, w.store.Get("chat").Value().failed)
	assert.Equal(t, shared.url, w.store.Get("beginning").Value().url)
	assert.Nil(t, w.store.Get("never seen"), "a note makes no pin where there was none")
}

// A new chat that begins with the words of another is no turn of it, so it goes where the
// selector sends it. Only a failure of the host that it would go to is known from the other.
func TestSticky_ANewChatWithTheSameFirstWords(t *testing.T) {
	t.Parallel()

	w := firstFit(t)
	one, two := makeEndpoint("one", "http://one:8080"), makeEndpoint("two", "http://two:8080")
	first := func() context.Context {
		return constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{
			Key: "hello", Source: StickySourceConversation, Lookup: []string{},
		})
	}
	goesTo := func(hosts ...*domain.Endpoint) string {
		chosen, err := w.Select(first(), hosts)
		require.NoError(t, err)
		return chosen.Name
	}
	require.Equal(t, "two", goesTo(two, one))
	assert.Equal(t, "one", goesTo(one, two), "the selector decides, not where the last one went")

	w.NoteFailure(first(), one)
	assert.Equal(t, "two", goesTo(one, two), "the same question is not sent to the host that failed it")
}
