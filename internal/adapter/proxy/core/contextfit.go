package core

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// opaqueSample is how much of a string is looked at to tell encoded data from text.
	opaqueSample = 256
	// opaqueTokens is the most that one image or other encoded blob counts for.
	opaqueTokens = 1000
)

// fitting leaves out the endpoints whose context is certainly too small, by an estimate that
// errs on the large side. One whose context is not known stays. Where a choice of models is
// left, the same goes for each model.
//
// When nothing is large enough, the largest are kept rather than answering for them. The
// estimate may be wrong, and a backend's own error is one that clients know: agents shorten
// a conversation when they get it.
func (h *RetryHandler) fitting(ctx context.Context, endpoints []*domain.Endpoint, model string, r *http.Request, body []byte) []*domain.Endpoint {
	if h.policy.ContextBytesPerToken <= 0 || len(body) == 0 || !Generates(r.Method, r.URL.Path) {
		return endpoints
	}
	var smallest, largest int64
	for _, endpoint := range endpoints {
		for _, name := range wantedModels(ctx, endpoint, model) {
			if size := contextOf(endpoint, name); size > 0 {
				largest = max(largest, size)
				if smallest == 0 || size < smallest {
					smallest = size
				}
			}
		}
	}
	if smallest == 0 {
		return endpoints
	}

	perToken := h.policy.ContextBytesPerToken
	answer := answerTokens(body)
	need := int64(float64(len(body))/perToken) + answer
	if need > smallest {
		// Reading the body properly is only worth it when it is this long.
		need = int64(textTokens(gjson.ParseBytes(body), perToken)) + answer
	}
	if need <= smallest {
		return endpoints
	}

	mayLoad := nearestLevel(ctx, endpoints, model)
	kept := keepContexts(ctx, endpoints, model, func(size int64) bool { return size == 0 || size >= need })
	if len(kept) == 0 {
		h.logger.Debug("Request looks too long for every endpoint, trying the largest", "estimated_tokens", need, "context", largest)
		kept = keepContexts(ctx, endpoints, model, func(size int64) bool { return size == largest })
		allowNearest(ctx, kept, model, mayLoad)
		return kept
	}
	allowNearest(ctx, kept, model, mayLoad)
	if len(kept) < len(endpoints) {
		h.logger.Debug("Leaving out endpoints with too small a context", "estimated_tokens", need, "left", len(kept))
	}
	return kept
}

// allowNearest lets the nearest level that is left be loaded, when the length of the
// request rules out one that may be.
func allowNearest(ctx context.Context, endpoints []*domain.Endpoint, model string, before int) {
	choice := constants.GetModelChoice(ctx)
	if levels := choice.Levels(); levels == nil || before > levels.Loadable {
		return
	}
	if nearest := nearestLevel(ctx, endpoints, model); nearest < math.MaxInt {
		choice.AllowLoading(nearest)
	}
}

// nearestLevel is the lowest level that any of endpoints has a model of.
func nearestLevel(ctx context.Context, endpoints []*domain.Endpoint, model string) int {
	nearest := math.MaxInt
	levels := constants.GetModelChoice(ctx).Levels()
	if levels == nil {
		return nearest
	}
	for _, endpoint := range endpoints {
		for _, name := range wantedModels(ctx, endpoint, model) {
			nearest = min(nearest, levels.Level[name])
		}
	}
	return nearest
}

func keepContexts(ctx context.Context, endpoints []*domain.Endpoint, model string, fits func(size int64) bool) []*domain.Endpoint {
	choice := constants.GetModelChoice(ctx)
	kept := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		wanted := wantedModels(ctx, endpoint, model)
		models := make([]string, 0, len(wanted))
		for _, name := range wanted {
			if fits(contextOf(endpoint, name)) {
				models = append(models, name)
			}
		}
		if len(models) == 0 {
			continue
		}
		if choice != nil && len(models) < len(wanted) {
			choice.Limit(endpoint.URLString, models)
		}
		kept = append(kept, endpoint)
	}
	return kept
}

// contextOf is the smaller of what the operator and the backend say, or 0 if neither does.
func contextOf(endpoint *domain.Endpoint, model string) int64 {
	reported := endpoint.Availability.ContextOf(model)
	if reported == 0 || (endpoint.ContextSize > 0 && endpoint.ContextSize < reported) {
		return endpoint.ContextSize
	}
	return reported
}

// tokensToPlace estimates how much of a host's context memory the request will take, or
// returns 0 when no endpoint says how full its memory is.
func (h *RetryHandler) tokensToPlace(endpoints []*domain.Endpoint, body []byte) (prompt, total int64) {
	if h.policy.ContextBytesPerToken <= 0 || len(body) == 0 ||
		!slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return e.Availability.ContextUse() != nil }) {
		return 0, 0
	}
	prompt = int64(textTokens(gjson.ParseBytes(body), h.policy.ContextBytesPerToken))
	return prompt, prompt + answerTokens(body)
}

// answerTokens is how long an answer the request allows, which has to fit as well.
func answerTokens(body []byte) int64 {
	var most int64
	for _, field := range gjson.GetManyBytes(body, "max_tokens", "max_completion_tokens", "max_output_tokens", "n_predict", "options.num_predict") {
		if field.Type == gjson.Number {
			most = max(most, field.Int())
		}
	}
	return most
}

// textTokens adds up the text in a JSON value, keys included because tool definitions are
// mostly keys.
func textTokens(value gjson.Result, perToken float64) float64 {
	switch {
	case value.IsObject() || value.IsArray():
		var total float64
		value.ForEach(func(key, item gjson.Result) bool {
			total += float64(len(key.Raw))/perToken + textTokens(item, perToken)
			return true
		})
		return total
	case value.Type == gjson.String && isOpaque(value.Raw):
		return min(float64(len(value.Raw))/perToken, opaqueTokens)
	default:
		return float64(len(value.Raw)) / perToken
	}
}

// isOpaque recognises base64, on its own or in a data URL, by what text never lacks for
// long: a space, or a character outside its alphabet.
func isOpaque(raw string) bool {
	raw = strings.Trim(raw, `"`)
	if len(raw) < opaqueSample {
		return false
	}
	for i := range opaqueSample {
		c := raw[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !letter && strings.IndexByte("+/=-_:;,.", c) < 0 {
			return false
		}
	}
	return true
}
