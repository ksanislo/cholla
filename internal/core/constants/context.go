package constants

import (
	"context"

	"github.com/thushan/olla/internal/core/domain"
)

// contextKey is a private type for context keys to prevent collisions with other packages.
// Storage role only; never used as a slog or metadata key. Where a key's spelling also
// serves such a role, a separate untyped string constant keeps it (see SlogRequestIdKey
// and InspectionMetaModelAliasMapKey).
type contextKey string

const (
	// ContextRoutePrefixKey carries the prefix a registered route strips from the
	// request path before forwarding. The "route_prefix" spelling also serves as
	// the proxy Configuration's path-prefix sentinel default (proxy package);
	// that role is a plain string on purpose and is never used as a context key.
	ContextRoutePrefixKey = contextKey("route_prefix") // injected into the context to allow stripping prefixes for proxy calls

	// ContextRequestIdKey is generated per proxy-handler request. The middleware
	// package keeps its own typed "request_id" key; the two are distinct context
	// slots and are deliberately not merged. The log-record role of the same
	// spelling is SlogRequestIdKey.
	ContextRequestIdKey    = contextKey("request_id")    // generated each proxy_handler request for the request ID
	ContextRequestTimeKey  = contextKey("request_time")  // generated each proxy_handler request to track the time taken for the request
	ContextOriginalPathKey = contextKey("original_path") // original path before any modifications, useful for logging/debugging
	ContextKeyStream       = contextKey("stream")        // indicates whether the response should be streamed or buffered
	ContextProviderTypeKey = contextKey("provider_type") // the provider type for the request, used for routing and load balancing

	// SlogRequestIdKey is the log-record role of "request_id": the key the styled
	// loggers and the logging middleware attach request IDs under. slog keys are
	// plain strings, so this stays untyped and is never used for context storage.
	SlogRequestIdKey = "request_id"

	// ContextModelKey carries the resolved model name through the proxy pipeline.
	// Using a typed key prevents accidental collisions with plain-string keys from
	// third-party middleware that might also use "model".
	ContextModelKey = contextKey("model")

	// Sticky session context keys — set by the handler before balancer selection
	// and read back after to surface affinity decisions in response headers.
	ContextStickyKeyKey       = contextKey("sticky-key")        // computed affinity key for this request
	ContextStickyKeySourceKey = contextKey("sticky-key-source") // which source produced the key
	ContextStickyLookupKey    = contextKey("sticky-lookup")     // []string of keys an existing pin may be under
	// ContextStickyAlsoKey holds the second key a pin is recorded under, and its source.
	ContextStickyTagsKey    = contextKey("sticky-tags")
	ContextStickyAlsoKey    = contextKey("sticky-also")
	ContextStickyOutcomeKey = contextKey("sticky-outcome") // *StickyOutcome written by the wrapper

	// ContextRequestRankKey carries the domain.RequestRank the balancer routes by. It is
	// absent when rank routing is off.
	ContextRequestRankKey = contextKey("request-rank")

	// ContextModelAliasMapKey stores a map[string]string of endpoint URL → actual model name
	// when a model alias is resolved, allowing the proxy to rewrite the model name in the
	// request body to match what the selected backend expects. The profile InspectionMeta
	// role of the same spelling is InspectionMetaModelAliasMapKey.
	ContextModelAliasMapKey = contextKey("model_alias_map")

	// InspectionMetaModelAliasMapKey is the profile InspectionMeta role of
	// "model_alias_map": the alias handler stores the endpoint→model rewrite map
	// under this string and the translation handler loads it before installing
	// the map in the context under ContextModelAliasMapKey. InspectionMeta is
	// string-keyed, so this stays untyped and is never used for context storage.
	InspectionMetaModelAliasMapKey = "model_alias_map"

	// ContextModelChoiceKey stores the *domain.ModelChoice of a request that more than one
	// model may answer. It takes precedence over the alias map, which names only the first
	// candidate per endpoint.
	ContextModelChoiceKey = contextKey("model_choice")

	// InspectionMetaModelChoiceKey is where routing leaves the ModelChoice in the profile
	// until the proxy context is built.
	InspectionMetaModelChoiceKey = "model_choice"

	// ContextEndpointPathMapKey stores a map[string]string of endpoint URL to the request path
	// that endpoint serves, for requests a translator rewrote to a path that not every backend
	// mounts at the same place (DMR serves /engines/v1/chat/completions, not /v1/...). The
	// proxy builds each attempt's URL from it, so failover across mixed backends stays correct.
	ContextEndpointPathMapKey = contextKey("endpoint-path-map")

	// ContextCanonicalModelKey carries the native name a bare Ollama model name resolved to
	// (see core.CanonicalModel), so stats aggregate under one row. It is never used to
	// rewrite the forwarded request: the client's spelling is what the backend receives.
	ContextCanonicalModelKey = contextKey("canonical-model")

	// ContextHostChoiceKey carries the *domain.HostChoice that routing fills when it chose a
	// host for a reason of its own, which the answer then names. Only the urgent requests get
	// one, so that the others pay nothing for it.
	ContextHostChoiceKey = contextKey("host-choice")

	// ContextInputTokensKey carries a prompt token estimate through the translation
	// pipeline so the streaming translator can populate input_tokens in message_start
	// before the upstream usage chunk arrives (which only comes at the end of the stream).
	ContextInputTokensKey = contextKey("input-tokens")
)

