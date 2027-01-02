package core

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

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
				WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, nil)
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

func TestWatchAnswer_PeerAnswer(t *testing.T) {
	t.Parallel()
	peer := func(hosts ...string) *domain.Endpoint {
		endpoint := &domain.Endpoint{Name: "north", Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
		if len(hosts) > 0 {
			said := &domain.PeerHosts{At: time.Now(), Revision: "r1"}
			for _, name := range hosts {
				said.Hosts = append(said.Hosts, domain.FleetHost{Name: name})
			}
			endpoint.Availability.SetPeerHosts(said)
		}
		return endpoint
	}
	answer := func(endpoint *domain.Endpoint, host, model string) *domain.RequestProgress {
		progress := domain.NewRequestProgress(domain.RequestAbout{Model: "asked"})
		progress.Attempt(endpoint, "asked")
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
		resp.Header.Set(constants.HeaderXOllaEndpoint, host)
		resp.Header.Set(constants.HeaderXOllaModel, model)
		WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, endpoint)
		return progress
	}
	good := peer("box-a", "box-b")
	for _, tt := range []struct {
		name, host, model, behind, want string
		noReport                        bool // the peer has listed no hosts in its report
	}{
		{"a host the report lists", "box-a", "real-model", "box-a", "real-model", false},
		{"a host the report does not list", "box-z", "real-model", "", "real-model", false},
		{"no hosts in the report", "box-a", "real-model", "", "real-model", true},
		{"a name with a control character", "box\x01a", "real-model", "", "real-model", false},
		{"a name that is too long", strings.Repeat("x", maxPeerAnswerName+1), "real-model", "", "real-model", false},
		{"a model with a control character", "box-a", "real\x00model", "box-a", "asked", false},
		{"a model that is too long", "box-a", strings.Repeat("m", maxPeerAnswerName+1), "box-a", "asked", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			endpoint := good
			if tt.noReport {
				endpoint = peer()
			}
			at := answer(endpoint, tt.host, tt.model).Snapshot()
			assert.Equal(t, tt.behind, at.Behind)
			assert.Equal(t, tt.want, at.Model)
		})
	}

	t.Run("the length that still fits", func(t *testing.T) {
		t.Parallel()
		name := strings.Repeat("x", maxPeerAnswerName)
		endpoint := peer(name)
		at := answer(endpoint, name, name).Snapshot()
		assert.Equal(t, name, at.Behind)
		assert.Equal(t, name, at.Model)
	})

	t.Run("a plain endpoint says nothing", func(t *testing.T) {
		t.Parallel()
		plain := &domain.Endpoint{Name: "north", Availability: domain.NewAvailability(nil, false, 0)}
		plain.Availability.SetPeerHosts(&domain.PeerHosts{At: time.Now(), Revision: "r1", Hosts: []domain.FleetHost{{Name: "box-a"}}})
		at := answer(plain, "box-a", "real-model").Snapshot()
		assert.Empty(t, at.Behind)
		assert.Equal(t, "asked", at.Model)
	})

	t.Run("another attempt clears it", func(t *testing.T) {
		t.Parallel()
		progress := answer(good, "box-a", "real-model")
		assert.Equal(t, "box-a", progress.Snapshot().Behind)
		progress.Attempt(peer("box-b"), "other")
		assert.Empty(t, progress.Snapshot().Behind, "the machine of the attempt that failed over")
	})

	t.Run("a failed answer keeps the model that was asked for", func(t *testing.T) {
		t.Parallel()
		progress := domain.NewRequestProgress(domain.RequestAbout{Model: "asked"})
		progress.Attempt(good, "asked")
		resp := &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
		resp.Header.Set(constants.HeaderXOllaEndpoint, "box-a")
		resp.Header.Set(constants.HeaderXOllaModel, "real-model")
		WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, good)
		at := progress.Snapshot()
		assert.Equal(t, "box-a", at.Behind, "the machine that gave the answer is still named")
		assert.Equal(t, "asked", at.Model, "no model answered a request that failed")
	})
}

// A stream whose headers are already out can still end in a refusal, as 1.4.5-beta.3 says one
// of its errors inside the stream. It passes on unchanged, and the record of the request ends
// as an error, whether or not anything of the answer had gone before it.
func TestWatchAnswer_StreamRefusal(t *testing.T) {
	t.Parallel()
	token := `data: {"choices":[{"delta":{"content":"a"},"finish_reason":null}]}` + "\n\n"
	refusal := func(event string) string {
		return "data: " + event + "\n\n"
	}
	for _, tt := range []struct {
		name, body string
		wantFirst  bool
	}{{
		name: "before anything, with a type",
		body: refusal(`{"type":"error","error":{"code":"model_loading","message":"no room on the card","tokens_sent":0,"retryable":true,"started":false}}`),
	}, {
		name: "before anything, in the OpenAI shape",
		body: refusal(`{"error":{"code":"model_loading","message":"no room on the card","tokens_sent":0,"retryable":true,"started":false}}`),
	}, {
		name: "after the start, as the host says it",
		body: refusal(`{"type":"error","error":{"code":"server_stopping","message":"the server is stopping","tokens_sent":0,"retryable":true,"started":true}}`),
	}, {
		name:      "after a token",
		body:      token + refusal(`{"type":"error","error":{"code":"model_switched","message":"the model was switched","tokens_sent":1,"retryable":false,"started":true}}`),
		wantFirst: true,
	}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			progress := domain.NewRequestProgress(domain.RequestAbout{})
			resp := &http.Response{Header: http.Header{"Content-Type": {sseAnswer}}, Body: io.NopCloser(strings.NewReader(tt.body))}
			WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, nil)
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tt.body, string(got), "the event passes on unchanged")

			at := progress.Snapshot()
			assert.Equal(t, domain.EndError, at.Answer.End, "the record ends as an error")
			assert.Equal(t, domain.EndError, domain.RequestOutcome{Status: http.StatusOK, HostStatus: http.StatusOK}.End(at.Answer.End))
			assert.Equal(t, tt.wantFirst, !at.FirstToken.IsZero())
			assert.False(t, at.Answer.Output.Known, "no numbers of an answer that never came")
		})
	}
}

