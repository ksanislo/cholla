package handlers

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strconv"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// AdmissionStatsFn reports what is running and waiting, for one client or for all when nil.
// ok is false when nothing keeps count.
type AdmissionStatsFn func(ctx context.Context, client *domain.Client) (stats domain.AdmissionStats, ok bool)

// mayWait reports whether the request will wait for a free place. One from another Olla
// does so only if that one asks for it, having no place itself.
func (a *Application) mayWait(ctx context.Context, pr *proxyRequest) bool {
	return a.Config.Proxy.Queue.Enabled && core.Generates(pr.method, pr.targetPath) && !domain.PassesThrough(ctx)
}

// endpointsToWaitFor returns every endpoint that could serve the request, those included
// that are held, loading or down at the moment, because one of them may be the first to
// have a free place. It returns none when there is nothing worth waiting for.
func (a *Application) endpointsToWaitFor(ctx context.Context, pr *proxyRequest, choose func(context.Context) ([]*domain.Endpoint, error)) []*domain.Endpoint {
	if !a.mayWait(ctx, pr) {
		return nil
	}
	if floor := qualityFloorOf(pr.profile); floor != nil && (floor.rule == nil || len(floor.rule.Below) > 0) {
		// Which models may answer depends on which endpoints are up. One that is loading a
		// model is, in a moment, and no other should load the same one meanwhile.
		endpoints, err := choose(domain.WithArrivingEndpoints(ctx))
		endpoints = slices.DeleteFunc(endpoints, (*domain.Endpoint).MayLackModels)
		if err != nil || !slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return e.Availability.Arriving() != "" }) {
			return nil
		}
		return endpoints
	}
	endpoints, err := choose(domain.WithUnavailableEndpoints(ctx))
	if err != nil {
		return nil
	}
	// One that has not said what it has since the start may say while the request waits that it
	// no longer has the model.
	endpoints = slices.DeleteFunc(endpoints, (*domain.Endpoint).MayLackModels)
	// One that is down may stay down for days, so it is no reason to keep a client waiting.
	// Nor is one that would have to load the model and must not.
	if !slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool {
		return e.Status == domain.StatusHealthy &&
			(e.Availability.Paused() != "" || len(e.Availability.Loaded(pr.wantedModels(e))) > 0)
	}) {
		return nil
	}
	return endpoints
}

func setQueueHeaders(w http.ResponseWriter, err *domain.AdmissionError) {
	if err.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(err.RetryAfter.Seconds()))))
	}
	if waited := err.Waited.Milliseconds(); waited > 0 {
		w.Header().Set(constants.HeaderXOllaQueueTime, strconv.FormatInt(waited, 10)+"ms")
	}
	// Not without the mark: a host may have run the request before it had to wait again.
	if err.KeepsTurn && w.Header().Get(constants.HeaderXOllaUnserved) != "" {
		w.Header().Set(constants.HeaderXOllaUnserved, constants.UnservedWaiting)
	}
}

func appendQueueField(fields []any, pr *proxyRequest) []any {
	if pr.stats.QueueMs <= 0 {
		return fields
	}
	return append(fields, "queue_ms", pr.stats.QueueMs)
}

// queueStatsHandler shows a client its own numbers, and everybody's to whoever else may
// read the status API.
func (a *Application) queueStatsHandler(w http.ResponseWriter, r *http.Request) {
	stats := domain.AdmissionStats{Clients: []domain.ClientLoad{}, Endpoints: []domain.EndpointLoad{}}
	if a.admissionStatsFn != nil {
		if current, ok := a.admissionStatsFn(r.Context(), domain.ClientFrom(r.Context())); ok {
			stats = current
		}
	}
	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(stats); err != nil {
		a.logger.Error("Failed to encode queue stats response", "error", err)
	}
}
