package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

var (
	// ErrNotStarted means a host failed, but says that it had not begun with the request.
	ErrNotStarted = errors.New("endpoint failed before it started the request")

	// ErrNoSuchModel means a host does not have a model that it had listed.
	ErrNoSuchModel = errors.New("endpoint does not have the model")

	// ErrWontSwitch means a host has the model, but does not load it for a request.
	ErrWontSwitch = errors.New("endpoint does not switch to the model")

	// ErrCardsHeld means a host's cards are reserved for a while, so that it loads nothing.
	ErrCardsHeld = fmt.Errorf("%w, its cards are reserved", ErrUnavailable)

	// ErrTooLong means a request does not fit into a host's context.
	ErrTooLong = errors.New("request is too long for the endpoint")
)

const (
	saguaroLoading     = "model_loading"
	saguaroNoSuchModel = "model_not_found"
	saguaroTooLong     = "context_length_exceeded"
	saguaroWontSwitch  = "model_switch_refused"
	saguaroCardsHeld   = "cards_held"
	// saguaroNoLoadRight is the code of the 403 for a key without "manage": "load".
	saguaroNoLoadRight = "model_load_not_allowed"

	// noLoadRightAgain is how long a warning about such a key is not repeated.
	noLoadRightAgain = time.Hour

	// saguaroLoadingWait is the Retry-After that a Saguaro sends while it loads. Some of the
	// refusals in saguaroNotBegun come without one.
	saguaroLoadingWait = "5"

	// The rest of the refusal "card 0 has 900 MiB free and the load needs 20000 MiB of it".
	saguaroCard, saguaroCardNeeds = "card ", " MiB free and the load needs "

	// saguaroNotNow begins the 404 without a code by which 1.4.4 refuses to switch while its
	// cards are reserved.
	saguaroNotNow = "not now - "

	// maxSaguaroClient is the longest name that a Saguaro shows.
	maxSaguaroClient = 32
)

// saguaroNotBegun is how the messages begin that a Saguaro before 1.4.5 only sends before a
// request reaches its engine. Its other 503s look the same, but may end a request halfway.
var saguaroNotBegun = []string{
	"the model is starting",
	"the model is loading",
	"loading model ",
	"the model is reloading",
	"Saguaro is updating",
}

// begunUnlessSaid is for a 503 that does not say whether the request had started.
func begunUnlessSaid(message string) bool {
	if strings.HasPrefix(message, saguaroCard) && strings.Contains(message, saguaroCardNeeds) {
		return false
	}
	return !slices.ContainsFunc(saguaroNotBegun, func(text string) bool { return strings.HasPrefix(message, text) })
}

