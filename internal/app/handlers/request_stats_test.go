package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	openAIUsage    = `"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens_details":{"reasoning_tokens":5}}`
	anthropicUsage = `"usage":{"input_tokens":40,"cache_read_input_tokens":60,"output_tokens":20}`
)

// answeringBackend speaks both APIs. finish is the reason in OpenAI's words, and usage says
// whether it reports tokens.
func answeringBackend(t *testing.T, finish string, usage bool) *httptest.Server {
	t.Helper()
	reason := map[string]string{"stop": "end_turn", "tool_calls": "tool_use", "length": "max_tokens"}[finish]
	tool := finish == "tool_calls"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		stream := strings.Contains(string(body), `"stream":true`)
		anthropic := strings.HasSuffix(r.URL.Path, "/messages")
		openAITail, anthropicTail := "", ""
		if usage {
			openAITail, anthropicTail = ","+openAIUsage, ","+anthropicUsage
		}
		if !stream {
			w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
			if anthropic {
				_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hi"}],"stop_reason":"`+reason+`"`+anthropicTail+`}`)
				return
			}
			message := `{"role":"assistant","content":"hi"}`
			if tool {
				message = `{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}`
			}
			_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":`+message+`,"finish_reason":"`+finish+`"}]`+openAITail+`}`)
			return
		}
		w.Header().Set(constants.HeaderContentType, "text/event-stream")
		send := func(event string) {
			_, _ = io.WriteString(w, "data: "+event+"\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		if anthropic {
			send(`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}`)
			send(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			send(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`)
			send(`{"type":"content_block_stop","index":0}`)
			send(`{"type":"message_delta","delta":{"stop_reason":"` + reason + `"}` + anthropicTail + `}`)
			send(`{"type":"message_stop"}`)
			return
		}
		send(`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`)
		delta := `{"content":"hi"}`
		if tool {
			delta = `{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}`
		}
		send(`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":null}]}`)
		send(`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"` + finish + `"}]}`)
		if usage {
			send(`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[],` + openAIUsage + `}`)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func recordingHarness(t *testing.T, engine string, route statusRoute, backendURL string) (*statusHarness, *stats.RequestLog) {
	t.Helper()
	h := newStatusHarness(t, engine, route, backendURL)
	log := stats.NewRequestLog()
	h.fleet.app.SetRequestLog(log)
	return h, log
}

func TestRequestStats_Recorded(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"sherpa", "olla"} {
		for _, route := range statusRoutes() {
			for _, stream := range []bool{true, false} {
				for _, tt := range []struct {
					name, finish string
					want         domain.RequestEnd
					usage        bool
				}{
					{name: "answer", finish: "stop", want: domain.EndAnswer, usage: true},
					{name: "usage missing", finish: "stop", want: domain.EndAnswer},
					{name: "tool call", finish: "tool_calls", want: domain.EndToolCall, usage: true},
					{name: "token limit", finish: "length", want: domain.EndTokenLimit, usage: true},
				} {
					kind := map[bool]string{true: "streamed", false: "plain"}[stream]
					t.Run(engine+"/"+route.name+"/"+kind+"/"+tt.name, func(t *testing.T) {
						t.Parallel()
						h, log := recordingHarness(t, engine, route, answeringBackend(t, tt.finish, tt.usage).URL)
						w := h.post(tagBareChat, stream)
						require.Equal(t, http.StatusOK, w.Code, w.Body)

						records := log.Recent(nil, 10)
						require.Len(t, records, 1)
						got := records[0]
						assert.Equal(t, tt.want, got.End)
						assert.Equal(t, "ollama-1", got.Host)
						assert.NotEmpty(t, got.Model)
						assert.Equal(t, stream, got.Stream)
						assert.Equal(t, 1, got.Attempts)
						assert.Positive(t, got.TotalS)
						assert.True(t, got.WaitS.Known)
						assert.Equal(t, stream, got.ReadS.Known)
						assert.Equal(t, stream, got.WriteS.Known)
						if stream {
							assert.InDelta(t, got.TotalS, got.WaitS.Value+got.ReadS.Value+got.WriteS.Value, 0.001)
						}
						if !tt.usage {
							assert.Equal(t, [4]domain.Maybe[int64]{}, [4]domain.Maybe[int64]{got.PromptTokens, got.CachedTokens, got.OutputTokens, got.ThinkingTokens}, "unknown, not 0")
							return
						}
						assert.Equal(t, domain.Known[int64](100), got.PromptTokens)
						assert.Equal(t, domain.Known[int64](60), got.CachedTokens)
						assert.Equal(t, domain.Known[int64](20), got.OutputTokens)
						assert.Equal(t, !strings.HasSuffix(route.name, "passthrough"), got.ThinkingTokens.Known)
					})
				}
			}
		}
	}
}

// Whatever is recorded, the client gets the same answer.
func TestRequestStats_AnswerIsNotChanged(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{true, false} {
		backend := answeringBackend(t, "stop", true)
		with, _ := recordingHarness(t, "olla", statusRoutes()[0], backend.URL)
		without := newStatusHarness(t, "olla", statusRoutes()[0], backend.URL)
		got, want := with.post(tagBareChat, stream), without.post(tagBareChat, stream)
		assert.Equal(t, want.Body.String(), got.Body.String())
		for _, varying := range []string{"Date", constants.HeaderXOllaRequestID, constants.HeaderXOllaResponseTime} {
			got.Header().Del(varying)
			want.Header().Del(varying)
		}
		assert.Equal(t, want.Header(), got.Header())
	}
}

func TestRequestStats_ClientAborts(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"sherpa", "olla"} {
		for _, route := range statusRoutes() {
			t.Run(engine+"/"+route.name, func(t *testing.T) {
				t.Parallel()
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set(constants.HeaderContentType, "text/event-stream")
					event := `{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"tok "}}]}`
					if strings.HasSuffix(r.URL.Path, "/messages") {
						event = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"tok "}}`
					}
					for r.Context().Err() == nil {
						_, _ = io.WriteString(w, "data: "+event+"\n\n")
						w.(http.Flusher).Flush()
						time.Sleep(5 * time.Millisecond)
					}
				}))
				t.Cleanup(backend.Close)
				h, log := recordingHarness(t, engine, route, backend.URL)
				front := newFront(t, h)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+route.path, strings.NewReader(streamReqBody))
				require.NoError(t, err)
				req.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				_, err = resp.Body.Read(make([]byte, 64))
				require.NoError(t, err)
				time.Sleep(30 * time.Millisecond)
				cancel()

				require.Eventually(t, func() bool { return len(log.Recent(nil, 5)) == 1 }, 10*time.Second, 5*time.Millisecond)
				got := log.Recent(nil, 5)[0]
				assert.Equal(t, domain.EndClientGone, got.End)
				assert.False(t, got.OutputTokens.Known)
				assert.True(t, got.WriteS.Known, "it had begun")
			})
		}
	}
}

func TestRequestStats_RetryCountsOnce(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"sherpa", "olla"} {
		for _, route := range statusRoutes() {
			t.Run(engine+"/"+route.name, func(t *testing.T) {
				t.Parallel()
				h, log := recordingHarness(t, engine, route, answeringBackend(t, "stop", true).URL)
				gone := httptest.NewServer(http.NotFoundHandler())
				gone.Close()
				dead := *h.fleet.endpoints[0]
				dead.Name, dead.URLString, dead.Priority = "dead", gone.URL, dead.Priority+100
				parsed := *dead.URL
				parsed.Host = strings.TrimPrefix(gone.URL, "http://")
				dead.URL = &parsed
				h.fleet.app.discoveryService = &mockDiscoveryServiceWithHealthy{endpoints: []*domain.Endpoint{&dead, h.fleet.endpoints[0]}}
				// Only the choice of model by host would leave the dead one out.
				h.fleet.app.modelRegistry = nil

				w := h.post(tagBareChat, true)
				require.Equal(t, http.StatusOK, w.Code, w.Body)
				records := log.Recent(nil, 10)
				require.Len(t, records, 1)
				assert.Equal(t, 2, records[0].Attempts)
				assert.Equal(t, "ollama-1", records[0].Host)
				assert.Equal(t, domain.EndAnswer, records[0].End)
			})
		}
	}
}

func TestRequestStats_Failures(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"sherpa", "olla"} {
		for _, route := range statusRoutes() {
			for name, backend := range map[string]*httptest.Server{
				"error answer": statusBackend(t, http.StatusBadGateway, false),
				"dies":         dyingBackend(t, "text/event-stream", 0, sseParts(2)),
			} {
				t.Run(engine+"/"+route.name+"/"+name, func(t *testing.T) {
					h, log := recordingHarness(t, engine, route, backend.URL)
					front := newFront(t, h)
					doStreamRequest(t, front.URL+route.path, streamReqBody)
					<-front.done
					records := log.Recent(nil, 10)
					require.Len(t, records, 1)
					assert.Equal(t, domain.EndError, records[0].End)
				})
			}
		}
	}
}

func TestRequestStats_OnlyWhatReachesAHost(t *testing.T) {
	t.Parallel()
	h, log := recordingHarness(t, "olla", statusRoutes()[0], answeringBackend(t, "stop", true).URL)
	h.post("no-such-model", false)
	assert.Empty(t, log.Recent(nil, 10), "a wrong name must not push out real requests")
}
