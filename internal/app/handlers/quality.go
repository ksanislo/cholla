package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/adapter/translator"
	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

const (
	qualityStrategy        = "quality"
	qualityUnranked        = "unranked"
	qualityCodeUnknownTier = "unknown_quality_tier"
	qualityCodeUnavailable = "quality_unavailable"
	qualityCodeNoContext   = "context_unavailable"

	// inspectionMetaQualityFloor carries the parsed *qualityFloor to endpoint filtering.
	inspectionMetaQualityFloor = "quality_floor"
)

// qualityRanking answers requests for "at least this tier" from the configured ranking.
// Ranks count down from the best tier at 0.
type qualityRanking struct {
	tierRank  map[string]int               // by lowercased tier name
	modelRank map[string]int               // by config.QualityModelKey
	rules     map[string]*config.LevelRule // by task name and alias
	patterns  []taskPattern                // aliases that end in *, the longest first
	ranking   *config.ModelRanking
	policy    config.QualityConfig
	tiers     []config.QualityTier
}

// qualityFloor is what one request asked for.
type qualityFloor struct {
	// ranking is the one the rest was read from. Another may come into force meanwhile.
	ranking *qualityRanking
	// rule is set for a name that means "this model or a better one".
	rule *config.LevelRule
	// noThinking reports whether the request asks model not to think; nil if that makes no
	// difference.
	noThinking func(model string) bool
	// kept is the model that the conversation has had so far.
	kept string
	// preferred are ranked models the client named, in its order of preference.
	preferred []string
	// needs is what the request needs of the model, read only for a rule.
	needs []string
	rank  int
	// asked is the tier that the client itself asked for, or the worst one.
	asked int
	// named is set if the rule is for a model that the request names itself, which comes first.
	named bool
}

// newQualityRanking returns nil when there is no ranking.
func newQualityRanking(ranking *config.ModelRanking, policy config.QualityConfig) *qualityRanking {
	if ranking == nil {
		return nil
	}
	q := &qualityRanking{
		tierRank:  make(map[string]int, len(ranking.Tiers)),
		modelRank: ranking.Ranks(),
		rules:     make(map[string]*config.LevelRule, len(ranking.Tasks)),
		ranking:   ranking,
		tiers:     ranking.Tiers,
		policy:    policy,
	}
	for rank, tier := range ranking.Tiers {
		q.tierRank[strings.ToLower(tier.Name)] = rank
		if ranking.Source != "" {
			for _, model := range tier.Models {
				q.tierRank[strings.ToLower(model)] = rank
			}
		}
	}
	for name, task := range ranking.Tasks {
		rule := ranking.Rule(task)
		rule.Task.Name = name
		q.rules[name] = rule
		for _, alias := range task.Aliases {
			if prefix, ok := config.AliasPrefix(alias); ok {
				q.patterns = append(q.patterns, taskPattern{prefix: strings.ToLower(prefix), task: name})
			} else {
				q.rules[alias] = rule
			}
		}
	}
	slices.SortFunc(q.patterns, func(x, y taskPattern) int { return cmp.Compare(len(y.prefix), len(x.prefix)) })
	return q
}

// tierOf names the tier a model belongs to.
func (q *qualityRanking) tierOf(model string) string {
	if rank, ok := q.modelRank[config.QualityModelKey(model)]; ok {
		return q.tiers[rank].Name
	}
	return qualityUnranked
}

// ranked returns those of names that have a rank. A single model requested by name
// arrives lowercased, so the ranking's own spelling is what a backend must be sent.
func (q *qualityRanking) ranked(names []string) []string {
	var ranked []string
	for _, name := range names {
		key := config.QualityModelKey(name)
		rank, ok := q.modelRank[key]
		if !ok {
			continue
		}
		models := q.tiers[rank].Models
		if !slices.Contains(models, name) {
			name = models[slices.IndexFunc(models, func(m string) bool { return config.QualityModelKey(m) == key })]
		}
		ranked = append(ranked, name)
	}
	return ranked
}

// models lists the models of tiers best to worst, starting with the preferred ones
// that belong to any of them.
func (q *qualityRanking) models(best, worst int, preferred []string) []string {
	var models []string
	for _, name := range preferred {
		if rank := q.modelRank[config.QualityModelKey(name)]; rank >= best && rank <= worst {
			models = append(models, name)
		}
	}
	for _, tier := range q.tiers[best : worst+1] {
		models = append(models, tier.Models...)
	}
	return models
}

