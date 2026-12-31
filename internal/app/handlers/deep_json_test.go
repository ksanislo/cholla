package handlers

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/util"
)

// deepLevels is more than Go's stack can take in a recursion, and within the limit of the
// Anthropic routes.
const deepLevels = 10_000_000

func TestDeepJSON_IsRefused(t *testing.T) {
	t.Parallel()
	limit := 5
	f, h := newClientFleet(t, true, func(cfg *config.Config) {
		cfg.Proxy.StickySessions.Enabled = true
		cfg.Proxy.StickySessions.KeySources = []string{"conversation"}
		cfg.Clients[0].MaxRank = &limit
	})
	deep := strings.Repeat("[", deepLevels) // never closed, which a recursion finds out too late
	for _, path := range []string{
		"/olla/proxy/v1/chat/completions", "/olla/proxy/v1/embeddings", "/olla/ollama/api/chat", "/olla/vllm/v1/chat/completions",
		"/olla/anthropic/v1/messages", countPath,
	} {
		h := h
		if path == countPath {
			trans, err := anthropic.NewTranslator(f.styledLogger, config.AnthropicTranslatorConfig{})
			require.NoError(t, err)
			h = f.app.tokenCountHandler(trans)
		}
		w := sendAs(h, "POST", path, aliceKey, `{"model":"mistral-small3.2","max_tokens":9,"messages":[{"role":"user","content":"hi"}],"x":`+deep)
		assert.Equal(t, http.StatusBadRequest, w.Code, path)
		assert.Contains(t, w.Body.String(), util.ErrJSONTooDeep.Error(), path)
	}
	w := sendAs(h, "POST", "/olla/proxy/v1/chat/completions", aliceKey, `{"model":"mistral-small3.2","messages":[{"role":"user","content":"`+strings.Repeat("[", 5000)+`"}]}`)
	assert.Equal(t, http.StatusOK, w.Code, "brackets in a text are no levels")
}

// The quote that a number swallows hides the brackets from a check that follows the strings,
// so the search has to count for itself. An image below that is not missed, but a text about
// one does not count.
func TestHasImage_StopsGoingDown(t *testing.T) {
	t.Parallel()
	image := `{"type":"image"}`
	assert.True(t, hasImage([]byte(`{"messages":[{"content":[`+image+`]}]}`)))
	for _, levels := range []int{15, 16, 511} {
		open, shut := strings.Repeat("[", levels), strings.Repeat("]", levels)
		assert.True(t, hasImage([]byte(`{"messages":[`+open+image+shut+`]}`)), levels)
		assert.True(t, hasImage([]byte(`{"messages":[`+open+`{"images":["x"]}`+shut+`]}`)), levels)
		assert.False(t, hasImage([]byte(`{"messages":[`+open+`"an \"image\" of image"`+shut+`]}`)), levels)
	}
	assert.True(t, hasImage([]byte(`{"messages":[1",`+strings.Repeat("[", deepLevels)+image)))
	assert.True(t, hasImage([]byte(`{"messages":[`+strings.Repeat("[", 17)+`{"type":"x","k":"image"}`+strings.Repeat("]", 17)+`]}`)),
		"below the last level the word is enough")
}
