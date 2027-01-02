package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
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

// ModelsToLoad has the balancer say which endpoint is to load the model it goes back to, or one
// that was asked for by its name.
type ModelsToLoad interface {
	GoBack(ctx context.Context, endpoints []*domain.Endpoint, asked ...*domain.Endpoint) balancer.GoingBack
	IsNeeded(endpoint *domain.Endpoint) bool
	GoBackFailed(endpoint *domain.Endpoint)
	ForgetLoad(endpoint *domain.Endpoint, model string)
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

// WatchModels brings each endpoint back to the model it goes back to once nothing has needed the
// better one there for after, unless that is 0, and has free ones load what was asked for by its
// name. It returns when ctx ends, and what it has sent then ends with it.
func (a *Application) WatchModels(ctx context.Context, models ModelsToLoad, after time.Duration) {
	interval := goBackInterval
	if after > 0 {
		interval = max(goBackPoll, min(goBackInterval, after/4))
	}
	w := newModelWatch(a, models)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			w.end()
			return
		case <-timer.C:
			if w.look(ctx) {
				timer.Reset(goBackPoll)
			} else {
				timer.Reset(interval)
			}
		}
	}
}

// modelWatch has endpoints load models that no client waits for. Each has one such request at
// most, and only one endpoint loads at a time. A request that waits holds up none of the others,
// and gives up its turn to one that can begin: both might load at the same time otherwise.
type modelWatch struct {
	app    *Application
	models ModelsToLoad
	// ask sends an endpoint a request for a model and returns what came of it.
	ask     func(ctx context.Context, endpoint *domain.Endpoint, model string) *core.DiscardedAnswer
	running map[string]*ownLoad // by URL
}

// ownLoad is a request that only has endpoint load model.
type ownLoad struct {
	endpoint *domain.Endpoint
	once     *domain.LoadOnce
	done     chan *core.DiscardedAnswer
	model    string
	// back is set if it is a model in place of a better one, and home if that is the default one.
	back, home bool
	// ended is set when it was given up, and later if its turn is to come again.
	ended, later bool
}

// look sees to what is running and begins one more if it may. It reports whether to look again
// soon.
func (w *modelWatch) look(ctx context.Context) (soon bool) {
	defer func() {
		if r := recover(); r != nil {
			w.app.logger.Error("Loading a model without a client panicked and was given up", "panic", r)
		}
	}()
	loading := false
	for url, load := range w.running {
		select {
		case answer := <-load.done:
			delete(w.running, url)
			w.settle(ctx, load, answer)
			continue
		default:
		}
		w.check(load)
		loading = loading || !load.ended && w.models.IsComing(load.endpoint, load.model)
	}
	asked := make([]*domain.Endpoint, 0, len(w.running))
	for _, load := range w.running {
		asked = append(asked, load.endpoint)
	}
	next := w.app.nextToGoBack(ctx, w.models, asked...)
	if loading || next.State == balancer.GoingBackLoading {
		return true
	}
	if next.State == balancer.GoingBackReady && w.running[next.Endpoint.URLString] == nil {
		name := config.DefaultModelName
		if !next.Default {
			name = next.Model // the model is not what a request for the default model would get
		}
		w.begin(ctx, &ownLoad{endpoint: next.Endpoint, model: next.Model, back: true, home: next.Default}, name)
		return true
	}
	w.loadNamed(ctx)
	return next.State == balancer.GoingBackWaiting || len(w.running) > 0
}

// loadNamed has a free endpoint load a model that better ones have answered for so far.
func (w *modelWatch) loadNamed(ctx context.Context) {
	if w.app.repository == nil {
		return
	}
	endpoints, err := w.app.repository.GetHealthy(ctx)
	if err != nil {
		return
	}
	free := slices.DeleteFunc(withoutClientKeys(endpoints), func(e *domain.Endpoint) bool { return w.running[e.URLString] != nil })
	endpoint, model := w.models.NamedToLoad(free)
	if endpoint == nil {
		return
	}
	w.app.logger.Info("Endpoint is free and will load a model that was asked for by its name while only better ones had a place",
		"endpoint", endpoint.Name, "model", model)
	w.begin(ctx, &ownLoad{endpoint: endpoint, model: model}, model)
}

