package core

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func tokens(n int64) domain.Maybe[int64] { return domain.Known(n) }

func secondsOf(s float64) domain.Maybe[float64] { return domain.Known(s) }

const (
	sseAnswer    = "text/event-stream; charset=utf-8"
	jsonAnswer   = "application/json"
	ndjsonAnswer = "application/x-ndjson"
)

func TestWatchAnswer(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, kind, body string
		want             domain.AnswerFacts
		firstToken       bool
	}{
		{
			name: "OpenAI stream", kind: sseAnswer, firstToken: true,
			body: ": saguaro waiting started=false\n\n" +
				`data: {"choices":[{"delta":{"role":"assistant","content":null},"finish_reason":null}],"usage":null}` + "\n\n" +
				`data: {"choices":[{"delta":{"reasoning_content":"hm"},"finish_reason":null}]}` + "\n\n" +
				`data: {"choices":[{"delta":{"content":"\"usage\":{\"prompt_tokens\":1}"},"finish_reason":null}]}` + "\n\n" +
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens_details":{"reasoning_tokens":5}}}` + "\n\n" +
				"data: [DONE]\n\n",
			want: domain.AnswerFacts{End: domain.EndAnswer, Prompt: tokens(100), Cached: tokens(60), Output: tokens(20), Thinking: tokens(5)},
		},
		{
			name: "OpenAI stream without usage", kind: sseAnswer, firstToken: true,
			body: `data: {"choices":[{"delta":{"content":"a"},"finish_reason":null}]}` + "\r\n\r\n" + `data: {"choices":[{"delta":{},"finish_reason":"length"}]}`,
			want: domain.AnswerFacts{End: domain.EndTokenLimit},
		},
		{
			name: "llama.cpp timings", kind: sseAnswer, firstToken: true,
			body: `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"timings":{"cache_n":30,"prompt_n":10,"prompt_ms":500,"predicted_n":7,"predicted_ms":250}}` + "\n\n",
			want: domain.AnswerFacts{End: domain.EndAnswer, Prompt: tokens(40), Cached: tokens(30), Output: tokens(7), ReadS: secondsOf(0.5), WriteS: secondsOf(0.25)},
		},
		{
			name: "OpenAI stream with a tool call and a normal stop", kind: sseAnswer, firstToken: true,
			body: `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f"}}]}}]}` + "\n\n" + `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			want: domain.AnswerFacts{End: domain.EndToolCall},
		},
		{
			name: "stream that never gets to a token", kind: sseAnswer,
			body: `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n" + `data: {"error":{"message":"out of memory"}}` + "\n\n" + `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			want: domain.AnswerFacts{End: domain.EndError},
		},
		{
			name: "Anthropic stream", kind: sseAnswer, firstToken: true,
			body: `event: message_start` + "\n" + `data: {"type":"message_start","message":{"content":[],"usage":{"input_tokens":10,"cache_read_input_tokens":80,"cache_creation_input_tokens":5,"output_tokens":1}}}` + "\n\n" +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":33}}` + "\n\n" + `data: {"type":"message_stop"}` + "\n\n",
			want: domain.AnswerFacts{End: domain.EndToolCall, Prompt: tokens(95), Cached: tokens(80), Output: tokens(33)},
		},
		{
			name: "Anthropic stream that ends early", kind: sseAnswer,
			body: `data: {"type":"message_start","message":{"content":[],"usage":{"input_tokens":0,"output_tokens":1}}}` + "\n\n",
			want: domain.AnswerFacts{},
		},
		{
			name: "Responses stream", kind: sseAnswer, firstToken: true,
			body: `data: {"type":"response.output_text.delta","delta":"x"}` + "\n\n" +
				`data: {"type":"response.incomplete","response":{"object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":20},"output_tokens":9}}}` + "\n\n",
			want: domain.AnswerFacts{End: domain.EndTokenLimit, Prompt: tokens(50), Cached: tokens(20), Output: tokens(9)},
		},
		{
			name: "Ollama stream", kind: ndjsonAnswer, firstToken: true,
			body: `{"message":{"content":"a"},"done":false}` + "\n" +
				`{"message":{"content":""},"done":true,"done_reason":"stop","prompt_eval_count":12,"eval_count":4,"prompt_eval_duration":100000000,"eval_duration":200000000}` + "\n",
			want: domain.AnswerFacts{End: domain.EndAnswer, Prompt: tokens(12), Output: tokens(4), ReadS: secondsOf(0.1), WriteS: secondsOf(0.2)},
		},
		{
			name: "OpenAI in one piece", kind: jsonAnswer,
			body: `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`,
			want: domain.AnswerFacts{End: domain.EndAnswer, Prompt: tokens(7), Output: tokens(2)},
		},
		{
			name: "Anthropic in one piece", kind: jsonAnswer,
			body: `{"type":"message","content":[{"type":"text","text":"x"}],"stop_reason":"max_tokens","usage":{"input_tokens":7,"output_tokens":2}}`,
			want: domain.AnswerFacts{End: domain.EndTokenLimit, Prompt: tokens(7), Output: tokens(2)},
		},
		{
			name: "Responses in one piece", kind: jsonAnswer,
			body: `{"object":"response","status":"completed","error":null,"output":[{"type":"function_call"}],"usage":{"input_tokens":7,"output_tokens":2}}`,
			want: domain.AnswerFacts{End: domain.EndToolCall, Prompt: tokens(7), Output: tokens(2)},
		},
		{name: "not JSON", kind: jsonAnswer, body: `<html>"usage"</html>`},
		{name: "a line that is too long", kind: sseAnswer, firstToken: true,
			body: `data: {"choices":[{"delta":{"content":"` + strings.Repeat("x", maxAnswerLine+10) + `"}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}` + "\n\n",
			want: domain.AnswerFacts{End: domain.EndAnswer}},
	} {
		for _, slow := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				var source io.Reader = strings.NewReader(tt.body)
				if slow && len(tt.body) < maxAnswerLine {
					source = iotest.OneByteReader(source)
				}
				progress := domain.NewRequestProgress(domain.RequestAbout{})
				resp := &http.Response{Header: http.Header{"Content-Type": {tt.kind}}, Body: io.NopCloser(source)}
				WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp)
				got, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				assert.Equal(t, tt.body, string(got), "what passes through is not changed")
				at := progress.Snapshot()
				assert.Equal(t, tt.want, at.Answer)
				assert.Equal(t, tt.firstToken, !at.FirstToken.IsZero())
				assert.Equal(t, tt.kind != jsonAnswer, at.Stream)
			})
		}
	}
}

