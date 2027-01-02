package balancer

import (
	"context"
	"testing"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// chatAffinity is the affinity of a conversation recognised by its history.
func chatAffinity(key string) domain.StickyAffinity {
	return domain.StickyAffinity{Key: key, Source: StickySourceConversation, Tags: []string{domain.ChatTag(key)}, Lookup: []string{key}}
}

func withChat(ctx context.Context, key, client string) context.Context {
	affinity := chatAffinity(key)
	ctx = constants.WithStickyAffinity(ctx, affinity)
	if client != "" {
		ctx = domain.WithClient(ctx, &domain.Client{Name: client})
	}
	return ctx
}

// TestChatMemory tests that what a host said of a conversation's prompt is kept with its pin,
// and only for that conversation.
func TestChatMemory(t *testing.T) {
	t.Parallel()
	w := makeWrapper(t, config.StickySessionConfig{Enabled: true, IdleTTLSeconds: 60, MaxSessions: 100,
		KeySources: []string{StickySourceConversation}})
	host := makeEndpoint("a", "http://a")
	ctx := withChat(t.Context(), "conv:one", "alice")
	_, err := w.Select(ctx, []*domain.Endpoint{host})
	require.NoError(t, err)

	nothing, ok := w.PromptOf(ctx, "m")
	assert.False(t, ok, "a conversation that has not answered yet has no number")
	assert.Equal(t, domain.ChatPrompt{}, nothing)

	w.NotePrompt(ctx, domain.ChatPrompt{Bytes: 1000, Tokens: 250, Model: "m"})
	said, ok := w.PromptOf(ctx, "m")
	assert.True(t, ok)
	assert.Equal(t, domain.ChatPrompt{Bytes: 1000, Tokens: 250, Model: "m", Client: "alice"}, said)

	_, ok = w.PromptOf(ctx, "other")
	assert.False(t, ok, "another model has no number of its own to borrow")

	other := withChat(t.Context(), "conv:two", "bob")
	_, ok = w.PromptOf(other, "m")
	assert.False(t, ok, "another conversation has no number")

	// The same key under another client is another conversation: a session ID is only a
	// name the client chose.
	impostor := withChat(t.Context(), "conv:one", "bob")
	_, ok = w.PromptOf(impostor, "m")
	assert.False(t, ok, "another client's chat does not take this one's number")
	said, ok = w.PromptOf(ctx, "m")
	assert.True(t, ok, "and the first is left as it was")
	assert.Equal(t, int64(250), said.Tokens)

	w.ForgetPrompt(ctx)
	_, ok = w.PromptOf(ctx, "m")
	assert.False(t, ok, "a host that refused the request as too long says the number is of no use")
	_, ok = w.PromptOf(other, "m")
	assert.False(t, ok)
}

// TestChatMemoryFollowsThePin tests that the number goes on with the conversation from turn
// to turn, and no longer than its pin does.
func TestChatMemoryFollowsThePin(t *testing.T) {
	t.Parallel()
	cfg := config.StickySessionConfig{Enabled: true, IdleTTLSeconds: 1, MaxSessions: 100,
		KeySources: []string{StickySourceConversation}}
	w := makeWrapper(t, cfg)
	host := makeEndpoint("a", "http://a")
	ctx := withChat(t.Context(), "conv:one", "alice")
	_, err := w.Select(ctx, []*domain.Endpoint{host})
	require.NoError(t, err)
	w.NotePrompt(ctx, domain.ChatPrompt{Bytes: 1000, Tokens: 250, Model: "m"})

	// The next turn has a key of its own, found by the one it looks up.
	next := constants.WithStickyAffinity(ctx, domain.StickyAffinity{
		Key: "conv:two", Source: StickySourceConversation, Lookup: []string{"conv:two", "conv:one"},
	})
	said, ok := w.PromptOf(next, "m")
	require.True(t, ok)
	assert.Equal(t, int64(250), said.Tokens)

	// A turn that goes through the balancer keeps the number for the turn after it.
	_, err = w.Select(next, []*domain.Endpoint{host})
	require.NoError(t, err)
	after := constants.WithStickyAffinity(ctx, domain.StickyAffinity{
		Key: "conv:three", Source: StickySourceConversation, Lookup: []string{"conv:three", "conv:two"},
	})
	said, ok = w.PromptOf(after, "m")
	assert.True(t, ok, "the number goes on with the conversation")
	assert.Equal(t, int64(250), said.Tokens)

	// Nothing is written for a conversation that has no pin: a number outlives nothing.
	fresh := withChat(t.Context(), "conv:new", "alice")
	w.NotePrompt(fresh, domain.ChatPrompt{Bytes: 1000, Tokens: 250, Model: "m"})
	_, ok = w.PromptOf(fresh, "m")
	assert.False(t, ok)

	time.Sleep(1100 * time.Millisecond) // past the idle TTL of the pin
	_, ok = w.PromptOf(after, "m")
	assert.False(t, ok, "a conversation that is forgotten has no number left")
}

// TestChatMemoryIsNotWrittenOverARepin tests that a number is not written back over a pin
// that another turn of the same conversation has moved while it was being written.
func TestChatMemoryIsNotWrittenOverARepin(t *testing.T) {
	t.Parallel()
	w := makeWrapper(t, config.StickySessionConfig{Enabled: true, IdleTTLSeconds: 60, MaxSessions: 100,
		KeySources: []string{StickySourceConversation}})
	here, elsewhere := makeEndpoint("a", "http://a"), makeEndpoint("b", "http://b")
	ctx := withChat(t.Context(), "conv:one", "alice")
	_, err := w.Select(ctx, []*domain.Endpoint{here})
	require.NoError(t, err)
	w.NotePrompt(ctx, domain.ChatPrompt{Bytes: 1000, Tokens: 250, Model: "m"})

	// The other turn is answered elsewhere between the read and the write of this number.
	w.changePrompt("conv:one", func(to *pin) {
		w.store.Set("conv:one", pin{url: elsewhere.URLString, length: promptLength{tokens: 250, counted: true}}, ttlcache.DefaultTTL)
		to.prompt = domain.ChatPrompt{Bytes: 2000, Tokens: 500, Model: "m"}
	})

	item := w.store.Get("conv:one")
	require.NotNil(t, item)
	got := item.Value()
	assert.Equal(t, elsewhere.URLString, got.url, "the repin stands")
	assert.Equal(t, domain.ChatPrompt{}, got.prompt, "and the older number does not go back over it")

	// A number written after the repin still lands.
	w.NotePrompt(ctx, domain.ChatPrompt{Bytes: 3000, Tokens: 750, Model: "m"})
	item = w.store.Get("conv:one")
	require.NotNil(t, item)
	assert.Equal(t, elsewhere.URLString, item.Value().url)
	assert.Equal(t, int64(750), item.Value().prompt.Tokens)
}

// TestAdmissionChatMemory tests that the queue, which stands in front of the balancer, passes
// the memory on, and has none of its own without sticky sessions.
func TestAdmissionChatMemory(t *testing.T) {
	t.Parallel()
	w := makeWrapper(t, config.StickySessionConfig{Enabled: true, IdleTTLSeconds: 60, MaxSessions: 100,
		KeySources: []string{StickySourceConversation}})
	host := makeEndpoint("a", "http://a")
	ctx := withChat(t.Context(), "conv:one", "")
	_, err := w.Select(ctx, []*domain.Endpoint{host})
	require.NoError(t, err)
	w.NotePrompt(ctx, domain.ChatPrompt{Bytes: 1000, Tokens: 250, Model: "m"})

	a := &Admission{sticky: w}
	said, ok := a.PromptOf(ctx, "m")
	assert.True(t, ok)
	assert.Equal(t, int64(250), said.Tokens)
	a.NotePrompt(ctx, domain.ChatPrompt{Bytes: 2000, Tokens: 500, Model: "m"})
	said, ok = a.PromptOf(ctx, "m")
	require.True(t, ok)
	assert.Equal(t, int64(500), said.Tokens)
	a.ForgetPrompt(ctx)
	_, ok = a.PromptOf(ctx, "m")
	assert.False(t, ok)

	bare := &Admission{}
	_, ok = bare.PromptOf(ctx, "m")
	assert.False(t, ok, "without sticky sessions there is nothing to remember")
	bare.NotePrompt(ctx, domain.ChatPrompt{Bytes: 1, Tokens: 1, Model: "m"})
	bare.ForgetPrompt(ctx)
}
