package middleware

import (
	"net/http"

	"github.com/thushan/olla/internal/core/domain"
)

// MarkViaOlla records that a request came through another Olla, before any handler
// chooses endpoints for it.
func MarkViaOlla(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if domain.ForwardedByOlla(r.Header) {
			r = r.WithContext(domain.WithViaOlla(r.Context()))
		}
		next.ServeHTTP(w, r)
	})
}
