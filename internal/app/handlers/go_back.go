package handlers

import (
	"bytes"
	"context"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// goBackInterval is how often the endpoints are looked at, or more often if what is waited for
	// takes less than the usual half hour.
	goBackInterval = 30 * time.Second
	// goBackPoll is the same once the turn of one has come.
	goBackPoll = time.Second
)

// DefaultModels has the balancer say which endpoint is to load the default model again.
type DefaultModels interface {
	GoBack(ctx context.Context, endpoints []*domain.Endpoint) balancer.GoingBack
	IsNeeded(endpoint *domain.Endpoint) bool
	GoBackFailed(endpoint *domain.Endpoint)
}

type ownRequestKey struct{}

// isOwnRequest reports whether the program itself makes the request of ctx, which is no work of
// anybody and stays out of the statistics.
func isOwnRequest(ctx context.Context) bool {
	own, _ := ctx.Value(ownRequestKey{}).(bool)
	return own
}

// WatchDefaultModel brings each endpoint back to the default model once nothing has needed the
// better one there for after, until ctx ends.
func (a *Application) WatchDefaultModel(ctx context.Context, models DefaultModels, after time.Duration) {
	ticker := time.NewTicker(max(goBackPoll, min(goBackInterval, after/4)))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.goBack(ctx, models)
		}
	}
}

// goBack sees to one endpoint whose turn has come, if there is one.
func (a *Application) goBack(ctx context.Context, models DefaultModels) {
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
	ask, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan *core.DiscardedAnswer, 1)
	go func() { done <- a.askForDefault(ask, next.Endpoint) }()
	// Looking goes on, as somebody may call the better model by its name just now.
	given := false
	for {
		select {
		case answer := <-done:
			if given || ctx.Err() != nil {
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
				cancel()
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

// defaultRequest is a chat of one token for the default model.
func (a *Application) defaultRequest(ctx context.Context) (*http.Request, error) {
	ctx = context.WithValue(a.withNaming(ctx), ownRequestKey{}, true)
	if members := a.members.Load(); members != nil {
		ctx = withMembers(ctx, members)
	}
	ctx = context.WithValue(ctx, constants.ContextRoutePrefixKey, constants.DefaultOllaProxyPathPrefix)
	body := []byte(`{"model":"` + config.DefaultModelName + `","max_tokens":1,"stream":false,"messages":[{"role":"user","content":"Say OK."}]}`)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, constants.DefaultOllaProxyPathPrefix+"v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
	return r, nil
}

// nextToGoBack tells the balancer which endpoints could answer for the default model, and with
// what, as they would for any request.
func (a *Application) nextToGoBack(ctx context.Context, models DefaultModels) balancer.GoingBack {
	none := func() balancer.GoingBack { return models.GoBack(ctx, nil) }
	if a.naming(context.Background()).fallback == "" {
		return none()
	}
	r, err := a.defaultRequest(ctx)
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
	own := domain.WithoutPeers(endpoints)
	usable := own[:0:0]
	for _, endpoint := range own {
		// Without a client there is no key for one that wants the client's own.
		if !endpoint.ForwardClientKey && !endpoint.MayLackModels() {
			usable = append(usable, endpoint)
		}
	}
	return models.GoBack(constants.WithModelChoice(ctx, pr.modelChoice()), usable)
}

// askForDefault sends endpoint a request for the default model, which makes it load that. It goes
// the way of all others, so that it waits for its place among them.
func (a *Application) askForDefault(ctx context.Context, endpoint *domain.Endpoint) (answer *core.DiscardedAnswer) {
	answer = core.NewDiscardedAnswer()
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		answer.WriteHeader(http.StatusInternalServerError)
		if r != http.ErrAbortHandler { //nolint:errorlint // it is that value itself
			a.logger.Error("A request for the default model panicked and was given up", "endpoint", endpoint.Name, "panic", r)
		}
	}()
	r, err := a.defaultRequest(domain.WithNamedHosts(ctx, []string{endpoint.Name}))
	if err != nil {
		answer.WriteHeader(http.StatusInternalServerError)
		return answer
	}
	a.proxyHandler(answer, r)
	return answer
}
