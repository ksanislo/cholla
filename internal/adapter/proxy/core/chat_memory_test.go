package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// remembering is a ChatMemory that holds one conversation's last answer.
type remembering struct {
	prompt    domain.ChatPrompt
	known     bool
	forgotten bool
	notes     int
}

func (m *remembering) PromptOf(_ context.Context, _ string) (domain.ChatPrompt, bool) {
	if !m.known {
		return domain.ChatPrompt{}, false
	}
	return m.prompt, true
}

func (m *remembering) NotePrompt(_ context.Context, prompt domain.ChatPrompt) {
	m.prompt, m.known, m.notes = prompt, true, m.notes+1
}

func (m *remembering) ForgetPrompt(context.Context) {
	m.prompt, m.known, m.forgotten = domain.ChatPrompt{}, false, true
}

const (
	longChatReported    int64 = 172015 // what the host's answer of the turn before said
	longChatWords             = 62314  // repetitions of "some words ", 11 bytes each
	longChatAnswer            = 65536  // what this turn's answer may have
	longChatHostContext       = 294912 // the host's own
)

// chatBody is a chat of words repetitions of "some words " and whatever else the turn adds.
func chatBody(words int, tail string) string {
	return `{"model":"m","max_tokens":65536,"messages":[{"role":"user","content":"` +
		strings.Repeat("some words ", words) + `"` + tail + `]}`
}

func longChatHost() *domain.Endpoint {
	host := &domain.Endpoint{Name: "host", URLString: "http://host", ContextSize: longChatHostContext}
	host.Availability = domain.NewAvailability(nil, false, 0)
	host.Availability.SetBackend(domain.BackendState{
		At: time.Now(),
		// A median of 3.3, which the careful share takes down to 2.97.
		Traits: map[string]domain.ModelTraits{"m": {BytesPerToken: 3.3}},
	})
	return host
}

func chatCtx(t *testing.T, memory domain.ChatMemory) context.Context {
	ctx := constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{
		Key: "conv:0123456789abcdef", Source: "conversation", Lookup: []string{"conv:0123456789abcdef"},
	})
	if memory != nil {
		ctx = domain.WithChatMemory(ctx, memory)
	}
	return ctx
}

// TestExecuteWithRetry_KeepsALongChatOnTheHostThatAlreadyReadIt is the case from the report:
// the host had answered a 172,015 token turn a moment ago, and this one, a little longer, was
// taken by the estimate for 296,350 tokens, above its 294,912, so the chat was sent away from
// its own empty host and read again elsewhere from the beginning.
func TestExecuteWithRetry_KeepsALongChatOnTheHostThatAlreadyReadIt(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	earlier := chatBody(longChatWords, "}")
	memory := &remembering{known: true, prompt: domain.ChatPrompt{
		Bytes: h.measureText([]byte(earlier)).bytes, Tokens: longChatReported, Model: "m",
	}}
	endpoints := []*domain.Endpoint{longChatHost(), {Name: "other", URLString: "http://other", ContextSize: 1048576}}
	asked := ""
	err := h.ExecuteWithRetry(chatCtx(t, memory), httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(chatBody(longChatWords, `},{"role":"assistant","content":"sure"},{"role":"user","content":"and on"}`))),
		endpoints, &firstSelector{}, &ports.RequestStats{Model: "m"},
		func(_ context.Context, _ http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
			asked = e.Name
			return nil
		})
	if err != nil {
		t.Fatalf("%v", err)
	}
	if asked != "host" {
		t.Errorf("the chat went to %q, want the host that already read it", asked)
	}
}
