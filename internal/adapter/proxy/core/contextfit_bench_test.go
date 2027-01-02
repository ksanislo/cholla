package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/domain"
)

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
