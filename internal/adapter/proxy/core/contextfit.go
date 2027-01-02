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
	"github.com/thushan/olla/internal/util"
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
	return h.fittingInto(ctx, endpoints, model, r, body, nil)
}

// fittingInto is fitting, and counts the body into counted when it reads it properly, so that
// the answer can be measured against it later. counted may be nil.
func (h *RetryHandler) fittingInto(ctx context.Context, endpoints []*domain.Endpoint, model string, r *http.Request,
	body []byte, counted *textSize,
) []*domain.Endpoint {
	if h.policy.ContextBytesPerToken <= 0 || len(body) == 0 || !Generates(r.Method, r.URL.Path) {
		return endpoints
	}
	if enough := domain.RequestTaskFrom(ctx).Enough; enough != nil {
		// The other Olla has chosen the model, but what else would have done depends on the length too.
		own := constants.WithModelChoice(domain.WithRequestTask(ctx, nil), enough)
		enough.LimitTo(h.fitting(own, endpoints, model, r, body))
	}
	answer := answerTokens(body)
	var largest int64
	tight := false
	for _, endpoint := range endpoints {
		for _, name := range wantedModels(ctx, endpoint, model) {
			if size := contextOf(endpoint, name); size > 0 {
				largest = max(largest, size)
				tight = tight || int64(float64(len(body))/h.bytesPerToken(endpoint, name))+answer > size
			}
		}
	}
	if !tight {
		return endpoints
	}

	// Reading the body properly is only worth it when it is this long.
	text := h.measureText(body)
	if counted != nil {
		*counted = text
	}
	// What the conversation's last answer said is the same for every endpoint; only the ratio
	// is not, so it is read once here rather than once per endpoint.
	said, saidOK := h.promptOf(ctx, model)
	need := grownTokens(said, saidOK, text, h.policy.ContextBytesPerToken) + answer
	mayLoad := nearestLevel(ctx, endpoints, model)
	kept := keepContexts(ctx, endpoints, model, func(endpoint *domain.Endpoint, name string, size int64) bool {
		return size == 0 || size >= grownTokens(said, saidOK, text, h.bytesPerToken(endpoint, name))+answer
	})
	if len(kept) == 0 {
		h.logger.Debug("Request looks too long for every endpoint, trying the largest", "estimated_tokens", need, "context", largest)
		kept = keepContexts(ctx, endpoints, model, func(_ *domain.Endpoint, _ string, size int64) bool { return size == largest })
		allowNearest(ctx, kept, model, mayLoad)
		return kept
	}
	allowNearest(ctx, kept, model, mayLoad)
	if len(kept) < len(endpoints) {
		h.logger.Debug("Leaving out endpoints with too small a context", "estimated_tokens", need, "left", len(kept))
	}
	return kept
}

// rememberFrom is the least a body is read for its own sake. Below it the length decides
// nothing, so there is nothing to remember, and a request that short costs nothing extra.
const rememberFrom = 8 << 10