// saguaroRefusal reads what a Saguaro says in its errors about whether it began with the
// request. known is false if it does not say, as older versions do not. refusal is nil if
// the answer is to be passed on.
func (h *RetryHandler) saguaroRefusal(resp *http.Response, endpoint *domain.Endpoint) (refusal error, known bool) {
	status := resp.StatusCode
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict:
	default:
		if status < http.StatusInternalServerError {
			return nil, false
		}
	}
	body, ok := peekError(resp)
	if !ok {
		return nil, false
	}
	fields := gjson.GetManyBytes(body, "error.code", "error.started", "error.message")
	code, started := fields[0].String(), fields[1]
	held := code == saguaroCardsHeld
	oldHeld := status == http.StatusNotFound && code == "" && strings.HasPrefix(fields[2].String(), saguaroNotNow) && isModelRequest(resp.Request)
	if (oldHeld || held && isModelRequest(resp.Request)) && tiedToHost(resp.Request) {
		// Its answer goes to the client, so nothing else says that there will be no load.
		endpoint.Availability.DeclineLoad(gjson.GetBytes(sentBody(resp.Request), "model").String())
		return nil, true
	}
	if oldHeld {
		if resp.Header.Get(headerRetryAfter) == "" {
			resp.Header.Set(headerRetryAfter, saguaroLoadingWait)
		}
		return hostRefusal(ErrCardsHeld, resp, endpoint, body), true
	}
	if status == http.StatusServiceUnavailable && !mayRunElsewhere(body) {
		// The request itself may have brought the engine down, or its own time for it has run
		// out. Another host would only see the same, so the answer goes to the client as it is
		// and the chat that sent it stays where it is.
		noteFaultless(resp.Request)
	}
	if status == http.StatusServiceUnavailable {
		if !started.IsBool() && !held && begunUnlessSaid(fields[2].String()) {
			return nil, true
		}
		if resp.Header.Get(headerRetryAfter) == "" && !started.Bool() && (code == saguaroLoading || held || !started.IsBool()) && mayRunElsewhere(body) {
			resp.Header.Set(headerRetryAfter, saguaroLoadingWait)
		}
	}
	if lacksLoadRight(resp.Request, status, code) {
		h.warnNoLoadRight(resp.Request.Context(), endpoint)
	}
	switch {
	case wontSwitch(resp.Request, status, code):
		return hostRefusal(ErrWontSwitch, resp, endpoint, body), true
	case status == http.StatusBadRequest && code == saguaroTooLong:
		return hostRefusal(ErrTooLong, resp, endpoint, body), true
	case status == http.StatusNotFound && code == saguaroNoSuchModel:
		endpoint.Availability.WantListing()
		return hostRefusal(ErrNoSuchModel, resp, endpoint, body), true
	case status < http.StatusInternalServerError, status != http.StatusServiceUnavailable && !started.IsBool():
		return nil, false
	case started.Bool() || !mayRunElsewhere(body):
		return nil, true
	case status == http.StatusServiceUnavailable && held:
		return hostRefusal(ErrCardsHeld, resp, endpoint, body), true
	case status == http.StatusServiceUnavailable && resp.Header.Get(headerRetryAfter) != "":
		return hostRefusal(ErrUnavailable, resp, endpoint, body), true
	}
	return hostRefusal(ErrNotStarted, resp, endpoint, body), true
}

// warnNoLoadRight tells the operator about a key that lacks a right, which is a fault in the
// setup, but not again for every request.
func (h *RetryHandler) warnNoLoadRight(ctx context.Context, endpoint *domain.Endpoint) {
	key, fields := endpoint.Name, []any{"endpoint", endpoint.Name}
	if client := domain.ClientFrom(ctx); client != nil && !client.Keychain[endpoint.Name].Shared {
		key, fields = key+"\x00"+client.Name, append(fields, "client", client.Name)
	}
	now := time.Now()
	last, warned := h.noLoadRight.LoadOrStore(key, now)
	if at, _ := last.(time.Time); warned && (now.Sub(at) < noLoadRightAgain || !h.noLoadRight.CompareAndSwap(key, last, now)) {
		return
	}
	h.logger.Warn(`The key for this Saguaro may not load models, so requests that need another one than is loaded go elsewhere or fail. Give it "manage": "load" there`, fields...)
}

// wontSwitch reports whether a 409 to r, or the 403 for a key that may not load, says that the host stays with the model it has, which
// it decides before anything else. On other paths, such as for loading or removing a model, a
// 409 is an answer to the caller, and so it is if the request is about this host only. Before
// 1.4.5 there is no code.
func wontSwitch(r *http.Request, status int, code string) bool {
	stays := status == http.StatusConflict && (code == "" || code == saguaroWontSwitch)
	return (stays || lacksLoadRight(r, status, code)) && isModelRequest(r) && !tiedToHost(r)
}

// lacksLoadRight reports whether r was refused because its key may not load models.
func lacksLoadRight(r *http.Request, status int, code string) bool {
	return status == http.StatusForbidden && code == saguaroNoLoadRight && isModelRequest(r)
}

func isModelRequest(r *http.Request) bool { return r != nil && Generates(r.Method, r.URL.Path) }