// WithRoutePrefix installs the prefix a registered route strips from the
// request path before forwarding. Writers are the route registry, the provider
// handler and tests; the reader is util.StripRoutePrefix.
func WithRoutePrefix(ctx context.Context, prefix string) context.Context {
	return context.WithValue(ctx, ContextRoutePrefixKey, prefix)
}

// WithStickyOutcome installs the sticky-session outcome slot the handler
// allocates and the balancer wrapper fills before Select() returns. The value
// type is the domain type; balancer.StickyOutcome is an alias of it.
func WithStickyOutcome(ctx context.Context, outcome *domain.StickyOutcome) context.Context {
	return context.WithValue(ctx, ContextStickyOutcomeKey, outcome)
}

// GetStickyOutcome reads the sticky-session outcome slot. ok reports the
// slot's presence, not the pointer's non-nilness; callers that care check both.
func GetStickyOutcome(ctx context.Context) (*domain.StickyOutcome, bool) {
	outcome, ok := ctx.Value(ContextStickyOutcomeKey).(*domain.StickyOutcome)
	return outcome, ok
}

// WithHostChoice installs the slot where routing names the host it chose and why. Nothing is
// installed for a request that no host would be chosen for any other reason than the order of
// the day, so that those requests allocate nothing for it.
func WithHostChoice(ctx context.Context) context.Context {
	rank, ok := GetRequestRank(ctx)
	if !ok || rank.Rank < domain.UrgentRank {
		return ctx
	}
	return context.WithValue(ctx, ContextHostChoiceKey, &domain.HostChoice{})
}

// GetHostChoice reads the slot that routing names its choice in, or nil.
func GetHostChoice(ctx context.Context) *domain.HostChoice {
	choice, _ := ctx.Value(ContextHostChoiceKey).(*domain.HostChoice)
	return choice
}

// WithStickyAffinity installs the affinity the balancer wrapper pins by.
func WithStickyAffinity(ctx context.Context, affinity domain.StickyAffinity) context.Context {
	ctx = context.WithValue(ctx, ContextStickyKeyKey, affinity.Key)
	ctx = context.WithValue(ctx, ContextStickyKeySourceKey, affinity.Source)
	if affinity.Lookup != nil {
		ctx = context.WithValue(ctx, ContextStickyLookupKey, affinity.Lookup)
	}
	if affinity.Also != "" {
		ctx = context.WithValue(ctx, ContextStickyAlsoKey, stickyAlso{affinity.Also, affinity.AlsoSource, affinity.AlsoFirst})
	}
	if len(affinity.Tags) > 0 {
		ctx = context.WithValue(ctx, ContextStickyTagsKey, affinity.Tags)
	}
	return ctx
}

type stickyAlso struct {
	key, source string
	first       bool
}

