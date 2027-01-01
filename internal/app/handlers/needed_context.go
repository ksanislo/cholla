package handlers

import (
	"context"
	"net/http"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// withNeededContext narrows what choose finds to hosts with enough context, for a request that
// another Olla sent here because of it. That one has promised its client the length and only
// names the model, which a host with less may have as well.
//
// A host that does not say how much it has is good enough only if none here says that it has
// enough: then it was the other's operator who vouched for it, with a context_size.
func (a *Application) withNeededContext(ctx context.Context, pr *proxyRequest, choose func(context.Context) ([]*domain.Endpoint, error)) func(context.Context) ([]*domain.Endpoint, error) {
	tokens := domain.NeededContext(ctx)
	if tokens <= 0 || pr.profile == nil || pr.model == "" {
		return choose
	}
	surely := func(endpoint *domain.Endpoint, model string) bool { return endpoint.ReliableContext(model) >= tokens }
	perhaps := func(endpoint *domain.Endpoint, model string) bool {
		said := endpoint.Availability.ContextOf(model)
		return endpoint.ReliableContext(model) == 0 && (said == 0 || said >= tokens)
	}
	// One that is held or down counts, or a request would go to a worse one meanwhile.
	all, err := choose(domain.WithUnavailableEndpoints(ctx))
	promised := err == nil && len(pr.endpointsFor(all, surely)) > 0
	enough := surely
	if !promised {
		enough = perhaps
	}
	later := promised || err != nil || len(pr.endpointsFor(all, perhaps)) > 0

	return func(ctx context.Context) ([]*domain.Endpoint, error) {
		endpoints, err := choose(ctx)
		if err != nil || len(endpoints) == 0 {
			return endpoints, err
		}
		fit := pr.endpointsFor(endpoints, enough)
		if len(fit) == 0 {
			pr.profile.RoutingDecision = ports.NewRoutingDecision(qualityStrategy, ports.RoutingActionRejected, qualityCodeUnavailable)
			if !later {
				// Waiting would not help.
				pr.profile.RoutingDecision.Reason, pr.profile.RoutingDecision.StatusCode = qualityCodeNoContext, http.StatusNotFound
			}
		}
		return fit, nil
	}
}

// endpointsFor leaves out the models that are not good enough on an endpoint, and the endpoints
// that have no other.
func (pr *proxyRequest) endpointsFor(endpoints []*domain.Endpoint, enough func(endpoint *domain.Endpoint, model string) bool) []*domain.Endpoint {
	choice := pr.modelChoice()
	fit := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		wanted := pr.wantedModels(endpoint)
		models := make([]string, 0, len(wanted))
		for _, model := range wanted {
			if enough(endpoint, model) {
				models = append(models, model)
			}
		}
		if len(models) == 0 {
			continue
		}
		if choice != nil && len(models) < len(wanted) {
			choice.Limit(endpoint.URLString, models)
		}
		fit = append(fit, endpoint)
	}
	return fit
}
