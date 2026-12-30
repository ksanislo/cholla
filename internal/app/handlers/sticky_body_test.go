package handlers

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
)

func conversationApp() *Application {
	return &Application{Config: &config.Config{Proxy: config.ProxyConfig{StickySessions: config.StickySessionConfig{
		Enabled:    true,
		KeySources: []string{balancer.StickySourceConversation},
	}}}}
}

func TestInjectStickyKey_ConversationReadsAndRestoresWholeBody(t *testing.T) {
	// messages sit far beyond the prefix the other sources read
	body := `{"pad":"` + strings.Repeat("x", 100_000) + `","messages":[{"role":"user","content":"a"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

	ctx, r, _ := conversationApp().injectStickyKey(r.Context(), r, "m")
	affinity := constants.GetStickyAffinity(ctx)
	assert.Equal(t, balancer.StickySourceConversation, affinity.Source)
	assert.NotEmpty(t, affinity.Key)

	got, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
}

func TestInjectStickyKey_ConversationKeepsReadError(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.ContentLength = -1
	r.Body = http.MaxBytesReader(httptest.NewRecorder(), io.NopCloser(strings.NewReader(`{"messages":[]}`)), 5)

	ctx, r, _ := conversationApp().injectStickyKey(r.Context(), r, "m")
	assert.Empty(t, constants.GetStickyKey(ctx))

	got, err := io.ReadAll(r.Body)
	_, tooLarge := errors.AsType[*http.MaxBytesError](err)
	assert.True(t, tooLarge, "the size error must reach the proxy path, got %v", err)
	assert.Equal(t, `{"mes`, string(got))
}
