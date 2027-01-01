package handlers

import (
	"cmp"
	"context"
	"hash"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	// Clients choose the names, so what is kept of them has to be bounded.
	maxWildcardNames      = 256
	maxWildcardNameLength = 128
)

// chatPathEnds end the paths that a chat model can answer. Anything else, such as embeddings,
// must not reach one because of a wildcard.
var chatPathEnds = []string{
	"/completions", "/completion", "/chat/completions/vision", "/v1/responses", "/v1/messages",
	"/v1/messages/count_tokens", "/api/chat", "/api/generate", "/api/v1/chat",
}

func isChatPath(path string) bool {
	return slices.ContainsFunc(chatPathEnds, func(end string) bool { return strings.HasSuffix(path, end) })
}

// taskPattern is an alias that ends in *.
type taskPattern struct {
	prefix string // lowercase
	task   string
}

// wildcardTask returns the task that stands in for name, which means nothing by itself, or
// "" if there is none. What is meant for fewer requests comes first: a pattern for the name, the
// client's own any_model, the default model. The last may also be an alias.
func (n *modelNaming) wildcardTask(ctx context.Context, name string) string {
	// Another Olla has settled the name already. If its model has gone meanwhile, it can
	// still go elsewhere.
	if domain.IsViaOlla(ctx) {
		return ""
	}
	if n.quality == nil {
		return n.fallback
	}
	if task := n.quality.patternTask(name); task != "" {
		return task
	}
	if client := domain.ClientFrom(ctx); client != nil && n.quality.rules[client.AnyModel] != nil {
		return client.AnyModel
	}
	return n.fallback
}

// patternTask returns the task with the longest pattern that name fits, or "".
func (q *qualityRanking) patternTask(name string) string {
	name = strings.ToLower(name)
	for _, pattern := range q.patterns {
		if strings.HasPrefix(name, pattern.prefix) {
			return pattern.task
		}
	}
	return ""
}

// settleName replaces a model name that nothing here knows by the task that a wildcard gives
// it, so that from here on the request is one for that task.
func (a *Application) settleName(r *http.Request, pr *proxyRequest) {
	if pr.profile == nil || r.Method != http.MethodPost || a.modelRegistry == nil {
		return
	}
	ctx, chat := r.Context(), isChatPath(pr.targetPath)
	named := a.naming(ctx)
	if pr.model == "" {
		if !chat || named.wildcardTask(ctx, "") == "" {
			return
		}
		body, added := a.withAnyModel(ctx, a.bufferBody(r))
		if added {
			r.Body = core.NewBufferedBody(body, r.Body)
			r.ContentLength = int64(len(body))
		}
		// The inspector gives up on a name behind a very long prompt.
		name := gjson.GetBytes(body, "model")
		if name.Type != gjson.String {
			return
		}
		pr.setModel(strings.TrimSpace(name.Str))
	}
	task := named.wildcardTask(ctx, pr.model)
	if task == "" || a.turnsOutKnown(ctx, named, pr) {
		return
	}
	if !chat {
		pr.notForTask = true
		return
	}
	a.noteWildcard(ctx, pr.model, task)
	pr.setModel(task)
}

func (pr *proxyRequest) setModel(name string) {
	pr.model, pr.stats.Model, pr.profile.ModelName = name, name, name
}

// turnsOutKnown is knowsName. But while a host that may have the model has not been asked yet,
// which is so for the first moments after the start, it waits for that a while.
func (a *Application) turnsOutKnown(ctx context.Context, named *modelNaming, pr *proxyRequest) bool {
	held := a.holdBody(pr)
	defer held.release()
	for deadline := time.Now().Add(firstLookWait); ; time.Sleep(firstLookPoll) {
		// Before the look at what is known, or one that is asked in between would be missed.
		more := a.mayBeElsewhere(ctx, pr)
		if a.knowsName(ctx, named, pr.model) {
			return true
		}
		if !more || ctx.Err() != nil || time.Now().After(deadline) || !held.mayWait() {
			return false
		}
	}
}

