package middleware

import (
	"net/http"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// MarkViaOlla records that a request came through another Olla, before any handler
// chooses endpoints for it, and whether it may wait here,
// and how long a request its host has to take.
func MarkViaOlla(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if domain.ForwardedByOlla(r.Header) {
			ctx := domain.WithViaOlla(r.Context())
			if wait, ok := domain.ParsePeerWait(r.Header.Get(constants.HeaderXOllaPeerWait)); ok {
				ctx = domain.WithPeerWait(ctx, wait)
			}
			if tokens := domain.ParseNeededContext(r.Header.Get(constants.HeaderXOllaMinContext)); tokens > 0 {
				ctx = domain.WithNeededContext(ctx, tokens)
			}
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}
