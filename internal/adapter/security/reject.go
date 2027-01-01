package security

import (
	"io"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// maxDrainedBody and maxDrainTime bound what is read of a refused request, so that nobody can
// keep a connection busy with it. The body may be larger than any allowed one.
const maxDrainedBody = 256 << 20

var maxDrainTime = 10 * time.Second // a variable for the tests

// RejectFunc writes a security rejection for routes whose clients expect a specific
// error format: that of the API in the path, or a translator's own.
// Headers such as Retry-After are already set on w when it is called.
type RejectFunc func(w http.ResponseWriter, r *http.Request, status int, message string)

// MarkUnserved tells a calling Olla that no host here was given the request. A mark that
// says more stays.
func MarkUnserved(w http.ResponseWriter, r *http.Request) {
	if domain.IsViaOlla(r.Context()) && w.Header().Get(constants.HeaderXOllaUnserved) == "" {
		w.Header().Set(constants.HeaderXOllaUnserved, "true")
	}
}

// DrainForOlla reads the body of a refused request, so that a calling Olla can read the
// refusal: answering a body that is still arriving can end in a reset. It is only for routes
// to models, and after the key was accepted if one is needed: nobody else sends an Olla's
// requests, but anybody can say so.
func DrainForOlla(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.ContentLength > maxDrainedBody || !domain.IsViaOlla(r.Context()) {
		return
	}
	// Without a deadline a client could send a byte now and then. The server sets a new one
	// for the next request on the connection.
	if http.NewResponseController(w).SetReadDeadline(time.Now().Add(maxDrainTime)) != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxDrainedBody))
}

// writeReject sends a rejection through reject, or as plain text when reject is nil. No host
// has seen the request, so a calling Olla may try elsewhere or go on waiting itself.
func writeReject(w http.ResponseWriter, r *http.Request, reject RejectFunc, status int, message string) {
	MarkUnserved(w, r)
	DrainForOlla(w, r)
	answerReject(w, r, reject, status, message)
}

// answerReject is writeReject without a look at the caller.
func answerReject(w http.ResponseWriter, r *http.Request, reject RejectFunc, status int, message string) {
	if reject == nil {
		http.Error(w, message, status)
		return
	}
	reject(w, r, status, message)
}