// GetStickyAffinity reads the affinity for this request; absent slots read as zero.
func GetStickyAffinity(ctx context.Context) domain.StickyAffinity {
	lookup, _ := ctx.Value(ContextStickyLookupKey).([]string)
	also, _ := ctx.Value(ContextStickyAlsoKey).(stickyAlso)
	tags, _ := ctx.Value(ContextStickyTagsKey).([]string)
	return domain.StickyAffinity{
		Key:        GetStickyKey(ctx),
		Source:     GetStickyKeySource(ctx),
		Lookup:     lookup,
		Also:       also.key,
		AlsoSource: also.source,
		AlsoFirst:  also.first,
		Tags:       tags,
	}
}

// GetStickyKey reads the computed affinity key for this request; an absent
// slot reads as the empty string, which callers already treat as "no key".
func GetStickyKey(ctx context.Context) string {
	key, _ := ctx.Value(ContextStickyKeyKey).(string)
	return key
}

// GetStickyKeySource reads which source produced the affinity key; an absent
// slot reads as the empty string.
func GetStickyKeySource(ctx context.Context) string {
	source, _ := ctx.Value(ContextStickyKeySourceKey).(string)
	return source
}

// WithRequestRank installs the rank the balancer routes this request by.
func WithRequestRank(ctx context.Context, rank domain.RequestRank) context.Context {
	return context.WithValue(ctx, ContextRequestRankKey, rank)
}

// GetRequestRank reads the request's rank; ok is false when rank routing is off.
func GetRequestRank(ctx context.Context) (domain.RequestRank, bool) {
	rank, ok := ctx.Value(ContextRequestRankKey).(domain.RequestRank)
	return rank, ok
}

// WithModelAliasMap installs the endpoint→model rewrite map for the selected
// backend, loaded by the translation handler from the profile's InspectionMeta.
func WithModelAliasMap(ctx context.Context, aliasMap map[string]string) context.Context {
	return context.WithValue(ctx, ContextModelAliasMapKey, aliasMap)
}

// GetModelAliasMap reads the endpoint→model rewrite map.
func GetModelAliasMap(ctx context.Context) (map[string]string, bool) {
	aliasMap, ok := ctx.Value(ContextModelAliasMapKey).(map[string]string)
	return aliasMap, ok
}

// WithModelChoice installs the models each endpoint may answer this request with.
func WithModelChoice(ctx context.Context, choice *domain.ModelChoice) context.Context {
	return context.WithValue(ctx, ContextModelChoiceKey, choice)
}

// GetModelChoice reads the request's model choice, or nil when it names one model.
func GetModelChoice(ctx context.Context) *domain.ModelChoice {
	choice, _ := ctx.Value(ContextModelChoiceKey).(*domain.ModelChoice)
	return choice
}

// GetEndpointModel returns the model name to send to an endpoint in place of the
// requested one. ok is false when the request goes there with its own model name.
func GetEndpointModel(ctx context.Context, endpointURL string) (model string, ok bool) {
	if choice := GetModelChoice(ctx); choice != nil {
		if model, ok = choice.Model(endpointURL); ok {
			return model, true
		}
	}
	aliasMap, _ := GetModelAliasMap(ctx)
	model, ok = aliasMap[endpointURL]
	return model, ok
}

// GetModel reads the resolved model name the proxy pipeline carries for
// header setting and stats.
func GetModel(ctx context.Context) (string, bool) {
	model, ok := ctx.Value(ContextModelKey).(string)
	return model, ok
}

// GetEndpointPathMap reads the endpoint URL → served request path map the
// proxy builds each failover attempt's URL from.
func GetEndpointPathMap(ctx context.Context) (map[string]string, bool) {
	paths, ok := ctx.Value(ContextEndpointPathMapKey).(map[string]string)
	return paths, ok
}

// GetInputTokens reads the prompt token estimate the streaming translator
// seeds input_tokens from.
func GetInputTokens(ctx context.Context) (int, bool) {
	estimate, ok := ctx.Value(ContextInputTokensKey).(int)
	return estimate, ok
}
