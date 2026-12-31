package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// loadAheadLongest is how long a load may take that no client waits for.
const loadAheadLongest = 10 * time.Minute

// loadAheadHeaders are those of the client's that such a request needs, for an endpoint that is
// given the client's own key and for the format. Anything about its chat must stay out.
var loadAheadHeaders = []string{constants.HeaderAuthorization, constants.HeaderXAPIKey, "Anthropic-Version"}

// offerLoadAhead lets the selector name an empty endpoint that should load a model. It returns
// nil for requests whose path does not lend itself to a small request.
func offerLoadAhead(ctx context.Context, r *http.Request) (context.Context, *domain.LoadAhead) {
	if r.Method != http.MethodPost || r.URL == nil || loadAheadBody(r.URL.Path, "") == nil {
		return ctx, nil
	}
	ahead := &domain.LoadAhead{}
	return domain.WithLoadAhead(ctx, ahead), ahead
}

// loadAheadBody asks model for a single token, in the format of path.
func loadAheadBody(path, model string) []byte {
	body := map[string]any{
		"model": model, "stream": false,
		"messages": []map[string]string{{"role": "user", "content": "Say OK."}},
	}
	path = strings.TrimSuffix(path, "/")
	switch {
	case strings.HasSuffix(path, "/chat/completions"), strings.HasSuffix(path, "/messages"):
		body["max_tokens"] = 1
	case strings.HasSuffix(path, "/api/chat"):
		body["options"] = map[string]int{"num_predict": 1}
	default:
		return nil
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil
	}
	return encoded
}

// loadAhead has the endpoint that the selector named load its model, by a request of our own
// that goes the way of r. It does not wait for it.
func (h *RetryHandler) loadAhead(ctx context.Context, r *http.Request, selector domain.EndpointSelector, ahead *domain.LoadAhead, proxyFunc ProxyFunc) {
	if ahead == nil || ahead.Endpoint == nil {
		return
	}
	endpoint, model := ahead.Endpoint, ahead.Model
	// The client may leave long before the load is over.
	ctx, cancel := context.WithTimeout(loadAheadContext(context.WithoutCancel(ctx), endpoint, model), loadAheadLongest)
	own := r.Clone(ctx)
	own.Header = http.Header{constants.HeaderContentType: {constants.ContentTypeJSON}}
	for _, name := range loadAheadHeaders {
		if values := r.Header.Values(name); len(values) > 0 {
			own.Header[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	}
	own.URL.RawQuery = ""
	h.resetRequestBodyForRetry(own, loadAheadBody(r.URL.Path, model), 1)

	selector.IncrementConnections(endpoint)
	go func() {
		// Outside the HTTP server a panic would end the whole process. The deferred calls below
		// have given the place back by then, and let the endpoint rest as after a failed load.
		defer func() {
			if r := recover(); r != nil {
				h.logger.Error("Loading a model ahead panicked and was given up", "endpoint", endpoint.Name, "model", model, "panic", r)
			}
		}()
		defer cancel()
		failed := true
		defer func() { ahead.Done(failed) }()
		defer selector.DecrementConnections(endpoint)
		if len(acceptingRequests(ctx, []*domain.Endpoint{endpoint}, model)) == 0 {
			return // it was held or paused just now
		}
		h.logger.Info("Loading a model on an empty host before requests have to wait for it", "endpoint", endpoint.Name, "model", model)
		w := &discardedAnswer{header: http.Header{}}
		err := proxyFunc(ctx, w, own, endpoint, &ports.RequestStats{StartTime: time.Now(), Model: model})
		noteLoad(ctx, endpoint, model, err)
		// A host may turn the request away because it is loading now, and a peer because its host does.
		refusal, refused := errors.AsType[*RefusalError](err)
		loading := refused && refusal.Status == http.StatusServiceUnavailable && !errors.Is(err, ErrCardsHeld)
		if failed = err != nil && !loading || w.failed(); failed {
			h.logger.Warn("An empty host did not load a model when asked to, the next try is in 5 minutes at the earliest",
				"endpoint", endpoint.Name, "model", model, "status", w.status, "error", err)
		}
	}()
}

// loadAheadContext takes out of ctx what is about the client's request, but leaves who sent it,
// whose key is used. The rank is the lowest: everybody else goes first.
func loadAheadContext(ctx context.Context, endpoint *domain.Endpoint, model string) context.Context {
	ctx = context.WithValue(ctx, constants.ContextModelKey, model)
	ctx = constants.WithModelChoice(ctx, domain.NewModelChoice(map[string][]string{endpoint.URLString: {model}}, nil))
	ctx = constants.WithStickyAffinity(ctx, domain.StickyAffinity{})
	ctx = context.WithValue(ctx, constants.ContextStickyLookupKey, []string(nil))
	ctx = context.WithValue(ctx, constants.ContextStickyTagsKey, []string(nil))
	ctx = constants.WithStickyOutcome(ctx, nil)
	ctx = domain.WithRequestTask(ctx, nil)
	ctx = domain.WithRequestProgress(ctx, nil)
	if rank, ok := constants.GetRequestRank(ctx); ok {
		rank.Rank, rank.Band, rank.Claimed = domain.MinSentRank, domain.RankBandLow, true
		ctx = constants.WithRequestRank(ctx, rank)
	}
	return ctx
}

// discardedAnswer is for a request without a client.
type discardedAnswer struct {
	header http.Header
	body   []byte // the beginning
	status int
}

// failed also knows the errors that a Saguaro sends after a 200, when the request had to wait.
func (d *discardedAnswer) failed() bool {
	said := gjson.GetBytes(d.body, "error")
	return d.status >= http.StatusBadRequest || said.IsObject() || said.Type == gjson.String
}

func (d *discardedAnswer) Header() http.Header { return d.header }

func (d *discardedAnswer) WriteHeader(status int) { d.status = status }

func (d *discardedAnswer) Write(p []byte) (int, error) {
	d.body = append(d.body, p[:min(len(p), maxRefusalBody-len(d.body))]...)
	return len(p), nil
}
