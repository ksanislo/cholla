package handlers

import (
	"context"
	"encoding/json"
	"fmt"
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

// The host's status decides, and not the error that is written for a client that has gone. An
// error answer need not say in a known way that it is one.
func TestRequestStats_ClientLeavesDuringTheAnswer(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"sherpa", "olla"} {
		for _, route := range statusRoutes() {
			for status, want := range map[int]domain.RequestEnd{http.StatusOK: domain.EndClientGone, http.StatusBadRequest: domain.EndError} {
				for _, stream := range []string{"true", "false"} {
					t.Run(fmt.Sprintf("%s/%s/%d/stream %s", engine, route.name, status, stream), func(t *testing.T) {
						t.Parallel()
						begun := make(chan struct{})
						backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							_, _ = io.Copy(io.Discard, r.Body)
							w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
							w.WriteHeader(status)
							_, _ = io.WriteString(w, `{"detail":"no"`)
							w.(http.Flusher).Flush()
							close(begun)
							<-r.Context().Done()
						}))
						t.Cleanup(backend.Close)
						h, log := recordingHarness(t, engine, route, backend.URL)
						front := newFront(t, h)

						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						body := strings.Replace(streamReqBody, `"stream":true`, `"stream":`+stream, 1)
						require.Contains(t, body, `"stream":`+stream)
						req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+route.path, strings.NewReader(body))
						require.NoError(t, err)
						req.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
						go func() {
							<-begun
							// A translated answer only reaches the client once it is complete.
							time.Sleep(100 * time.Millisecond)
							cancel()
						}()
						if resp, derr := http.DefaultClient.Do(req); derr == nil {
							_, _ = io.Copy(io.Discard, resp.Body)
							_ = resp.Body.Close()
						}
						require.Eventually(t, func() bool { return len(log.Recent(nil, 5)) == 1 }, 10*time.Second, 5*time.Millisecond)
						assert.Equal(t, want, log.Recent(nil, 5)[0].End)
					})
				}
			}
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
	log.KeepSettled()
	h.post("no-such-model", false)
	assert.Empty(t, log.Recent(nil, 10), "a wrong name must not push out real requests")
	settled := log.Settled(true)
	require.Len(t, settled, 1, "the history counts it")
	assert.Equal(t, domain.EndRefused, settled[0].End)
	assert.Equal(t, constants.RoutingReasonModelNotFound, settled[0].Refusal)
}

func TestRequestStats_RefusedByTheQueue(t *testing.T) {
	t.Parallel()
	for _, route := range statusRoutes() {
		h, log := recordingHarness(t, "olla", route, answeringBackend(t, "stop", true).URL)
		h.fleet.app.proxyService = &fullProxy{}
		log.KeepSettled()
		w := h.post(tagBareChat, true)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, route.name)
		assert.Empty(t, log.Recent(nil, 10), "%s: the queue counts it", route.name)
		assert.Empty(t, log.Live(nil), route.name)
		settled := log.Settled(true)
		require.Len(t, settled, 1, route.name)
		assert.Equal(t, domain.EndRefused, settled[0].End, route.name)
	}
}

func TestRequestStatsHandler_Access(t *testing.T) {
	t.Parallel()
	const path = "/internal/stats/requests"
	f, h := newClientFleet(t, true, nil)
	log := stats.NewRequestLog()
	f.app.SetRequestLog(log)
	for _, client := range []string{"alice", "bob", "bob"} {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: client + "-ended", Client: client, Model: client + "-model", Task: client + "-task"}, domain.StickyAffinity{})
		progress.Attempt(&domain.Endpoint{Name: "host"}, client+"-model")
		log.Finish(progress, domain.RequestOutcome{Status: http.StatusOK})
		log.Begin(domain.RequestAbout{Started: time.Now(), ID: client + "-live", Client: client, Model: client + "-model"}, domain.StickyAffinity{})
	}

	outside := func(r *http.Request) { r.RemoteAddr = "203.0.113.9:5000" }
	for _, key := range []string{"", "wrong"} {
		w := sendAs(h, "GET", path, key, "", outside)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.NotContains(t, w.Body.String(), "alice")
	}
	for key, want := range map[string]struct {
		mine, other string
		count       int
	}{aliceKey: {"alice", "bob", 1}, bobKey: {"bob", "alice", 2}} {
		w := sendAs(h, "GET", path+"?recent=500", key, "", outside)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotContains(t, w.Body.String(), want.other, "no trace of the other client's requests")
		var got requestStatsResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Len(t, got.Live, want.count)
		assert.Len(t, got.Recent, want.count)
		assert.Equal(t, want.count, got.Kept)
		require.Len(t, got.Models, 1)
		assert.Equal(t, want.count, got.Models[0].Count)
		assert.Equal(t, want.mine+"-task", got.Tasks[0].Task)
	}
}

