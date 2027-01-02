package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

var (
	// ErrUnavailable means a host declined a request for now, before starting it.
	ErrUnavailable = errors.New("endpoint is unavailable for now")

	// ErrEndpointsPaused means every endpoint left for a request was paused, by a hold or
	// by the backend itself, so nothing was sent.
	ErrEndpointsPaused = errors.New("every endpoint for this request is paused")
)

const (
	headerRetryAfter = "Retry-After"

	// minUnavailableWait keeps a "Retry-After: 0" from turning the wait into a busy loop.
	minUnavailableWait = 500 * time.Millisecond

	// Saguaro's error for a request that waited as long as its client allowed.
	saguaroWaitExpired     = "wait_expired"
	saguaroWaitExpiredCode = "ERR-10"
	// How it says that the engine crashed while working on a request: with a code, and in
	// older versions only with these words in the message.
	saguaroEngineCrashed     = "engine_crashed"
	saguaroEngineCrashedText = "engine stopped unexpectedly"
)

// ExhaustedError means a request was tried on every endpoint given and may still be given
// to another one.
type ExhaustedError struct{ err error }

func (e *ExhaustedError) Error() string { return e.err.Error() }

func (e *ExhaustedError) Unwrap() error { return e.err }

// Declined returns the refusal when endpoint did not take a request and another may, or nil
// when resp is an answer to pass on. resp.Body stays complete in that case.
//
// Besides a peer's own mark that is a 503 with a Retry-After, the way for a server to say
// "not now". Without the header a 503 may just as well come from a request that failed
// halfway.
func (h *RetryHandler) Declined(resp *http.Response, endpoint *domain.Endpoint) error {
	if IsPeerUnserved(resp, endpoint) {
		return NewPeerRefusal(resp, endpoint)
	}
	// A peer that did not set its mark did send the request to a host.
	if h.policy.Disabled || endpoint.Peer {
		return nil
	}
	if endpoint.IsSaguaro() {
		if refusal, known := h.saguaroRefusal(resp, endpoint); known {
			return refusal
		}
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(headerRetryAfter) == "" {
		return nil
	}

	body, ok := peekError(resp)
	if !ok || !mayRunElsewhere(body) {
		return nil
	}
	return hostRefusal(ErrUnavailable, resp, endpoint, body)
}

// peekError reads the body of an error, which stays there to be passed on. ok is false if
// it is too long to be one.
func peekError(resp *http.Response) (body []byte, ok bool) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody+1))
	// Whoever passes the body on meets the same error.
	resp.Body = &peekedBody{Reader: io.MultiReader(bytes.NewReader(body), resp.Body), Closer: resp.Body}
	return body, err == nil && len(body) <= maxRefusalBody
}

func hostRefusal(cause error, resp *http.Response, endpoint *domain.Endpoint, body []byte) *RefusalError {
	refusal := &RefusalError{Cause: cause, Endpoint: endpoint.Name, Status: resp.StatusCode, Header: http.Header{}, Body: body}
	CopyResponseHeaders(refusal.Header, resp.Header, endpoint)
	return refusal
}

type peekedBody struct {
	io.Reader
	io.Closer
}

// mayRunElsewhere reads a 503's error body for the cases where another host is no answer:
// the client's own time limit has passed, or the request itself may have brought the
// server down, and must not do the same to the next one.
func mayRunElsewhere(body []byte) bool {
	fields := gjson.GetManyBytes(body, "error.code", "error.saguaro_code", "error.message")
	code := fields[0].String()
	return code != saguaroWaitExpired && code != saguaroEngineCrashed &&
		fields[1].String() != saguaroWaitExpiredCode &&
		!strings.Contains(fields[2].String(), saguaroEngineCrashedText)
}

// noteFaultless records in the request's progress that the answer says the host is not at
// fault for this request, so that the chat that sent it stays with it.
func noteFaultless(r *http.Request) {
	if r == nil {
		return
	}
	domain.RequestProgressFrom(r.Context()).NoteFaultless()
}

