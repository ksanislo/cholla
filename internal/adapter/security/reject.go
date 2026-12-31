package security

import (
	"io"
	"net/http"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// maxDrainedBody bounds what is read of a refused request without a body limit.
const maxDrainedBody = 32 << 20

// RejectFunc writes a security rejection for routes whose clients expect a specific
// error format (the translator routes answer in the translator's own error schema).
// Headers such as Retry-After are already set on w when it is called.
type RejectFunc func(w http.ResponseWriter, status int, message string)

// MarkUnserved tells a calling Olla that no host here was given the request.
func MarkUnserved(w http.ResponseWriter, r *http.Request) {
	if domain.IsViaOlla(r.Context()) {
		w.Header().Set(constants.HeaderXOllaUnserved, "true")
	}
}

// DrainForOlla reads the body of a refused request, up to limit bytes, so that a calling
// Olla can read the refusal: answering a body that is still arriving can end in a reset.
func DrainForOlla(r *http.Request, limit int64) {
	if r.Body == nil || !domain.IsViaOlla(r.Context()) {
		return
	}
	if limit <= 0 {
		limit = maxDrainedBody
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, limit))
}

// writeReject sends a rejection through reject, or as plain text when reject is nil. No host
// has seen the request, so a calling Olla may try elsewhere or go on waiting itself.
func writeReject(w http.ResponseWriter, r *http.Request, reject RejectFunc, status int, message string) {
	MarkUnserved(w, r)
	if reject == nil {
		http.Error(w, message, status)
		return
	}
	reject(w, status, message)
}