// mayBeElsewhere reports whether a host that may have the request's model is about to be asked
// for the first time. What one had before the start is known, and one that is off says nothing.
func (a *Application) mayBeElsewhere(ctx context.Context, pr *proxyRequest) bool {
	if a.repository == nil {
		return false
	}
	endpoints, err := a.repository.GetAll(a.present(ctx))
	return err == nil && slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool {
		return e.Availability.FirstLookPending() && e.Availability.RememberedFrom().IsZero() &&
			(e.LastChecked.IsZero() || e.Status.IsRoutable()) && e.Availability.MayStillHave([]string{pr.model}, pr.stats.StartTime)
	})
}

// severalModels reports whether a chat that names no model could be answered by more than one,
// so that to pick any would be a guess.
func (a *Application) severalModels(ctx context.Context, pr *proxyRequest, endpoints []*domain.Endpoint) bool {
	if pr.model != "" || pr.method != http.MethodPost || !isChatPath(pr.targetPath) || a.modelRegistry == nil || domain.IsViaOlla(ctx) {
		return false
	}
	nameless := a.namelessCandidates(ctx, pr)
	first := ""
	for _, endpoint := range endpoints {
		models, err := a.modelRegistry.GetModelsForEndpoint(ctx, endpoint.URLString)
		if err != nil {
			continue
		}
		known := endpoint.Availability.ModelNames()
		for _, model := range models {
			if model.NameOnly || !nameless(model.Name) {
				continue
			}
			name := config.QualityModelKey(known.Of(model.Name))
			if first == "" {
				first = name
			} else if name != first {
				return true
			}
		}
	}
	return false
}

// namelessCandidates tells which models could answer a chat that names none: those that can do
// what it needs, as far as that is known, and that answer chats at all.
func (a *Application) namelessCandidates(ctx context.Context, pr *proxyRequest) func(model string) bool {
	names := func(models []*domain.UnifiedModel) map[string]struct{} {
		listed := make(map[string]struct{})
		for _, model := range models {
			for i := range model.SourceEndpoints {
				listed[strings.ToLower(model.SourceEndpoints[i].NativeName)] = struct{}{}
			}
		}
		return listed
	}
	if pr.profile != nil && pr.profile.ModelCapabilities != nil {
		needs := a.extractRequiredCapabilities(pr.profile.ModelCapabilities)
		if able := names(slices.Collect(maps.Values(a.modelsCapableOf(needs, a.logger)))); len(able) > 0 {
			return func(model string) bool { _, ok := able[strings.ToLower(model)]; return ok }
		}
	}
	var others []*domain.UnifiedModel
	for _, kind := range []string{"embeddings", "rerank", "classification"} {
		models, err := a.modelRegistry.GetModelsByCapability(ctx, kind)
		if err != nil {
			continue
		}
		others = append(others, slices.DeleteFunc(slices.Clone(models), func(m *domain.UnifiedModel) bool {
			return slices.ContainsFunc(m.Capabilities, func(c string) bool { return c == "chat" || c == "text-generation" })
		})...)
	}
	silent := names(others)
	return func(model string) bool { _, ok := silent[strings.ToLower(model)]; return !ok }
}

// withAnyModel names the client's any_model, or the default model, in a body that names no model, and reports
// whether it did.
func (a *Application) withAnyModel(ctx context.Context, body []byte) ([]byte, bool) {
	task := a.naming(ctx).wildcardTask(ctx, "")
	if task == "" || !util.ValidJSON(body) || !gjson.ParseBytes(body).IsObject() {
		return body, false
	}
	model := gjson.GetBytes(body, "model")
	if model.Type != gjson.Null && (model.Type != gjson.String || strings.TrimSpace(model.Str) != "") {
		return body, false
	}
	a.noteWildcard(ctx, "", task)
	return core.WithModel(body, task), true
}

// knowsName reports whether name means something without a wildcard: a task, an alias, a
// level, or a model on a host that the client may use, even if that host is away.
func (a *Application) knowsName(ctx context.Context, named *modelNaming, name string) bool {
	if _, isClass := config.CutQualityClass(name); isClass || named.levelRuleFor(ctx, name) != nil {
		return true
	}
	if named.resolver != nil && named.resolver.IsAlias(name) {
		return true
	}
	endpoints, err := a.modelRegistry.GetEndpointsForModel(ctx, name)
	if err != nil {
		return ctx.Err() != nil
	}
	visible, err := a.visibleEndpointURLs(ctx)
	if err != nil {
		return true
	}
	if visible != nil {
		endpoints = domain.VisibleEndpointURLs(domain.WithVisibleEndpoints(ctx, visible), endpoints)
	}
	return len(endpoints) > 0
}