// readQualityFloor finds the minimum tier a request asks for, by model name or header,
// and leaves it in the profile for filterEndpointsByProfile. An unknown tier is an
// error: ignoring it would silently serve less than the client required.
//
// A header on a model without a rank changes nothing. Such a model answers only when it
// is asked for by name, and clients that set the header on every request must not have
// their embedding calls answered by a chat model.
func (a *Application) readQualityFloor(r *http.Request, pr *proxyRequest) error {
	a.settleName(r, pr)
	if pr.profile == nil || pr.model == "" {
		return nil
	}
	named := a.naming(r.Context())
	quality := named.quality
	var wanted []string
	if tier := strings.TrimSpace(r.Header.Get(constants.HeaderXOllaMinQuality)); tier != "" {
		wanted = append(wanted, tier)
	}
	classTier, isClass := config.CutQualityClass(pr.model)
	// Without a ranking "min:" is not special, so a model that has such a name still works.
	isClass = isClass && quality != nil
	if isClass {
		wanted = append(wanted, classTier)
	}
	var rule *config.LevelRule
	if !isClass {
		rule = named.levelRuleFor(pr.model)
	}
	floor := &qualityFloor{ranking: quality}
	// A header says itself how good the answer has to be.
	if rule == nil && len(wanted) == 0 && isChatPath(pr.targetPath) {
		rule = named.betterRuleFor(r.Context(), pr.model)
		floor.named = rule != nil
	}
	if len(wanted) == 0 && rule == nil {
		return nil
	}

	for i, tier := range wanted {
		rank, ok := quality.rankOf(tier)
		if !ok {
			return quality.unknownTierError(tier)
		}
		// Asked for in both places, the stricter one wins.
		if i == 0 || rank < floor.rank {
			floor.rank = rank
		}
	}

	switch {
	case rule != nil:
		// The header can only ask for more.
		floor.asked = len(quality.tiers)
		if len(wanted) > 0 {
			floor.asked = floor.rank
		}
		if own := quality.worstRank(rule.Models); len(wanted) == 0 || own < floor.rank {
			floor.rank = own
		}
		floor.rule, floor.needs = rule, a.needsOf(r, quality.ranking.Lacks)
		floor.noThinking = a.noThinkingFor(r, rule.Task)
	case isClass:
		// One spelling, so every turn of a conversation gets the same sticky key.
		pr.model = config.QualityClassPrefix + quality.tiers[floor.rank].Name
		pr.stats.Model = pr.model
		pr.profile.ModelName = pr.model
	default:
		floor.preferred = quality.ranked(named.modelsNamed(pr.model))
		if len(floor.preferred) == 0 {
			return nil
		}
	}
	pr.profile.SetInspectionMeta(inspectionMetaQualityFloor, floor)
	return nil
}

func (q *qualityRanking) rankOf(tier string) (int, bool) {
	if q == nil {
		return 0, false
	}
	rank, ok := q.tierRank[strings.ToLower(tier)]
	return rank, ok
}

func (q *qualityRanking) unknownTierError(tier string) error {
	if q == nil {
		return fmt.Errorf("unknown quality tier %q: no quality tiers are configured", tier)
	}
	names := make([]string, 0, len(q.tiers))
	for _, t := range q.tiers {
		names = append(names, t.Name)
	}
	return fmt.Errorf("unknown quality tier %q: expected one of %s", tier, strings.Join(names, ", "))
}

// modelsNamed expands an alias to its members; any other name stands for itself.
func (n *modelNaming) modelsNamed(name string) []string {
	if n.resolver != nil {
		if members := n.resolver.GetActualModels(name); len(members) > 0 {
			return members
		}
	}
	return []string{name}
}

func qualityFloorOf(profile *domain.RequestProfile) *qualityFloor {
	if profile == nil || profile.InspectionMeta == nil {
		return nil
	}
	raw, _ := profile.InspectionMeta.Load(inspectionMetaQualityFloor)
	floor, _ := raw.(*qualityFloor)
	return floor
}

