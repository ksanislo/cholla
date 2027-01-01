package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// goBackInterval is how often the endpoints are looked at, or more often if a better model is
	// kept for less than the usual half hour.
	goBackInterval = 30 * time.Second
	// goBackPoll is the same once the turn of one has come.
	goBackPoll = time.Second
)

// ModelsToLoad has the balancer say which endpoint is to load the default model again, or one that
// was asked for by its name.
type ModelsToLoad interface {
	GoBack(ctx context.Context, endpoints []*domain.Endpoint) balancer.GoingBack
	IsNeeded(endpoint *domain.Endpoint) bool
	GoBackFailed(endpoint *domain.Endpoint)
	NamedToLoad(endpoints []*domain.Endpoint) (endpoint *domain.Endpoint, model string)
	NamedFailed(endpoint *domain.Endpoint, model string)
	IsComing(endpoint *domain.Endpoint, model string) bool
}

type ownRequestKey struct{}

// isOwnRequest reports whether the program itself makes the request of ctx, which is no work of
// anybody and stays out of the statistics.
func isOwnRequest(ctx context.Context) bool {
	own, _ := ctx.Value(ownRequestKey{}).(bool)
	return own
}

// WatchModels brings each endpoint back to the default model once nothing has needed the better one
// there for after, unless that is 0, and has free ones load what was asked for by its name. It
// returns when ctx ends.
func (a *Application) WatchModels(ctx context.Context, models ModelsToLoad, after time.Duration) {
	interval := goBackInterval
	if after > 0 {
		interval = max(goBackPoll, min(goBackInterval, after/4))
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.goBack(ctx, models)
			a.loadNamed(ctx, models)
		}
	}
}

// loadNamed has a free endpoint load a model that better ones have answered for so far.
func (a *Application) loadNamed(ctx context.Context, models ModelsToLoad) {
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("Loading a model that was asked for panicked and was given up", "panic", r)
		}
	}()
	if a.repository == nil {
		return
	}
	endpoints, err := a.repository.GetHealthy(ctx)
	if err != nil {
		return
	}
	endpoint, model := models.NamedToLoad(withoutClientKeys(endpoints))
	if endpoint == nil {
		return
	}
	a.logger.Info("Endpoint is free and will load a model that was asked for by its name while only better ones had a place",
		"endpoint", endpoint.Name, "model", model)
	ask, once := domain.WithLoadOnce(ctx)
	defer once.End()
	done := make(chan *core.DiscardedAnswer, 1)
	go func() { done <- a.askForOne(ask, endpoint, model) }()
	given := false
	for {
		select {
		case answer := <-done:
			if ctx.Err() != nil || !given && !once.GaveUp() && !answer.Failed() {
				return
			}
			models.NamedFailed(endpoint, model)
			if !given {
				a.logger.Warn("An endpoint could not load a model that was asked for by its name, or has lost it to another at once",
					"endpoint", endpoint.Name, "model", model, "status", answer.Status())
			}
			return
		case <-time.After(goBackPoll):
			if !given && !models.IsComing(endpoint, model) {
				given = true
				// Somebody was quicker, and nobody is to wait for this or make room for it.
				once.End()
			}
		}
	}
}

// withoutClientKeys leaves out the endpoints that want the client's own key, since there is no
// client.
func withoutClientKeys(endpoints []*domain.Endpoint) []*domain.Endpoint {
	usable := endpoints[:0:0]
	for _, endpoint := range endpoints {
		if !endpoint.ForwardClientKey && !endpoint.MayLackModels() {
			usable = append(usable, endpoint)
		}
	}
	return usable
}