// fittingAndCount leaves out the endpoints whose context is certainly too small, and keeps
// what the body counts for when that number is worth having: the answer is measured against it
// for the next turn of the same conversation. The body is read once at most, by whichever of
// the two needs it first.
func (h *RetryHandler) fittingAndCount(ctx context.Context, endpoints []*domain.Endpoint, model string, r *http.Request,
	body []byte, counted *textSize,
) []*domain.Endpoint {
	left := h.fittingInto(ctx, endpoints, model, r, body, counted)
	if counted.bytes == 0 && len(body) >= rememberFrom && Generates(r.Method, r.URL.Path) {
		*counted = h.measureText(body)
	}
	return left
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

func keepContexts(ctx context.Context, endpoints []*domain.Endpoint, model string, fits func(endpoint *domain.Endpoint, model string, size int64) bool) []*domain.Endpoint {
	choice := constants.GetModelChoice(ctx)
	kept := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		wanted := wantedModels(ctx, endpoint, model)
		models := make([]string, 0, len(wanted))
		for _, name := range wanted {
			if fits(endpoint, name, contextOf(endpoint, name)) {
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
func (h *RetryHandler) tokensToPlace(ctx context.Context, endpoints []*domain.Endpoint, model string, body []byte) (prompt, total int64) {
	if h.policy.ContextBytesPerToken <= 0 || len(body) == 0 ||
		!slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return e.Availability.ContextUse() != nil }) {
		return 0, 0
	}
	// It is one number for all of them, so the most careful one.
	perToken := math.Inf(1)
	for _, endpoint := range endpoints {
		for _, name := range wantedModels(ctx, endpoint, model) {
			perToken = min(perToken, h.bytesPerToken(endpoint, name))
		}
	}
	prompt = h.promptTokens(ctx, model, perToken, h.measureText(body))
	return prompt, prompt + answerTokens(body)
}

// chatMemoryOf gives the request the memory of what a host said of a prompt, which the
// selector that knows the conversations keeps with its pins.
func chatMemoryOf(ctx context.Context, selector domain.EndpointSelector) context.Context {
	if memory, ok := selector.(domain.ChatMemory); ok {
		return domain.WithChatMemory(ctx, memory)
	}
	return ctx
}

// minBytesPerToken is the least that any text is taken for. An estimate below it cannot be
// right for any tokenizer, so it is not trusted however the conversation's last answer said.
const minBytesPerToken = 6

// promptTokens is how many tokens the prompt of the request takes on a host that has
// perToken bytes for each token. Where the conversation's last answer is known, that number
// is the start and only what the body has grown since is added; otherwise the ratio is all
// there is to go by.
func (h *RetryHandler) promptTokens(ctx context.Context, model string, perToken float64, text textSize) int64 {
	said, ok := h.promptOf(ctx, model)
	return grownTokens(said, ok, text, perToken)
}

// promptOf is what the conversation's last answer said of its own prompt, for model. The
// selector that knows the conversations keeps it with its pins, so there is none without one.
func (h *RetryHandler) promptOf(ctx context.Context, model string) (domain.ChatPrompt, bool) {
	if memory := domain.ChatMemoryFrom(ctx); memory != nil {
		return memory.PromptOf(ctx, model)
	}
	return domain.ChatPrompt{}, false
}

// grownTokens is how many tokens text takes on a host with perToken bytes for each token,
// building on what said says its prompt took where that may be.
func grownTokens(said domain.ChatPrompt, ok bool, text textSize, perToken float64) int64 {
	guess := text.tokens(perToken)
	// Only a body that has grown may build on what was counted before. A shorter one has
	// been cut or rewritten, and then nothing of the old number stands.
	if !ok || text.bytes < said.Bytes {
		return guess
	}
	grown := said.Tokens + int64(float64(text.bytes-said.Bytes)/perToken)
	// Too small an estimate costs a refusal from the host, too large a chat its own host. So
	// the number stays between the least any text could be and the guess.
	return min(max(grown, int64(float64(text.bytes)/minBytesPerToken+text.blobs)), guess)
}

// rememberPrompt keeps what the answer said of its own prompt, so that the next, longer turn
// of the same conversation is measured from it rather than guessed anew. Nothing is kept when
// the answer did not say how long its prompt was.
func (h *RetryHandler) rememberPrompt(ctx context.Context, model string, counted textSize) {
	memory := domain.ChatMemoryFrom(ctx)
	said := domain.RequestProgressFrom(ctx).Answer()
	if memory == nil || model == "" || counted.bytes <= 0 || !said.Prompt.Known || said.Prompt.Value <= 0 {
		return
	}
	memory.NotePrompt(ctx, domain.ChatPrompt{Bytes: counted.bytes, Tokens: said.Prompt.Value, Model: model})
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

// measuredShare is taken off a ratio that a host has measured. It is a median, so half of all
// requests have fewer bytes for each token.
const measuredShare = 0.9

// bytesPerToken is what a token of model takes in a request to endpoint, as measured there
// or else as configured.
func (h *RetryHandler) bytesPerToken(endpoint *domain.Endpoint, model string) float64 {
	if measured := endpoint.Availability.BytesPerToken(model); measured > 0 {
		return measured * measuredShare
	}
	return h.policy.ContextBytesPerToken
}

// textSize is how long a request is.
type textSize struct {
	bytes int64
	// blobs is what images and other encoded data count for, in tokens.
	blobs float64
}

func (s textSize) tokens(perToken float64) int64 { return int64(float64(s.bytes)/perToken + s.blobs) }

func (h *RetryHandler) measureText(body []byte) textSize {
	var size textSize
	size.add(gjson.ParseBytes(body), h.policy.ContextBytesPerToken, 0)
	return size
}

// add counts the text in a JSON value, keys included because tool definitions are mostly
// keys. What lies util.MaxJSONWalk levels down counts as text, encoded data included, which
// errs on the large side.
func (s *textSize) add(value gjson.Result, perToken float64, level int) {
	switch {
	case (value.IsObject() || value.IsArray()) && level < util.MaxJSONWalk:
		value.ForEach(func(key, item gjson.Result) bool {
			s.bytes += int64(len(key.Raw))
			s.add(item, perToken, level+1)
			return true
		})
	case value.Type == gjson.String && isOpaque(value.Raw):
		s.blobs += min(float64(len(value.Raw))/perToken, opaqueTokens)
	default:
		s.bytes += int64(len(value.Raw))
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