// resolveQualityEndpoints narrows candidates, which are healthy, to those with a model
// at or above the floor, or applies the degrade policy when there are none. Which of an
// endpoint's models answers is left to the balancer, which knows what is loaded.
func (a *Application) resolveQualityEndpoints(ctx context.Context, profile *domain.RequestProfile, floor *qualityFloor, candidates []*domain.Endpoint, log logger.StyledLogger) []*domain.Endpoint {
	if floor.rule != nil {
		return a.resolveLevelEndpoints(ctx, profile, floor, candidates, log)
	}
	q := floor.ranking
	minimum := q.tiers[floor.rank].Name

	route := func(models []string, action, reason string) []*domain.Endpoint {
		endpointModels := registry.ModelCandidates(ctx, models, a.modelRegistry, log)
		endpoints := endpointsWithModels(candidates, endpointModels)
		if len(endpoints) == 0 {
			return nil
		}
		var degraded map[string]string
		if action == ports.RoutingActionFallback {
			degraded = make(map[string]string, len(models))
			for _, model := range models {
				degraded[model] = "min=" + minimum + " got=" + q.tierOf(model)
			}
		}
		storeModelChoice(profile, domain.NewModelChoice(endpointModels, degraded))
		profile.RoutingDecision = ports.NewRoutingDecision(qualityStrategy, action, reason)
		log.Debug("Quality floor resolved",
			"minimum", minimum,
			"action", action,
			"matched_endpoints", len(endpoints),
			"total_candidates", len(candidates))
		return endpoints
	}

	if endpoints := route(q.models(0, floor.rank, floor.preferred), ports.RoutingActionRouted, "quality_floor_met"); endpoints != nil {
		return endpoints
	}

	switch q.policy.Degrade {
	case config.QualityDegradeReject:
	case config.QualityDegradeFallback:
		if endpoints := route(a.naming(ctx).modelsNamed(q.policy.FallbackModel), ports.RoutingActionFallback, "quality_fallback_model"); endpoints != nil {
			return endpoints
		}
	default:
		for rank := floor.rank + 1; rank < len(q.tiers); rank++ {
			if endpoints := route(q.models(rank, rank, floor.preferred), ports.RoutingActionFallback, "quality_degraded"); endpoints != nil {
				return endpoints
			}
		}
	}

	profile.RoutingDecision = ports.NewRoutingDecision(qualityStrategy, ports.RoutingActionRejected, qualityCodeUnavailable)
	return []*domain.Endpoint{}
}

// admitQualityFloor reads the floor on proxy routes. It answers the request and returns
// false when the floor is invalid.
func (a *Application) admitQualityFloor(w http.ResponseWriter, r *http.Request, pr *proxyRequest) bool {
	err := a.readQualityFloor(r, pr)
	if err == nil {
		return true
	}
	a.logRequestStart(pr, 0)
	a.logRequestRejected(pr, http.StatusBadRequest, qualityCodeUnknownTier)
	writeAPIError(w, pr.targetPath, http.StatusBadRequest, qualityCodeUnknownTier, err.Error())
	return false
}

// admitTranslatedQualityFloor is admitQualityFloor for translator routes, which have
// their own error format.
func (a *Application) admitTranslatedQualityFloor(w http.ResponseWriter, r *http.Request, pr *proxyRequest, trans translator.RequestTranslator) bool {
	err := a.readQualityFloor(r, pr)
	if err == nil {
		return true
	}
	a.logRequestStart(pr, 0)
	a.logRequestRejected(pr, http.StatusBadRequest, qualityCodeUnknownTier)
	a.respondTranslatorError(w, trans, pr, err, http.StatusBadRequest, true)
	a.recordTranslatorMetrics(trans, pr, constants.TranslatorModeTranslation, constants.FallbackReasonNone)
	return false
}

// qualityUnavailable returns the client-facing error when decision refused a request
// because its quality floor cannot be met, or nil for any other decision.
func qualityUnavailable(decision *domain.ModelRoutingDecision) error {
	if decision == nil || decision.Strategy != qualityStrategy || decision.Action != ports.RoutingActionRejected {
		return nil
	}
	if decision.Reason == qualityCodeNoContext {
		const message = "no host can give this model name the context size it stands for"
		if most := decision.LargestContext; most >= 1024 {
			return fmt.Errorf("%s, the largest is %d (%d tokens)", message, most>>10, most)
		}
		return errors.New(message)
	}
	return errors.New("no healthy endpoint serves a model of the requested quality")
}

type apiErrorDetail struct {
	// OpenAI's schema requires both, with null for nothing.
	Param   *string `json:"param"`
	Code    *string `json:"code"`
	Message string  `json:"message"`
	Type    string  `json:"type"`
}

type apiErrorBody struct {
	Error any `json:"error"`
}

// writeAPIError answers in the error format of the API that path belongs to.
func writeAPIError(w http.ResponseWriter, path string, status int, code, message string) {
	if isAnthropicMessagesPath(strings.TrimSuffix(path, "/count_tokens")) {
		_ = anthropic.WriteErrorBody(w, message, status) // as below
		return
	}
	detail := apiErrorDetail{Message: message, Type: "invalid_request_error"}
	if code != "" {
		detail.Code = &code
	}
	if code == constants.RoutingReasonModelNotFound {
		detail.Param = new("model")
	}
	if status >= http.StatusInternalServerError {
		detail.Type = "api_error"
	}
	switch status {
	case http.StatusUnauthorized:
		detail.Type = "authentication_error"
	case http.StatusForbidden:
		detail.Type = "permission_error"
	case http.StatusTooManyRequests:
		detail.Type = "rate_limit_error"
	}

	body := apiErrorBody{Error: &detail}
	if strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/api/v") {
		body.Error = message // Ollama's own API; LM Studio's is /api/v0
	}

	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.WriteHeader(status)
	// The status is already sent; a failed write means the client has gone.
	_ = json.NewEncoder(w).Encode(body)
}