// tiedToHost reports whether r only makes sense at the host that it was sent to: it goes on
// with an answer that this host keeps, or unloads its model. A body that cannot be read may
// be either.
func tiedToHost(r *http.Request) bool {
	body := sentBody(r)
	if body == nil {
		return true
	}
	fields := gjson.GetManyBytes(body, "previous_response_id", "keep_alive", "prompt", "messages.#")
	if fields[0].String() != "" {
		return true
	}
	// Ollama's API has no request of its own for unloading.
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case strings.HasSuffix(path, "/api/generate"):
		return fields[2].String() == "" && isZeroTime(fields[1])
	case strings.HasSuffix(path, "/api/chat"):
		return fields[3].Int() == 0 && isZeroTime(fields[1])
	}
	return false
}

// sentBody returns the JSON body of r, or nil if it cannot be read again.
func sentBody(r *http.Request) []byte {
	if r.GetBody == nil {
		return nil
	}
	reader, err := r.GetBody()
	if err != nil {
		return nil
	}
	defer func() { _ = reader.Close() }()
	body, err := io.ReadAll(reader)
	if err != nil || !gjson.ValidBytes(body) {
		return nil
	}
	return body
}

// isZeroTime reports whether an Ollama duration, in seconds or with a unit, is given and 0.
func isZeroTime(value gjson.Result) bool {
	if value.Type == gjson.String {
		length, err := time.ParseDuration(value.String())
		return err == nil && length == 0
	}
	return value.Type == gjson.Number && value.Float() == 0
}

// upNow leaves out hosts that are down or held. The queue would wait for them in case they
// come back, but the client is better off with the clear answer that there is already.
func upNow(endpoints []*domain.Endpoint) []*domain.Endpoint {
	return slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool {
		return !e.Status.IsRoutable() || len(e.Availability.Holds()) > 0
	})
}

// roomier keeps the endpoints that have room for a request which err says was too long for
// another. Those that do not say how much they have would most likely refuse it as well.
func roomier(ctx context.Context, endpoints []*domain.Endpoint, model string, err error) []*domain.Endpoint {
	refusal, ok := errors.AsType[*RefusalError](err)
	if !ok {
		return nil
	}
	said := gjson.GetManyBytes(refusal.Body, "error.prompt_tokens", "error.max_tokens", "error.limit")
	need, limit := said[0].Int()+said[1].Int(), said[2].Int()
	mayLoad := nearestLevel(ctx, endpoints, model)
	kept := keepContexts(ctx, endpoints, model, func(_ *domain.Endpoint, _ string, size int64) bool {
		return size > limit && size >= need
	})
	allowNearest(ctx, kept, model, mayLoad)
	return kept
}

// setSaguaroHeaders replaces the headers by which a gateway tells a Saguaro about a request.
// Those of the caller never count, and nobody else gets them.
func setSaguaroHeaders(ctx context.Context, out http.Header, endpoint *domain.Endpoint) {
	dropHeader(out, constants.HeaderXSaguaroClient)
	dropHeader(out, constants.HeaderXSaguaroChatTag)
	dropHeader(out, constants.HeaderXSaguaroRequestID)
	rank, _ := constants.GetRequestRank(ctx)
	if endpoint != nil && endpoint.Peer && rank.Claimed {
		// Which of these the peer reads depends on its config, so all say the same. Left as
		// they came, one could still hold more than the client's max_rank here.
		for _, name := range slices.Concat(constants.RankHeaders, rank.Headers) {
			dropHeader(out, name)
		}
		for _, name := range append([]string{constants.HeaderXSaguaroRank, constants.HeaderXPriorityRank}, rank.Headers...) {
			if !strings.EqualFold(name, constants.HeaderXSaguaroPriority) {
				out.Set(name, strconv.Itoa(rank.Rank))
			}
		}
	}
	if endpoint == nil || !endpoint.IsSaguaro() {
		return
	}
	for _, name := range constants.RankHeaders {
		dropHeader(out, name)
	}
	if id := domain.RequestProgressFrom(ctx).HostID(); id != "" {
		out.Set(constants.HeaderXSaguaroRequestID, id)
	}
	if rank.Claimed {
		out.Set(constants.HeaderXSaguaroRank, strconv.Itoa(rank.Sent()))
		if rank.Rank >= domain.UrgentRank && !endpoint.Availability.RanksRunning() {
			// Its rank only orders the waiting line, but this word makes others step aside.
			out.Set(constants.HeaderXSaguaroPriority, "high")
		}
	}
	if tags := constants.GetStickyAffinity(ctx).Tags; len(tags) > 0 {
		out.Set(constants.HeaderXSaguaroChatTag, strings.Join(tags, ","))
	}
	if client := domain.ClientFrom(ctx); client != nil {
		if name := saguaroClientName(client.Name); name != "" {
			out.Set(constants.HeaderXSaguaroClient, name)
		}
	}
}

