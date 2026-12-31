package handlers

import (
	"context"
	"net/http"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// SetRequestLog wires in the log of what each request took. Without one nothing is recorded.
func (a *Application) SetRequestLog(log *stats.RequestLog) {
	a.requestLog = log
}

// followRequest begins to record a request that is about to be sent to a host. One that is
// refused before that is not recorded, so that a client which repeats a wrong model name
// cannot push out everything else. finishRequest has to follow.
func (a *Application) followRequest(ctx context.Context, r *http.Request, pr *proxyRequest) (context.Context, *http.Request) {
	if a.requestLog == nil || !core.Generates(r.Method, r.URL.Path) {
		return ctx, r
	}
	if pr.progress == nil {
		pr.progress = a.requestLog.Begin(domain.RequestAbout{
			Started: pr.stats.StartTime, ID: pr.stats.RequestID, Client: pr.client, Model: pr.model, Task: a.taskName(r, pr),
		}, constants.GetStickyAffinity(ctx))
	}
	ctx = domain.WithRequestProgress(ctx, pr.progress)
	return ctx, r.WithContext(ctx)
}

// finishRequest records how a request that was followed has ended.
func (a *Application) finishRequest(ctx context.Context, pr *proxyRequest) {
	if pr.progress == nil {
		return
	}
	a.requestLog.Finish(pr.progress, domain.RequestOutcome{
		Status: pr.upstreamStatus, Failed: pr.abortStream || pr.hadError, ClientGone: ctx.Err() != nil,
	})
}

// taskName returns the task or alias that the request asks for, or nothing if it names a
// model.
func (a *Application) taskName(r *http.Request, pr *proxyRequest) string {
	if task := a.taskOf(r, pr); task != nil && task.Name != "" {
		return task.Name
	}
	if resolver := a.naming().resolver; resolver != nil {
		if name, ok := resolver.CanonicalAliasName(pr.model); ok {
			return name
		}
	}
	return ""
}