// UnknownNames says what becomes of chats with a name that nothing here knows, or without one.
type UnknownNames struct {
	// AnsweredBy is the task, alias or model that answers them, or empty if nothing does.
	AnsweredBy string `json:"answered_by,omitempty"`
	// Names are those that were used since the start, with what answered them.
	Names []WildcardName `json:"names,omitempty"`
	// Unavailable is set if no host has a model for AnsweredBy.
	Unavailable bool `json:"unavailable,omitempty"`
}

func (a *Application) unknownNames(ctx context.Context) *UnknownNames {
	named := a.naming(ctx)
	unknown := &UnknownNames{AnsweredBy: named.fallback, Names: a.wildcards.list()}
	if named.fallback == "" || a.modelRegistry == nil {
		return unknown
	}
	models := named.modelsNamed(named.fallback)
	unknown.Unavailable = !slices.ContainsFunc(models, func(model string) bool {
		endpoints, err := a.modelRegistry.GetEndpointsForModel(ctx, model)
		return err != nil || len(endpoints) > 0
	})
	if named.fallback == config.DefaultModelName && len(models) > 0 && !named.isTask(named.fallback) {
		unknown.AnsweredBy = models[0]
	}
	return unknown
}

// isTask reports whether name stands for a task of the ranking file.
func (n *modelNaming) isTask(name string) bool {
	if n.quality == nil {
		return false
	}
	rule := n.quality.rules[name]
	if rule == nil {
		return false
	}
	_, ok := n.quality.ranking.Tasks[rule.Task.Name]
	return ok
}

func hashUnknownNames(h hash.Hash, unknown *UnknownNames) {
	if unknown == nil {
		return
	}
	hashEtagString(h, unknown.AnsweredBy+strconv.FormatBool(unknown.Unavailable))
	for i := range unknown.Names {
		hashEtagString(h, unknown.Names[i].Name)
		hashEtagInt64(h, unknown.Names[i].Requests)
	}
}

// WildcardName is a name that nothing here knows and a task answered for.
type WildcardName struct {
	Client string `json:"client,omitempty"`
	// Name is empty for requests without a model.
	Name     string `json:"name"`
	Task     string `json:"task"`
	Requests int64  `json:"requests"`
}

// wildcardLog remembers which unknown names were asked for, so that an owner can see what
// the programs want.
type wildcardLog struct {
	names map[[2]string]*WildcardName // by client and name
	mu    sync.Mutex
}

// add counts a request. It reports whether the name is new, and whether it was the last one
// that there is room for.
func (l *wildcardLog) add(client, name, task string) (isNew, full bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := [2]string{client, name}
	if known := l.names[key]; known != nil {
		known.Requests++
		known.Task = task
		return false, false
	}
	if len(l.names) >= maxWildcardNames {
		return false, false
	}
	if l.names == nil {
		l.names = make(map[[2]string]*WildcardName)
	}
	l.names[key] = &WildcardName{Client: client, Name: name, Task: task, Requests: 1}
	return true, len(l.names) == maxWildcardNames
}

func (l *wildcardLog) list() []WildcardName {
	l.mu.Lock()
	defer l.mu.Unlock()
	names := make([]WildcardName, 0, len(l.names))
	for _, name := range l.names {
		names = append(names, *name)
	}
	slices.SortFunc(names, func(x, y WildcardName) int {
		return cmp.Or(cmp.Compare(x.Client, y.Client), cmp.Compare(x.Name, y.Name))
	})
	return names
}

func (a *Application) noteWildcard(ctx context.Context, name, task string) {
	name = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, name)
	if len(name) > maxWildcardNameLength {
		name = strings.ToValidUTF8(name[:maxWildcardNameLength], "")
	}
	client := ""
	if c := domain.ClientFrom(ctx); c != nil {
		client = c.Name
	}
	isNew, full := a.wildcards.add(client, name, task)
	switch {
	case isNew && name == "":
		a.logger.Info("Requests without a model are answered as another name, further ones are not logged", "client", client, "as", task)
	case isNew:
		a.logger.Info("Unknown model name is answered as another name, further requests with it are not logged", "client", client, "model", name, "as", task)
	}
	if full {
		a.logger.Warn("Too many unknown model names, new ones are neither logged nor counted", "names", maxWildcardNames)
	}
}