func TestWatchAnswer_KeepsOut(t *testing.T) {
	t.Parallel()
	body := io.NopCloser(strings.NewReader("x"))
	resp := &http.Response{Header: http.Header{"Content-Type": {jsonAnswer}}, Body: body}
	WatchAnswer(t.Context(), resp)
	assert.Equal(t, body, resp.Body, "a request that is not followed")

	ctx := domain.WithRequestProgress(t.Context(), domain.NewRequestProgress(domain.RequestAbout{}))
	resp.Header.Set(constants.HeaderContentEncoding, "gzip")
	WatchAnswer(ctx, resp)
	assert.Equal(t, body, resp.Body, "a compressed answer")
}

func TestWatchAnswer_LargeBody(t *testing.T) {
	t.Parallel()
	progress := domain.NewRequestProgress(domain.RequestAbout{})
	body := `{"choices":[{"finish_reason":"stop","message":{"content":"` + strings.Repeat("x", maxAnswerBody) + `"}}]}`
	resp := &http.Response{Header: http.Header{"Content-Type": {jsonAnswer}}, Body: io.NopCloser(strings.NewReader(body))}
	WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp)
	n, err := io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	assert.EqualValues(t, len(body), n)
	assert.Equal(t, domain.AnswerFacts{}, progress.Snapshot().Answer, "unknown rather than held in memory")
}