// noteLoad tells apart a host that is busy from one that turned the request away because it
// is now loading the model asked for, and remembers one that will not load it. It has to come
// before the request's place is free.
func noteLoad(ctx context.Context, endpoint *domain.Endpoint, model string, err error) {
	// 1.4.4 says that it does not have the model while its cards are reserved.
	wontLoad := errors.Is(err, ErrWontSwitch) || errors.Is(err, ErrCardsHeld) || errors.Is(err, ErrNoSuchModel)
	if !errors.Is(err, ErrUnavailable) && !wontLoad {
		return
	}
	if choice := constants.GetModelChoice(ctx); choice != nil {
		if picked, ok := choice.Model(endpoint.URLString); ok {
			model = picked
		}
	} else if target, ok := constants.GetEndpointModel(ctx, endpoint.URLString); ok {
		model = target
	}
	if wontLoad {
		endpoint.Availability.DeclineLoad(model)
		return
	}
	endpoint.Availability.ExpectLoad(model)
}

// acceptingRequests keeps the endpoints that may be given the request now. This is asked
// again before every attempt, because a hold can appear while an earlier one is running.
func acceptingRequests(ctx context.Context, endpoints []*domain.Endpoint, model string) []*domain.Endpoint {
	return domain.AcceptingRequests(endpoints, func(endpoint *domain.Endpoint) []string {
		return wantedModels(ctx, endpoint, model)
	})
}

// wantedModels lists what the request may ask endpoint for.
func wantedModels(ctx context.Context, endpoint *domain.Endpoint, model string) []string {
	if choice := constants.GetModelChoice(ctx); choice != nil {
		if models := choice.Candidates(endpoint.URLString); len(models) > 0 {
			return models
		}
	}
	if target, ok := constants.GetEndpointModel(ctx, endpoint.URLString); ok {
		return []string{target}
	}
	return []string{model}
}

// pickLoaded makes sure that an endpoint which only serves what it has loaded is asked for
// exactly that, when the request leaves a choice of models.
func pickLoaded(ctx context.Context, endpoint *domain.Endpoint) {
	choice := constants.GetModelChoice(ctx)
	if choice == nil || !endpoint.Availability.NeedsLoaded() {
		return
	}
	picked, _ := choice.Model(endpoint.URLString)
	if len(endpoint.Availability.Loaded([]string{picked})) > 0 {
		return
	}
	if loaded := endpoint.Availability.Loaded(choice.Candidates(endpoint.URLString)); len(loaded) > 0 {
		choice.Pick(endpoint.URLString, loaded[0])
	}
}

// declinedEndpoints are those that said "not now", kept for one more try after a wait.
type declinedEndpoints struct {
	deadline  time.Time
	endpoints []*domain.Endpoint
	wait      time.Duration
}

// add ignores a refusal that says nothing about later, such as a peer without a host.
func (d *declinedEndpoints) add(endpoint *domain.Endpoint, err error) {
	refusal, ok := errors.AsType[*RefusalError](err)
	if !ok || !errors.Is(err, ErrUnavailable) {
		return
	}
	wait := max(retryAfter(refusal.Header), minUnavailableWait)
	if len(d.endpoints) == 0 || wait < d.wait {
		d.wait = wait
	}
	d.endpoints = append(d.endpoints, endpoint)
}

// retry waits as long as the hosts asked for, but not beyond the deadline, and returns them
// for another round. It returns none when there is no time left.
func (d *declinedEndpoints) retry(ctx context.Context) []*domain.Endpoint {
	left := time.Until(d.deadline)
	if len(d.endpoints) == 0 || left <= 0 {
		return nil
	}
	timer := time.NewTimer(min(d.wait, left))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-timer.C:
	}
	endpoints := d.endpoints
	d.endpoints = nil
	return endpoints
}

// retryAfter reads the seconds form of the header, the only one inference servers use.
func retryAfter(header http.Header) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header.Get(headerRetryAfter)))
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(min(seconds, 3600)) * time.Second
}

// noteActivity records that an endpoint has been generating, which restarts the time until
// it unloads its model.
func noteActivity(endpoint *domain.Endpoint, r *http.Request, status int, started time.Time, err error) {
	if !endpoint.Availability.OnlyWhenLoaded() || status < http.StatusOK || status >= http.StatusMultipleChoices || !Generates(r.Method, r.URL.Path) {
		return
	}
	endpoint.Availability.NoteActive(started)
	if err == nil {
		endpoint.Availability.NoteActive(time.Now())
	}
}

// Generates reports whether a request makes a backend produce text, which occupies one of
// its slots. Embeddings, model lists and the like do not.
func Generates(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	path = strings.TrimSuffix(path, "/")
	for _, suffix := range []string{
		"/completions", "/messages", "/responses", "/api/chat", "/api/generate", "/api/v1/chat",
		"/completion", "/infill", "/generate", "/responses/compact", "/chat/completions/vision",
	} {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}