// goBack sees to one endpoint whose turn has come, if there is one.
func (a *Application) goBack(ctx context.Context, models ModelsToLoad) {
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("Going back to the default model panicked and was given up", "panic", r)
		}
	}()
	next := a.nextToGoBack(ctx, models)
	for next.State == balancer.GoingBackWaiting && sleep(ctx, goBackPoll) {
		next = a.nextToGoBack(ctx, models)
	}
	if next.State != balancer.GoingBackReady {
		return
	}
	ask, once := domain.WithLoadOnce(ctx)
	defer once.End()
	done := make(chan *core.DiscardedAnswer, 1)
	go func() { done <- a.askForOne(ask, next.Endpoint, config.DefaultModelName) }()
	// Looking goes on, as somebody may call the better model by its name just now.
	given := false
	for {
		select {
		case answer := <-done:
			if given || ctx.Err() != nil {
				return
			}
			if once.GaveUp() {
				a.logger.Info("Endpoint keeps its better model, somebody has had it loaded again at once", "endpoint", next.Endpoint.Name)
				models.GoBackFailed(next.Endpoint)
				return
			}
			if answer.Failed() {
				a.logger.Warn("An endpoint could not go back to the default model, the next try is in a few minutes",
					"endpoint", next.Endpoint.Name, "model", next.Model, "status", answer.Status())
				models.GoBackFailed(next.Endpoint)
				return
			}
			a.logger.Info("Endpoint has gone back to the default model", "endpoint", next.Endpoint.Name, "model", next.Model)
			return
		case <-time.After(goBackPoll):
			if !given && models.IsNeeded(next.Endpoint) {
				given = true
				a.logger.Info("Endpoint keeps its better model, somebody has just asked for it or used it", "endpoint", next.Endpoint.Name)
				once.End()
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// requestForOne is a chat of one token.
func (a *Application) requestForOne(ctx context.Context, model string) (*http.Request, error) {
	ctx = context.WithValue(a.withNaming(ctx), ownRequestKey{}, true)
	if members := a.members.Load(); members != nil {
		ctx = withMembers(ctx, members)
	}
	ctx = context.WithValue(ctx, constants.ContextRoutePrefixKey, constants.DefaultOllaProxyPathPrefix)
	name, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	body := []byte(`{"model":` + string(name) + `,"max_tokens":1,"stream":false,"messages":[{"role":"user","content":"Say OK."}]}`)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, constants.DefaultOllaProxyPathPrefix+"v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
	return r, nil
}

// nextToGoBack tells the balancer which endpoints could answer for the default model, and with
// what, as they would for any request.
func (a *Application) nextToGoBack(ctx context.Context, models ModelsToLoad) balancer.GoingBack {
	none := func() balancer.GoingBack { return models.GoBack(ctx, nil) }
	if a.naming(context.Background()).fallback == "" {
		return none()
	}
	r, err := a.requestForOne(ctx, config.DefaultModelName)
	if err != nil {
		return none()
	}
	pr := a.initializeProxyRequest(r)
	ctx, r = a.setupRequestContext(r, pr.stats)
	a.analyzeRequest(ctx, r, pr)
	if !a.admitQualityFloor(core.NewDiscardedAnswer(), r, pr) {
		return none()
	}
	endpoints, err := a.selectCompatibleEndpoints(ctx, pr)
	if err != nil {
		return none()
	}
	return models.GoBack(constants.WithModelChoice(ctx, pr.modelChoice()), withoutClientKeys(domain.WithoutPeers(endpoints)))
}

// askForOne sends endpoint a request for model, which makes it load that. It goes the way of all
// others, so that it waits for its place among them.
func (a *Application) askForOne(ctx context.Context, endpoint *domain.Endpoint, model string) (answer *core.DiscardedAnswer) {
	answer = core.NewDiscardedAnswer()
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		answer.WriteHeader(http.StatusInternalServerError)
		if r != http.ErrAbortHandler { //nolint:errorlint // it is that value itself
			a.logger.Error("A request that was to load a model panicked and was given up", "endpoint", endpoint.Name, "model", model, "panic", r)
		}
	}()
	r, err := a.requestForOne(domain.WithNamedHosts(ctx, []string{endpoint.Name}), model)
	if err != nil {
		answer.WriteHeader(http.StatusInternalServerError)
		return answer
	}
	a.proxyHandler(answer, r)
	return answer
}
