package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/app/middleware"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

// failureMessage is all a client learns about a failure inside Olla. Errors name hosts and
// addresses, which are for the operator; the request ID finds them in the log.
func failureMessage(requestID string, err error) string {
	message := "the request could not be completed"
	if errors.Is(err, core.ErrLostAtPeer) {
		message = core.ErrLostAtPeer.Error() // so that the client can decide whether to send it again
	}
	return fmt.Sprintf("%s (request ID %s)", message, requestID)
}

// maxEchoedName bounds what an error repeats of a name that the client chose.
const maxEchoedName = 200

// unroutableError is what a client reads when no endpoint can take its request for reason, and
// the code for it. The reason alone is a word for the log.
func (pr *proxyRequest) unroutableError(status int, reason string) (code, message string) {
	model := pr.model
	if len(model) > maxEchoedName {
		model = strings.ToValidUTF8(model[:maxEchoedName], "") + "..."
	}
	switch {
	case model == "":
		return reason, "no endpoint can answer this request at the moment"
	case status == http.StatusServiceUnavailable && strings.HasPrefix(reason, constants.RoutingReasonModelUnavailable):
		return reason, fmt.Sprintf("no endpoint that has model '%s' can answer at the moment, its host may be off", model)
	case status != http.StatusNotFound:
		return reason, fmt.Sprintf("no endpoint can answer for model '%s' at the moment", model)
	case pr.notForTask:
		return constants.RoutingReasonModelNotFound, fmt.Sprintf("model '%s' not found, and only chats and completions may name any model", model)
	default:
		return constants.RoutingReasonModelNotFound, fmt.Sprintf("model '%s' not found", model)
	}
}

// writeServerError answers 500. detail goes to the log only.
func (a *Application) writeServerError(w http.ResponseWriter, r *http.Request, detail string) {
	name := ""
	if client := domain.ClientFrom(r.Context()); client != nil {
		name = client.Name
	}
	id := middleware.GetRequestID(r.Context())
	if id == "" {
		id = util.GenerateRequestID()
	}
	a.logger.Error("Request failed", "request_id", id, "client", name, "path", r.URL.Path, "error", detail)
	w.Header().Set(constants.HeaderXOllaRequestID, id)
	writeAPIError(w, nativePath(r.URL.Path), http.StatusInternalServerError, "", failureMessage(id, nil))
}

// writeProxyFailure is the answer to a proxy request that failed inside Olla.
func (a *Application) writeProxyFailure(w http.ResponseWriter, pr *proxyRequest, status int, err error) {
	w.Header().Set(constants.HeaderXOllaRequestID, pr.stats.RequestID)
	writeAPIError(w, pr.targetPath, status, "", failureMessage(pr.stats.RequestID, err))
}

// writeRefusal passes on what an endpoint answered when nothing else could serve the
// request: it says more than a general failure, such as when to try again after a 429.
func writeRefusal(w http.ResponseWriter, refusal *core.RefusalError) {
	copyRetryAfter(w, refusal)
	if refusal.FromHost() {
		// Olla's own host: its answer is relayed in full, as if it had been the first tried.
		for name, values := range refusal.Header {
			if name != "Content-Length" && name != "Transfer-Encoding" && name != "Connection" {
				w.Header()[name] = values
			}
		}
		w.Header().Set(constants.HeaderXOllaEndpoint, refusal.Endpoint)
	}
	if contentType := refusal.Header.Get(constants.HeaderContentType); contentType != "" {
		w.Header().Set(constants.HeaderContentType, contentType)
	}
	w.WriteHeader(refusal.Status)
	// The status is already sent; a failed write means the client has gone.
	_, _ = w.Write(refusal.Body)
}

func copyRetryAfter(w http.ResponseWriter, refusal *core.RefusalError) {
	if after := refusal.Header.Get("Retry-After"); after != "" {
		w.Header().Set("Retry-After", after)
	}
}

// pausedError is the answer when only paused endpoints could have served a request.
const pausedError = "every endpoint for this request is paused, try again later"

// noModelNamed is the answer to a chat without a model where several could answer it.
const noModelNamed = "the request names no model, and there are several to choose from"

// newHostError is the answer when a model may be on an endpoint that was added just now, or that has
// not answered since Olla started.
const newHostError = "an endpoint that may have this model has not been asked yet, try again shortly"

func (pr *proxyRequest) pausedText() string { return cmp.Or(pr.pausedWhy, pausedError) }

// setPausedRetryAfter says when to try again. Nobody knows, so it is just a polite pace.
func setPausedRetryAfter(w http.ResponseWriter) { setRetryAfter(w, domain.PausedRetryAfter) }

func setRetryAfter(w http.ResponseWriter, after time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(after/time.Second)))
}

// startRetryAfter is for a request that came while hosts were still being asked for the first
// time, which most answer within seconds.
const startRetryAfter = 5 * time.Second

// setUnavailableRetryAfter does it for a request that no host can take at the moment.
func (a *Application) setUnavailableRetryAfter(ctx context.Context, w http.ResponseWriter) {
	if a.firstLooksPending(ctx) > 0 {
		setRetryAfter(w, startRetryAfter)
		return
	}
	setPausedRetryAfter(w)
}

// refusalMessage takes the text out of a peer's answer, for a client that needs it in
// another API's format.
func refusalMessage(refusal *core.RefusalError) string {
	if field := gjson.GetBytes(refusal.Body, "error.message"); field.Type == gjson.String && field.Str != "" {
		return field.Str
	}
	var ollama struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(refusal.Body, &ollama) == nil && ollama.Error != "" {
		return ollama.Error
	}
	text := strings.TrimSpace(string(refusal.Body))
	if text == "" || len(text) > 200 || strings.ContainsAny(text, "{<") {
		return strings.ToLower(http.StatusText(refusal.Status))
	}
	return text
}

// nativePath drops Olla's own prefix, which leaves the path that shows the API in use.
func nativePath(path string) string {
	if rest, ok := strings.CutPrefix(path, constants.DefaultOllaProxyPathPrefix); ok {
		if _, native, found := strings.Cut(rest, "/"); found {
			return "/" + native
		}
	}
	return path
}

// rejectInFormatOfAPI writes what the limits of the server refuse on the proxy routes.
func rejectInFormatOfAPI(w http.ResponseWriter, r *http.Request, status int, message string) {
	writeAPIError(w, nativePath(r.URL.Path), status, "", message)
}