// A client is told the link, not what answers behind it, as the endpoints list is.
func TestRequestStatsHandler_NoMachineBehindForClients(t *testing.T) {
	t.Parallel()
	f, h := newClientFleet(t, true, nil)
	log := stats.NewRequestLog()
	f.app.SetRequestLog(log)

	running := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "now", Client: "alice", Model: "m"}, domain.StickyAffinity{})
	running.Attempt(&domain.Endpoint{Name: "north", Peer: true}, "m")
	running.NotePeerAnswer("box-a", "real")

	for _, client := range []string{"alice", "bob"} {
		finished := log.Begin(domain.RequestAbout{Started: time.Now(), ID: client, Client: client, Model: "m"}, domain.StickyAffinity{})
		finished.Attempt(&domain.Endpoint{Name: "north", Peer: true}, "m")
		finished.NotePeerAnswer("box-a", "real")
		log.Finish(finished, domain.RequestOutcome{Status: http.StatusOK})
	}

	outside := func(r *http.Request) { r.RemoteAddr = "203.0.113.9:5000" }
	w := sendAs(h, "GET", "/internal/stats/requests", aliceKey, "", outside)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "box-a", "a client does not see the machine behind the link")
	var got requestStatsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got.Live, 1)
	assert.Empty(t, got.Live[0].Behind)
	require.Len(t, got.Recent, 1)
	assert.Equal(t, "north", got.Recent[0].Host, "the link itself is still named")
	assert.Empty(t, got.Recent[0].Behind)
	require.Len(t, got.Models, 1)
	assert.Empty(t, got.Models[0].Behind)

	assert.Equal(t, "box-a", log.KeptSummaries(nil).Models[0].Behind, "the kept result is not taken from a client")
}

// An operator is no client, so the machine behind the link is still named, as the endpoints
// list names the peer's hosts to whoever is no client.
func TestRequestStatsHandler_OperatorSeesTheMachine(t *testing.T) {
	t.Parallel()
	app := &Application{logger: &mockStyledLogger{}}
	log := stats.NewRequestLog()
	app.SetRequestLog(log)

	running := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "now", Client: "alice", Model: "m"}, domain.StickyAffinity{})
	running.Attempt(&domain.Endpoint{Name: "north", Peer: true}, "m")
	running.NotePeerAnswer("box-a", "real")

	finished := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "done", Client: "alice", Model: "m"}, domain.StickyAffinity{})
	finished.Attempt(&domain.Endpoint{Name: "north", Peer: true}, "m")
	finished.NotePeerAnswer("box-a", "real")
	log.Finish(finished, domain.RequestOutcome{Status: http.StatusOK})

	w := httptest.NewRecorder()
	app.requestStatsHandler(w, httptest.NewRequest(http.MethodGet, "/internal/stats/requests", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got requestStatsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got.Live, 1)
	assert.Equal(t, "box-a", got.Live[0].Behind)
	require.Len(t, got.Recent, 1)
	assert.Equal(t, "box-a", got.Recent[0].Behind)
	require.Len(t, got.Models, 1)
	assert.Equal(t, "box-a", got.Models[0].Behind)
}

func TestRequestStatsHandler_Recent(t *testing.T) {
	t.Parallel()
	app := &Application{logger: &mockStyledLogger{}}
	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		app.requestStatsHandler(w, httptest.NewRequest("GET", "/internal/stats/requests"+query, nil))
		return w
	}
	for _, list := range []string{"live", "models", "tasks", "recent"} {
		assert.Contains(t, get("").Body.String(), `"`+list+`":[]`, "lists even without a log")
	}
	log := stats.NewRequestLog()
	app.SetRequestLog(log)
	for range defaultRecentRequests + 10 {
		progress := log.Begin(domain.RequestAbout{Started: time.Now()}, domain.StickyAffinity{})
		progress.Attempt(&domain.Endpoint{Name: "host"}, "m")
		log.Finish(progress, domain.RequestOutcome{})
	}
	for query, want := range map[string]int{"": defaultRecentRequests, "?recent=0": 0, "?recent=3": 3, "?recent=500": defaultRecentRequests + 10} {
		var got requestStatsResponse
		require.NoError(t, json.Unmarshal(get(query).Body.Bytes(), &got))
		assert.Len(t, got.Recent, want, query)
		assert.Equal(t, defaultRecentRequests+10, got.Kept)
	}
	for _, bad := range []string{"-1", "501", "all"} {
		assert.Equal(t, http.StatusBadRequest, get("?recent="+bad).Code)
	}
}

// One model, one name on the page: the record takes the spelling of the host that answers, so
// both spellings of a model stand in one row, through either engine.
func TestRequestStats_HostSpelling(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{"sherpa", "olla"} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			h, log := recordingHarness(t, engine, statusRoutes()[0], answeringBackend(t, "stop", true).URL)
			ep := h.fleet.endpoints[0]
			ep.Availability = domain.NewAvailability(nil, false, 0)
			ep.Availability.SetInstalled([]domain.InstalledModel{{Name: "Qwen2.5:0.5B"}})
			for _, model := range []string{"qwen2.5:0.5b", "Qwen2.5:0.5b"} {
				require.Equal(t, http.StatusOK, h.post(model, false).Code, model)
			}
			records := log.Recent(nil, 10)
			require.Len(t, records, 2)
			for _, record := range records {
				assert.Equal(t, "Qwen2.5:0.5B", record.Model)
				assert.Equal(t, "ollama-1", record.Host)
			}
			w := httptest.NewRecorder()
			h.fleet.app.requestStatsHandler(w, httptest.NewRequest(http.MethodGet, "/internal/stats/requests?recent=10", nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var got requestStatsResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			require.Len(t, got.Models, 1)
			assert.Equal(t, "Qwen2.5:0.5B", got.Models[0].Model)
			require.Len(t, got.Recent, 2)
			for _, record := range got.Recent {
				assert.Equal(t, "Qwen2.5:0.5B", record.Model)
			}
		})
	}
}