func newModelWatch(a *Application, models ModelsToLoad) *modelWatch {
	return &modelWatch{app: a, models: models, ask: a.askForOne, running: make(map[string]*ownLoad)}
}

func (w *modelWatch) begin(ctx context.Context, load *ownLoad, name string) {
	for _, other := range w.running {
		if !other.ended {
			other.ended, other.later = true, true
			other.once.End()
		}
	}
	ask, once := domain.WithLoadOnce(ctx)
	load.once, load.done = once, make(chan *core.DiscardedAnswer, 1)
	w.running[load.endpoint.URLString] = load
	go func() { load.done <- w.ask(ask, load.endpoint, name) }()
}

// check gives a load up that is not wanted any more, or whose endpoint somebody holds now: when
// that ends, its turn comes anew.
func (w *modelWatch) check(load *ownLoad) {
	if load.ended {
		return
	}
	switch {
	case load.endpoint.Availability.Withheld():
		load.later = true
		w.app.logger.Info("Endpoint is held, so its turn to load a model has to come again", "endpoint", load.endpoint.Name, "model", load.model)
	case load.back && w.models.IsNeeded(load.endpoint):
		w.app.logger.Info("Endpoint keeps its better model, somebody has just asked for it or used it", "endpoint", load.endpoint.Name)
	case !load.back && !w.models.IsComing(load.endpoint, load.model):
		// Somebody was quicker, and nobody is to wait for this or make room for it.
	default:
		return
	}
	load.ended = true
	load.once.End()
}

// settle says what came of a load.
func (w *modelWatch) settle(ctx context.Context, load *ownLoad, answer *core.DiscardedAnswer) {
	gaveUp := load.once.GaveUp()
	load.once.End()
	if ctx.Err() != nil {
		return
	}
	failed := !load.ended && !gaveUp && answer.Failed()
	endpoint, log := load.endpoint, w.app.logger
	switch {
	case load.later:
	case load.ended && load.back:
		w.models.ForgetLoad(endpoint, load.model)
	case load.ended:
		w.models.NamedFailed(endpoint, load.model)
	case gaveUp && load.back:
		log.Info("Endpoint keeps its better model, somebody has had it loaded again at once", "endpoint", endpoint.Name)
		w.models.GoBackFailed(endpoint)
	case failed && load.back:
		log.Warn("An endpoint could not go back to "+wentBackTo(load)+", the next try is in a few minutes",
			"endpoint", endpoint.Name, "model", load.model, "status", answer.Status())
		w.models.GoBackFailed(endpoint)
	case gaveUp || failed:
		w.models.NamedFailed(endpoint, load.model)
		log.Warn("An endpoint could not load a model that was asked for by its name, or has lost it to another at once",
			"endpoint", endpoint.Name, "model", load.model, "status", answer.Status())
	case load.back:
		log.Info("Endpoint has gone back to "+wentBackTo(load), "endpoint", endpoint.Name, "model", load.model)
	}
}

// wentBackTo says in words what an endpoint went back to, for the log.
func wentBackTo(load *ownLoad) string {
	if load.home {
		return "the default model"
	}
	return "the best model that requests needed lately"
}

// end waits for what is running, whose context has ended.
func (w *modelWatch) end() {
	for _, load := range w.running {
		<-load.done
		load.once.End()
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

// nextToGoBack tells the balancer which endpoints could go back, and with what, as a request for
// the default model would find out.
func (a *Application) nextToGoBack(ctx context.Context, models ModelsToLoad, asked ...*domain.Endpoint) balancer.GoingBack {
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
	return models.GoBack(constants.WithModelChoice(ctx, pr.modelChoice()), withoutClientKeys(domain.WithoutPeers(endpoints)), asked...)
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
