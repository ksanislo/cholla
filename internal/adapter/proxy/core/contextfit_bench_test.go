package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// BenchmarkRememberingThePrompt covers what a request pays for the number of its next turn
// where the fit of a context did not have to read the body: the count is taken after the
// answer, and this is that count, for a conversation the sessions keep and for one they do not.
func BenchmarkRememberingThePrompt(b *testing.B) {
	for _, size := range []struct {
		name string
		text int
	}{{"2KB", 100}, {"700KB", 63000}} {
		for _, kept := range []bool{true, false} {
			name := size.name + "/unkept"
			if kept {
				name = size.name + "/kept"
			}
			b.Run(name, func(b *testing.B) {
				body := []byte(`{"model":"m","messages":[{"role":"user","content":"` +
					strings.Repeat("some words ", size.text) + `"}],"max_tokens":65536}`)
				// Hosts with room to spare, so that the fit leaves the body alone.
				endpoints := []*domain.Endpoint{
					{Name: "host", URLString: "http://host", ContextSize: 4 << 20},
					{Name: "other", URLString: "http://other", ContextSize: 8 << 20},
				}
				h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
				memory := &remembering{unpinned: !kept}
				progress := domain.NewRequestProgress(domain.RequestAbout{Model: "m"})
				progress.NoteAnswer(domain.AnswerFacts{Prompt: domain.Known(int64(len(body)) / 4)})
				ctx := constants.WithStickyAffinity(b.Context(), domain.StickyAffinity{
					Key: "conv:0123456789abcdef", Source: "conversation", Lookup: []string{"conv:0123456789abcdef"},
				})
				ctx = domain.WithChatMemory(ctx, memory)
				ctx = domain.WithRequestProgress(ctx, progress)
				b.ReportMetric(float64(len(body))/1024, "KB")
				b.ReportMetric(float64(len(body)), "B")
				b.ResetTimer()
				for range b.N {
					var counted textSize
					r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					if got := h.fittingInto(ctx, endpoints, "m", r, body, &counted); len(got) == 0 {
						b.Fatal("nothing left")
					}
					h.rememberPrompt(ctx, r, "m", body, counted)
				}
			})
		}
	}
}

// BenchmarkFitting covers the two sizes that matter for judging a context: a long chat, where
// the body is read properly, and a short request, where nothing of that is worth doing.
func BenchmarkFitting(b *testing.B) {
	for _, size := range []struct {
		name string
		kind string
		text int
	}{{"2KB", "small", 100}, {"700KB", "long", 63000}} {
		b.Run(size.name, func(b *testing.B) {
			body := []byte(`{"model":"m","messages":[{"role":"user","content":"` +
				strings.Repeat("some words ", size.text) + `"}],"max_tokens":65536}`)
			host := &domain.Endpoint{Name: "host", URLString: "http://host", ContextSize: 294912}
			host.Availability = domain.NewAvailability(nil, false, 0)
			host.Availability.SetBackend(domain.BackendState{At: time.Now(), Traits: map[string]domain.ModelTraits{
				"m": {BytesPerToken: 3.3},
			}})
			endpoints := []*domain.Endpoint{host, {Name: "other", URLString: "http://other", ContextSize: 1048576}}
			h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
			b.ReportMetric(float64(len(body))/1024, "KB")
			b.ReportMetric(float64(len(body)), "B")
			b.ResetTimer()
			for range b.N {
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				if got := h.fitting(b.Context(), endpoints, "m", r, body); len(got) == 0 {
					b.Fatal("nothing left")
				}
			}
		})
	}
}
