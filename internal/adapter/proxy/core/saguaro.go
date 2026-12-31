package core

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

var (
	// ErrNotStarted means a host failed, but says that it had not begun with the request.
	ErrNotStarted = errors.New("host failed before it started the request")

	// ErrNoSuchModel means a host does not have a model that it had listed.
	ErrNoSuchModel = errors.New("host does not have the model")

	// ErrTooLong means a request does not fit into a host's context.
	ErrTooLong = errors.New("request is too long for the host")
)

const (
	saguaroNoSuchModel = "model_not_found"
	saguaroTooLong     = "context_length_exceeded"

	// maxSaguaroClient is the longest name that a Saguaro shows.
	maxSaguaroClient = 32
)

// saguaroRefusal reads what a Saguaro says in its errors about whether it began with the
// request. known is false if it does not say, as older versions do not. refusal is nil if
// the answer is to be passed on.
func saguaroRefusal(resp *http.Response, endpoint *domain.Endpoint) (refusal error, known bool) {
	status := resp.StatusCode
	if status != http.StatusBadRequest && status != http.StatusNotFound && status < http.StatusInternalServerError {
		return nil, false
	}
	body, ok := peekError(resp)
	if !ok {
		return nil, false
	}
	fields := gjson.GetManyBytes(body, "error.code", "error.started")
	code, started := fields[0].String(), fields[1]
	switch {
	case status == http.StatusBadRequest && code == saguaroTooLong:
		return hostRefusal(ErrTooLong, resp, endpoint, body), true
	case status == http.StatusNotFound && code == saguaroNoSuchModel:
		endpoint.Availability.WantListing()
		return hostRefusal(ErrNoSuchModel, resp, endpoint, body), true
	case status < http.StatusInternalServerError || !started.IsBool():
		return nil, false
	case started.Bool() || !mayRunElsewhere(body):
		return nil, true
	case status == http.StatusServiceUnavailable && resp.Header.Get(headerRetryAfter) != "":
		return hostRefusal(ErrUnavailable, resp, endpoint, body), true
	}
	return hostRefusal(ErrNotStarted, resp, endpoint, body), true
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
	out.Del(constants.HeaderXSaguaroClient)
	if endpoint == nil || !endpoint.IsSaguaro() {
		return
	}
	if client := domain.ClientFrom(ctx); client != nil {
		if name := saguaroClientName(client.Name); name != "" {
			out.Set(constants.HeaderXSaguaroClient, name)
		}
	}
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