// setOwnHeaders applies the headers that the config gives to endpoint. They come before all
// that a client says and what Olla makes of it. A rank among them is the only one left: which
// of two names a backend believes is up to the backend.
func setOwnHeaders(ctx context.Context, out http.Header, endpoint *domain.Endpoint) {
	if fixesRank(ctx, endpoint) {
		rank, _ := constants.GetRequestRank(ctx)
		for _, name := range slices.Concat(constants.RankHeaders, rank.Headers) {
			dropHeader(out, name)
		}
	}
	for name := range endpoint.Headers {
		dropHeader(out, name)
	}
	for name, value := range endpoint.Headers {
		out.Set(name, value)
	}
}

// SetModelHeader tells endpoint which model a request is for, unless the config has its own word
// for that.
func SetModelHeader(out http.Header, endpoint *domain.Endpoint, model string) {
	if endpoint != nil {
		for own := range endpoint.Headers {
			if constants.SameHeader(own, constants.HeaderXModel) {
				return
			}
		}
	}
	out.Set(constants.HeaderXModel, model)
}

// fixesRank reports whether the config gives endpoint a header that tells it a rank.
func fixesRank(ctx context.Context, endpoint *domain.Endpoint) bool {
	_, fixed := constants.FixedRank(ctx, endpoint)
	return fixed
}

// dropHeader also removes X_Name, which some servers read as X-Name.
func dropHeader(header http.Header, name string) {
	header.Del(name)
	for other := range header {
		if constants.SameHeader(other, name) {
			delete(header, other)
		}
	}
}

// ownRankFields are the body fields that must go because endpoint is told a rank in a header,
// the request's or its own. There are none when the body may stay as the client wrote it.
func ownRankFields(ctx context.Context, r *http.Request, endpoint *domain.Endpoint) []string {
	if fixesRank(ctx, endpoint) {
		rank, _ := constants.GetRequestRank(ctx)
		return slices.Concat(constants.RankFields, rank.Fields)
	}
	if endpoint.Peer {
		// A peer takes the rank of any request, and before a header it believes the body. What
		// is no rank stays: a backend there may have a use of its own for the field.
		if rank, _ := constants.GetRequestRank(ctx); rank.Claimed {
			return slices.Concat(constants.RankFields, rank.Fields)
		}
		return nil
	}
	if endpoint.IsSaguaro() && Generates(r.Method, r.URL.Path) {
		return constants.RankFields
	}
	return nil
}

// WithoutRank removes the rank fields of body that a Saguaro knows.
func WithoutRank(body []byte) []byte { return withoutFields(body, constants.RankFields) }

// withoutFields removes the named top-level fields of body, repeats and other
// capitalisations included. It returns body itself when there are none.
func withoutFields(body []byte, names []string) []byte {
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		return body
	}
	var kept [][]byte
	begin, end, found := 0, 0, false
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		if end == 0 {
			begin = key.Index
		}
		end = value.Index + len(value.Raw)
		if slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, key.String()) }) {
			found = true
		} else {
			kept = append(kept, body[key.Index:end])
		}
		return true
	})
	if !found || !util.ValidJSON(body) {
		return body
	}
	return slices.Concat(body[:begin], bytes.Join(kept, []byte(",")), body[end:])
}

func saguaroClientName(name string) string {
	name = strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-", c) {
			return c
		}
		return '-'
	}, name)
	return name[:min(len(name), maxSaguaroClient)]
}
