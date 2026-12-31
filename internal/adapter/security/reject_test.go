package security

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// Another Olla passes an unmarked refusal on to its client, although no host saw the request.
func TestReject_TellsAnotherOlla(t *testing.T) {
	log := logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler))
	cfg := &config.Config{}
	cfg.Server.RateLimits = config.ServerRateLimits{PerIPRequestsPerMinute: 1, BurstSize: 1}
	cfg.Server.RequestLimits = config.ServerRequestLimits{MaxBodySize: 1000}
	for _, via := range []bool{true, false} {
		_, adapters := NewSecurityServices(cfg, stats.NewCollector(log), log)
		t.Cleanup(adapters.Stop)
		served := 0
		h := adapters.CreateChainMiddleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served++ }))
		send := func(ip string, size int) (*httptest.ResponseRecorder, int) {
			body := strings.NewReader(strings.Repeat("x", size))
			r := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", io.NopCloser(body))
			r.RemoteAddr, r.ContentLength = ip+":1", int64(size)
			if via {
				r = r.WithContext(domain.WithViaOlla(r.Context()))
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w, body.Len()
		}
		w, _ := send("192.0.2.1", 900)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, w.Header().Get(constants.HeaderXOllaUnserved))

		limited, unread := send("192.0.2.1", 900)
		require.Equal(t, http.StatusTooManyRequests, limited.Code)
		large, _ := send("192.0.2.2", 1001)
		require.Equal(t, http.StatusRequestEntityTooLarge, large.Code)
		for _, w := range []*httptest.ResponseRecorder{limited, large} {
			assert.Equal(t, via, w.Header().Get(constants.HeaderXOllaUnserved) == "true")
		}
		assert.Equal(t, via, unread == 0, "an unread body can end in a reset instead of the answer")
		assert.Equal(t, 1, served)
	}
}
