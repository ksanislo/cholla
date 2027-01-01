package handlers

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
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
// "" if there is none. A name that is missing has only the client's own.
func (n *modelNaming) wildcardTask(ctx context.Context, name string) string {
	// Another Olla has settled the name already. If its model has gone meanwhile, it can
	// still go elsewhere.
	if n.quality == nil || domain.IsViaOlla(ctx) {
		return ""
	}
	if task := n.quality.patternTask(name); task != "" {
		return task
	}
	if client := domain.ClientFrom(ctx); client != nil && n.quality.rules[client.AnyModel] != nil {
		return client.AnyModel
	}
	return ""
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
	if task == "" || a.knowsName(ctx, named, pr.model) {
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

// withAnyModel names the client's any_model in a body that names no model, and reports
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
		a.logger.Info("Requests without a model go to a task, further ones are not logged", "client", client, "task", task)
	case isNew:
		a.logger.Info("Unknown model name goes to a task, further requests with it are not logged", "client", client, "model", name, "task", task)
	}
	if full {
		a.logger.Warn("Too many unknown model names, new ones are neither logged nor counted", "names", maxWildcardNames)
	}
}
