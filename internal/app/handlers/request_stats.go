package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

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
// refused before that is not recorded, nor is one that the queue refuses, so that a client which repeats a wrong model name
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

// How many ended requests are listed, unless ?recent= asks for another number.
const (
	defaultRecentRequests = 50
	maxRecentRequests     = 500
)

// requestStatsResponse is the answer of /internal/stats/requests.
type requestStatsResponse struct {
	// Since is when this Olla began to count, and Limit how many requests it remembers at
	// most, of all clients together.
	Since  time.Time              `json:"since"`
	Live   []stats.LiveRequest    `json:"live"`
	Recent []domain.RequestRecord `json:"recent"`
	stats.RequestSummaries
	Limit int `json:"limit"`
}

// requestStatsHandler shows a client its own requests, and everybody's to whoever else may
// read the status API.
func (a *Application) requestStatsHandler(w http.ResponseWriter, r *http.Request) {
	recent := defaultRecentRequests
	if asked := r.URL.Query().Get("recent"); asked != "" {
		n, err := strconv.Atoi(asked)
		if err != nil || n < 0 || n > maxRecentRequests {
			http.Error(w, "recent must be a number from 0 to "+strconv.Itoa(maxRecentRequests), http.StatusBadRequest)
			return
		}
		recent = n
	}
	var only *string
	if client := domain.ClientFrom(r.Context()); client != nil {
		only = &client.Name
	}
	log := a.requestLog
	if log == nil {
		log = stats.NewRequestLog() // an empty one has the same form
	}
	report := requestStatsResponse{Live: log.Live(only), RequestSummaries: log.KeptSummaries(only), Recent: log.Recent(only, recent)}
	report.Since, report.Limit = log.Since()
	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(report); err != nil {
		a.logger.Error("Failed to encode request stats response", "error", err)
	}
}