// The name in a peer's answer is brought to the spelling its report lists, when it differs only
// by case or by a name the peer takes for the model. One that no host knows stays as it was said.
func TestWatchAnswer_PeerAnswerSpelling(t *testing.T) {
	t.Parallel()
	// What a peer's report says about its hosts, as discovery keeps it: the models of a host
	// with their aliases, and what another host says it has loaded.
	reported := func(hosts ...domain.FleetHost) *domain.Endpoint {
		peer := &domain.Endpoint{Name: "north", Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
		peer.Availability.SetPeerHosts(&domain.PeerHosts{At: time.Now(), Revision: "r1", Hosts: hosts})
		return peer
	}
	listed := domain.FleetHost{
		Name: "box-a", Revision: "d1",
		Details: &domain.FleetHostDetails{Models: []domain.FleetHostModel{
			{Model: "Qwen4-35B-A3B-UD-Q4_K_XL", Aliases: []string{"qwen4"}},
		}},
	}
	loaded := domain.FleetHost{Name: "box-b", Revision: "d2", LoadedModels: []domain.LoadedModelStatus{{Model: "Big"}}}
	asked := func(peer *domain.Endpoint, host, said string) string {
		progress := domain.NewRequestProgress(domain.RequestAbout{Model: "asked"})
		progress.Attempt(peer, "asked")
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
		resp.Header.Set(constants.HeaderXOllaEndpoint, host)
		resp.Header.Set(constants.HeaderXOllaModel, said)
		WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, peer)
		return progress.Snapshot().Model
	}
	t.Run("the names the report lists", func(t *testing.T) {
		t.Parallel()
		peer := reported(listed, loaded)
		for _, tt := range []struct{ name, host, said, want string }{
			{"another case of a listed name", "box-a", "qwen4-35b-a3b-ud-q4_k_xl", "Qwen4-35B-A3B-UD-Q4_K_XL"},
			{"a name the peer takes for it", "box-a", "qwen4", "Qwen4-35B-A3B-UD-Q4_K_XL"},
			{"the listed name itself", "box-a", "Qwen4-35B-A3B-UD-Q4_K_XL", "Qwen4-35B-A3B-UD-Q4_K_XL"},
			{"what another host has loaded", "box-b", "big", "Big"},
			{"a name no host knows", "box-a", "another-model", "another-model"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				assert.Equal(t, tt.want, asked(peer, tt.host, tt.said))
			})
		}
	})
	t.Run("a host the report does not name falls back to all of them", func(t *testing.T) {
		t.Parallel()
		peer := reported(listed, loaded)
		assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", asked(peer, "", "qwen4"), "the peer does not say which machine answered")
		assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", asked(peer, "box-z", "qwen4"), "a machine the report does not list")
	})
	t.Run("a host that names no model falls back to all of them", func(t *testing.T) {
		t.Parallel()
		peer := reported(listed, domain.FleetHost{Name: "box-b", Revision: "d2"})
		assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", asked(peer, "box-b", "qwen4"))
	})
	t.Run("a peer that says nothing about its hosts folds nothing", func(t *testing.T) {
		t.Parallel()
		for name, peer := range map[string]*domain.Endpoint{
			"no report at all":     reported(),
			"hosts without names":  reported(domain.FleetHost{Name: "box-a", Revision: "d1"}),
			"a host of an old one": {Name: "north", Peer: true, Availability: domain.NewAvailability(nil, false, 0)},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				assert.Equal(t, "qwen4", asked(peer, "box-a", "qwen4"), "the name stays as the gateway said it")
			})
		}
	})
}

func TestWatchAnswer_KeepsOut(t *testing.T) {
	t.Parallel()
	body := io.NopCloser(strings.NewReader("x"))
	resp := &http.Response{Header: http.Header{"Content-Type": {jsonAnswer}}, Body: body}
	WatchAnswer(t.Context(), resp, nil)
	assert.Equal(t, body, resp.Body, "a request that is not followed")

	ctx := domain.WithRequestProgress(t.Context(), domain.NewRequestProgress(domain.RequestAbout{}))
	resp.Header.Set(constants.HeaderContentEncoding, "gzip")
	WatchAnswer(ctx, resp, nil)
	assert.Equal(t, body, resp.Body, "a compressed answer")
}

func TestWatchAnswer_LargeBody(t *testing.T) {
	t.Parallel()
	progress := domain.NewRequestProgress(domain.RequestAbout{})
	body := `{"choices":[{"finish_reason":"stop","message":{"content":"` + strings.Repeat("x", maxAnswerBody) + `"}}]}`
	resp := &http.Response{Header: http.Header{"Content-Type": {jsonAnswer}}, Body: io.NopCloser(strings.NewReader(body))}
	WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, nil)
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
	WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, nil)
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
	assert.Regexp(t, `^swift-grazing-12ab\.[A-Za-z0-9]{22}$`, first)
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
		WatchAnswer(domain.WithRequestProgress(t.Context(), progress), resp, nil)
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