func TestWatchAnswer_BrokenStream(t *testing.T) {
	t.Parallel()
	broken := errors.New("reset")
	progress := domain.NewRequestProgress(domain.RequestAbout{})
	source := io.MultiReader(strings.NewReader(`data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\n"+`data: {"choices":[{"del`), iotest.ErrReader(broken))
	resp := &http.Response{Header: http.Header{"Content-Type": {sseAnswer}}, Body: io.NopCloser(source)}
	WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp)
	_, err := io.Copy(io.Discard, resp.Body)
	require.ErrorIs(t, err, broken)
	assert.Empty(t, progress.Snapshot().Answer.End)
	assert.False(t, progress.Snapshot().FirstToken.IsZero())
}

func TestSaguaroRequestID(t *testing.T) {
	t.Parallel()
	send := func(host *domain.Endpoint, id string) string {
		progress := domain.NewRequestProgress(domain.RequestAbout{ID: id})
		progress.Attempt(host, "m")
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody)
		r.Header.Set(constants.HeaderXSaguaroRequestID, "forged")
		out := &http.Request{Header: http.Header{}}
		CopyHeaders(out, r.WithContext(domain.WithRequestProgress(r.Context(), progress)), host)
		got := out.Header.Get(constants.HeaderXSaguaroRequestID)
		assert.Equal(t, progress.HostID(), got)
		return got
	}
	saguaro := &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro}
	first, second := send(saguaro, "swift-grazing-12ab"), send(saguaro, "swift-grazing-12ab")
	assert.Regexp(t, `^swift-grazing-12ab\.[A-Za-z0-9]{16}$`, first)
	assert.NotEqual(t, first, second, "every attempt has its own")
	assert.Regexp(t, `^[A-Za-z0-9._-]{1,64}$`, send(saguaro, strings.Repeat("ä long id/", 50)), "what the host accepts")
	assert.Empty(t, send(&domain.Endpoint{Name: "v", Type: "vllm"}, "x"), "other hosts get none, not even the client's")
	assert.Empty(t, send(&domain.Endpoint{Name: "p", Peer: true}, "x"))
}

func TestWatchAnswer_NestedTooDeeply(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("[", maxAnswerBody-100)
	for kind, body := range map[string]string{jsonAnswer: `{"usage":` + deep, sseAnswer: `data: {"usage":` + deep[:maxAnswerLine-100] + "\n\n"} {
		progress := domain.NewRequestProgress(domain.RequestAbout{})
		resp := &http.Response{Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(body))}
		WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp)
		n, err := io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		assert.EqualValues(t, len(body), n)
		assert.Equal(t, domain.AnswerFacts{}, progress.Snapshot().Answer)
	}
}

// A body that is no JSON reaches this too, and the levels in it are those that gjson sees.
func TestMeasureText_BrokenJSON(t *testing.T) {
	t.Parallel()
	h := &RetryHandler{policy: proxyconfig.RetryPolicy{ContextBytesPerToken: 4}}
	size := h.measureText([]byte(`[1",` + strings.Repeat("[", 20_000)))
	assert.InDelta(t, 20_000, size.bytes, 1000)
}

// Each level that is gone down costs another pass over the body, so far down it counts as text.
func TestMeasureText_DeepParts(t *testing.T) {
	t.Parallel()
	h := &RetryHandler{policy: proxyconfig.RetryPolicy{ContextBytesPerToken: 4}}
	image := `"` + strings.Repeat("QUJD", 10_000) + `"`
	at := func(levels int) textSize {
		return h.measureText([]byte(strings.Repeat("[", levels) + image + strings.Repeat("]", levels)))
	}
	assert.Equal(t, textSize{blobs: opaqueTokens}, at(16))
	assert.Equal(t, textSize{bytes: int64(len(image)) + 2}, at(17))
}
