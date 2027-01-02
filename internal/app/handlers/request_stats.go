package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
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
	if a.requestLog == nil || isOwnRequest(ctx) || !core.Generates(r.Method, r.URL.Path) {
		return ctx, r
	}
	if pr.progress == nil {
		pr.progress = a.requestLog.Begin(a.aboutRequest(ctx, r, pr), constants.GetStickyAffinity(ctx))
	}
	ctx = domain.WithRequestProgress(ctx, pr.progress)
	return ctx, r.WithContext(ctx)
}

func (a *Application) aboutRequest(ctx context.Context, r *http.Request, pr *proxyRequest) domain.RequestAbout {
	about := domain.RequestAbout{
		Started: pr.stats.StartTime, ID: pr.stats.RequestID, Client: pr.client, Model: pr.model, Task: a.taskName(r, pr),
	}
	if rank, _ := constants.GetRequestRank(ctx); rank.Claimed {
		about.Rank = domain.Known(int64(rank.Sent()))
	}
	return about
}

// noteRefused counts a request that no host here can serve. Only the history has it, by the
// reason that decision gives. One from another Olla counts there, where it may go elsewhere.
func (a *Application) noteRefused(r *http.Request, pr *proxyRequest, decision *domain.ModelRoutingDecision) {
	if a.requestLog == nil || isOwnRequest(r.Context()) || domain.IsViaOlla(r.Context()) || !core.Generates(r.Method, r.URL.Path) {
		return
	}
	code := domain.RefusedOther
	switch {
	case pr.paused:
		code = domain.RefusedOnHold
	case decision != nil && decision.Reason != "":
		code = decision.Reason
	}
	a.requestLog.Refuse(a.aboutRequest(r.Context(), r, pr), code)
}

// refusalCode names in one word why Olla itself did not serve a request, or returns "".
func refusalCode(err error) string {
	if refused, ok := errors.AsType[*domain.AdmissionError](err); ok {
		return cmp.Or(refused.Code, domain.RefusedOther)
	}
	if errors.Is(err, core.ErrEndpointsPaused) {
		return domain.RefusedOnHold
	}
	return ""
}

// finishRequest records how a request that was followed has ended.
func (a *Application) finishRequest(ctx context.Context, pr *proxyRequest) {
	if pr.progress == nil {
		return
	}
	a.requestLog.Finish(pr.progress, domain.RequestOutcome{
		Status: pr.upstreamStatus, Failed: pr.abortStream || pr.hadError, ClientGone: ctx.Err() != nil, Refused: pr.refusal,
		ViaOlla: domain.IsViaOlla(ctx),
	})
}

// taskName returns the task or alias that the request asks for, or nothing if it names a
// model.
func (a *Application) taskName(r *http.Request, pr *proxyRequest) string {
	if task := a.taskOf(r, pr); task != nil && task.Name != "" {
		return task.Name
	}
	if resolver := a.naming(r.Context()).resolver; resolver != nil {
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

// hideBehind takes the machines behind the links out of a report, as the endpoints list does
// for the hosts of a peer: a client sees the link, not what answers behind it.
func hideBehind(report *requestStatsResponse) {
	for i := range report.Live {
		report.Live[i].Behind = ""
	}
	for i := range report.Recent {
		report.Recent[i].Behind = ""
	}
	// The kept summaries are shared, so their own copy is taken before it is changed.
	report.Models = slices.Clone(report.Models)
	for i := range report.Models {
		report.Models[i].Behind = ""
	}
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
	if only != nil {
		hideBehind(&report)
	}
	report.Since, report.Limit = log.Since()
	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(report); err != nil {
		a.logger.Error("Failed to encode request stats response", "error", err)
	}
}
