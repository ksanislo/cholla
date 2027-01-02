package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thushan/olla/internal/adapter/balancer"
	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// remembering is a ChatMemory that holds one conversation's last answer.
type remembering struct {
	prompt    domain.ChatPrompt
	known     bool
	forgotten bool
	notes     int
	// unpinned stands for a conversation that the sticky sessions no longer keep.
	unpinned bool
}

func (m *remembering) Pinned(context.Context) bool { return !m.unpinned }

func (m *remembering) PromptOf(_ context.Context, model string) (domain.ChatPrompt, bool) {
	if !m.known || m.prompt.Model != model {
		return domain.ChatPrompt{}, false
	}
	return m.prompt, true
}

func (m *remembering) NotePrompt(_ context.Context, prompt domain.ChatPrompt) {
	m.prompt, m.known, m.notes = prompt, true, m.notes+1
}

func (m *remembering) ForgetPrompt(context.Context) {
	m.prompt, m.known, m.forgotten = domain.ChatPrompt{}, false, true
}

const (
	longChatReported    int64 = 172015 // what the host's answer of the turn before said
	longChatWords             = 62314  // repetitions of "some words ", 11 bytes each
	longChatAnswer            = 65536  // what this turn's answer may have
	longChatHostContext       = 294912 // the host's own
)

// chatBody is a chat of words repetitions of "some words " and whatever else the turn adds.
func chatBody(words int, tail string) string {
	return `{"model":"m","max_tokens":65536,"messages":[{"role":"user","content":"` +
		strings.Repeat("some words ", words) + `"` + tail + `]}`
}

func longChatHost() *domain.Endpoint {
	host := &domain.Endpoint{Name: "host", URLString: "http://host", ContextSize: longChatHostContext}
	host.Availability = domain.NewAvailability(nil, false, 0)
	host.Availability.SetBackend(domain.BackendState{
		At: time.Now(),
		// A median of 3.3, which the careful share takes down to 2.97.
		Traits: map[string]domain.ModelTraits{"m": {BytesPerToken: 3.3}},
	})
	return host
}

func chatCtx(t *testing.T, memory domain.ChatMemory) context.Context {
	ctx := constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{
		Key: "conv:0123456789abcdef", Source: "conversation", Lookup: []string{"conv:0123456789abcdef"},
	})
	if memory != nil {
		ctx = domain.WithChatMemory(ctx, memory)
	}
	return ctx
}

// TestExecuteWithRetry_KeepsALongChatOnTheHostThatAlreadyReadIt is the case from the report:
// the host had answered a 172,015 token turn a moment ago, and this one, a little longer, was
// taken by the estimate for 296,350 tokens, above its 294,912, so the chat was sent away from
// its own empty host and read again elsewhere from the beginning.
func TestExecuteWithRetry_KeepsALongChatOnTheHostThatAlreadyReadIt(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	earlier := chatBody(longChatWords, "}")
	memory := &remembering{known: true, prompt: domain.ChatPrompt{
		Bytes: h.measureText([]byte(earlier)).bytes, Tokens: longChatReported, Model: "m",
	}}
	endpoints := []*domain.Endpoint{longChatHost(), {Name: "other", URLString: "http://other", ContextSize: 1048576}}
	asked := ""
	err := h.ExecuteWithRetry(chatCtx(t, memory), httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(chatBody(longChatWords, `},{"role":"assistant","content":"sure"},{"role":"user","content":"and on"}`))),
		endpoints, &firstSelector{}, &ports.RequestStats{Model: "m"},
		func(_ context.Context, _ http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
			asked = e.Name
			return nil
		})
	if err != nil {
		t.Fatalf("%v", err)
	}
	if asked != "host" {
		t.Errorf("the chat went to %q, want the host that already read it", asked)
	}
}

// TestPromptTokens is rules 2 and 3: the number the host reported is the start, what the body
// has grown by is all that is added, and the estimate stays between the least any text could
// be and today's own.
func TestPromptTokens(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	const perToken = 2.97 // the 3.3 the host measured, with the careful share off it
	body := []byte(chatBody(longChatWords, "}"))
	now := h.measureText(body)
	guess := now.tokens(perToken)
	// 2,970 bytes more than the turn before, which at 2.97 each is 999 tokens.
	said := domain.ChatPrompt{Bytes: now.bytes - 2970, Tokens: 200000, Model: "m"}

	for _, tt := range []struct {
		name   string
		prompt domain.ChatPrompt
		known  bool
		model  string
		want   int64
	}{
		{name: "what has been added is all that is added", prompt: said, known: true, model: "m", want: 200999},
		{name: "no number at all", known: false, model: "m", want: guess},
		{name: "another model", prompt: said, known: true, model: "n", want: guess},
		{name: "a body that has grown", prompt: domain.ChatPrompt{Bytes: now.bytes, Tokens: 200000, Model: "m"}, known: true, model: "m", want: 200000},
		{name: "a shorter body is guessed anew", prompt: domain.ChatPrompt{Bytes: now.bytes + 10, Tokens: 200000, Model: "m"}, known: true, model: "m", want: guess},
		{name: "never below bytes over six", prompt: domain.ChatPrompt{Bytes: now.bytes - 10, Tokens: 1000, Model: "m"}, known: true, model: "m",
			want: int64(float64(now.bytes)/minBytesPerToken + now.blobs)},
		{name: "never above the guess", prompt: domain.ChatPrompt{Bytes: now.bytes - 10, Tokens: 900000, Model: "m"}, known: true, model: "m", want: guess},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := chatCtx(t, &remembering{prompt: tt.prompt, known: tt.known})
			if got := h.promptTokens(ctx, tt.model, perToken, now); got != tt.want {
				t.Errorf("got %d tokens, want %d (the guess is %d)", got, tt.want, guess)
			}
		})
	}
}

// TestPromptTokens_WithABlob is rule 3: the encoded data counts as it does today, above the
// least that the text alone could be.
func TestPromptTokens_WithABlob(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	const perToken = 2.97
	body := []byte(chatBody(100, `"},{"role":"user","content":"data:image/png;base64,`+strings.Repeat("iVBORw0KGgo", 4000)+`"}]}`))
	now := h.measureText(body)
	require := func(ok bool) {
		if !ok {
			t.Fatal("the body has no encoded data to count")
		}
	}
	require(now.blobs > 0)
	said := domain.ChatPrompt{Bytes: now.bytes - 10, Tokens: 10, Model: "m"}
	ctx := chatCtx(t, &remembering{prompt: said, known: true})
	want := int64(float64(now.bytes)/minBytesPerToken + now.blobs)
	if got := h.promptTokens(ctx, "m", perToken, now); got != want {
		t.Errorf("got %d tokens, want %d", got, want)
	}
}

// TestExecuteWithRetry_RemembersWhatTheAnswerSaid is rule 3 for the two APIs: the number kept
// is the whole prompt, the cached part included, whichever way the host writes it.
func TestExecuteWithRetry_RemembersWhatTheAnswerSaid(t *testing.T) {
	for _, tt := range []struct {
		name, answer string
		want         int64
	}{
		{
			name:   "OpenAI counts the cached part in",
			answer: `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":60}}}`,
			want:   100,
		},
		{
			name:   "Anthropic counts it apart",
			answer: `{"type":"message","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":80,"cache_creation_input_tokens":5,"output_tokens":2}}`,
			want:   95,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
			memory := &remembering{}
			body := chatBody(longChatWords, "}")
			progress := domain.NewRequestProgress(domain.RequestAbout{Model: "m"})
			ctx := domain.WithRequestProgress(chatCtx(t, memory), progress)
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(),
				httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)),
				[]*domain.Endpoint{longChatHost(), {Name: "other", URLString: "http://other", ContextSize: 1048576}},
				&firstSelector{}, &ports.RequestStats{Model: "m"},
				func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					// What the engine does with the answer it was given.
					resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(tt.answer))}
					WatchAnswer(ctx, resp, nil)
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					w.WriteHeader(http.StatusOK)
					return nil
				})
			if err != nil {
				t.Fatalf("%v", err)
			}
			if memory.notes != 1 {
				t.Fatalf("noted %d times", memory.notes)
			}
			if memory.prompt.Tokens != tt.want {
				t.Errorf("kept %d tokens, want %d", memory.prompt.Tokens, tt.want)
			}
			if want := h.measureText([]byte(body)).bytes; memory.prompt.Bytes != want {
				t.Errorf("kept %d bytes, want %d", memory.prompt.Bytes, want)
			}
			if memory.prompt.Model != "m" {
				t.Errorf("kept the model %q", memory.prompt.Model)
			}
		})
	}
}

// TestExecuteWithRetry_RemembersOnlyWhatIsWorthKeeping says where reading a body for its own
// sake begins: a chat that fits everywhere is still counted, as its next turn may not fit, and
// a short one is not read at all.
func TestExecuteWithRetry_RemembersOnlyWhatIsWorthKeeping(t *testing.T) {
	for _, tt := range []struct {
		name  string
		words int
		want  int
	}{
		{name: "a chat that fits everywhere", words: 2000, want: 1},
		{name: "a short one", words: 40, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
			memory := &remembering{}
			body := chatBody(tt.words, "}")
			progress := domain.NewRequestProgress(domain.RequestAbout{Model: "m"})
			ctx := domain.WithRequestProgress(chatCtx(t, memory), progress)
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(),
				httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)),
				[]*domain.Endpoint{{Name: "host", URLString: "http://host", ContextSize: 1048576}},
				&firstSelector{}, &ports.RequestStats{Model: "m"},
				func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":1000}}`))}
					WatchAnswer(ctx, resp, nil)
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					w.WriteHeader(http.StatusOK)
					return nil
				})
			if err != nil {
				t.Fatalf("%v", err)
			}
			if memory.notes != tt.want {
				t.Errorf("noted %d times, want %d", memory.notes, tt.want)
			}
		})
	}
}

// TestExecuteWithRetry_CountsOnlyWhatAPinCouldHold is the other half of that: a request whose
// conversation the sticky sessions do not keep, or where there is no ratio to count by, is not
// read for a number that nothing will ever use.
func TestExecuteWithRetry_CountsOnlyWhatAPinCouldHold(t *testing.T) {
	for _, tt := range []struct {
		name     string
		memory   *remembering
		perToken float64
		want     int
	}{
		{name: "a conversation that is kept", memory: &remembering{}, perToken: 3.5, want: 1},
		{name: "one the sessions do not keep", memory: &remembering{unpinned: true}, perToken: 3.5, want: 0},
		{name: "and no ratio to count by", memory: &remembering{}, perToken: 0, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: tt.perToken})
			memory := tt.memory
			progress := domain.NewRequestProgress(domain.RequestAbout{Model: "m"})
			ctx := domain.WithRequestProgress(chatCtx(t, memory), progress)
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(),
				httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
					strings.NewReader(chatBody(longChatWords, "}"))),
				[]*domain.Endpoint{{Name: "host", URLString: "http://host", ContextSize: 1048576}},
				&firstSelector{}, &ports.RequestStats{Model: "m"},
				func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":1000}}`))}
					WatchAnswer(ctx, resp, nil)
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					w.WriteHeader(http.StatusOK)
					return nil
				})
			if err != nil {
				t.Fatalf("%v", err)
			}
			if memory.notes != tt.want {
				t.Errorf("noted %d times, want %d", memory.notes, tt.want)
			}
		})
	}
}

// TestExecuteWithRetry_TooLongForgetsTheChat is rule 4: a host that refuses the request as too
// long is passed by for one with more room, and what was remembered of the conversation is of
// no use afterwards.
func TestExecuteWithRetry_TooLongForgetsTheChat(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	memory := &remembering{known: true, prompt: domain.ChatPrompt{Bytes: 1000, Tokens: 900, Model: "m"}}
	refusal := &RefusalError{
		Cause: ErrTooLong, Endpoint: "a", Status: 400,
		Body: []byte(`{"error":{"prompt_tokens":900,"max_tokens":200,"limit":1000}}`),
	}
	tried := ""
	err := h.ExecuteWithRetry(chatCtx(t, memory), httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}")),
		[]*domain.Endpoint{
			{Name: "a", URLString: "http://a", ContextSize: 1000},
			{Name: "b", URLString: "http://b", ContextSize: 4000},
		}, &firstSelector{}, &ports.RequestStats{Model: "m"},
		func(_ context.Context, _ http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
			tried += e.Name + " "
			if e.Name == "a" {
				return refusal
			}
			return nil
		})
	if err != nil {
		t.Fatalf("%v", err)
	}
	if tried != "a b " {
		t.Errorf("tried %q, want the host with more room after the one that refused", tried)
	}
	if !memory.forgotten || memory.known {
		t.Errorf("what was remembered is still there: %+v", memory.prompt)
	}
}

// TestExecuteWithRetry_NothingWhenTheAnswerSaysNothing keeps no number for a conversation whose
// host did not say how long its prompt was.
func TestExecuteWithRetry_NothingWhenTheAnswerSaysNothing(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	memory := &remembering{}
	body := chatBody(longChatWords, "}")
	err := h.ExecuteWithRetry(chatCtx(t, memory), httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)),
		[]*domain.Endpoint{longChatHost()}, &firstSelector{}, &ports.RequestStats{Model: "m"},
		func(_ context.Context, _ http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
			return nil
		})
	if err != nil || memory.notes != 0 || memory.known {
		t.Errorf("%d notes, known %t, %v", memory.notes, memory.known, err)
	}
}

// aChatOfTheReport is the chat of the plan: 685,518 bytes with 65,536 tokens for the answer.
const aChatOfTheReport = 685518

// turnsOfAChat is how many turns it grows over, and its last turn is the chat of the report.
const turnsOfAChat = 50

// wordsAt is the chat at a turn: it grows towards the size of the report and ends there.
func wordsAt(turn int) int {
	if turn == turnsOfAChat-1 {
		return longChatWords // 685,528 bytes
	}
	return 700 + turn*1258
}

// TestExecuteWithRetry_AChatThatGrowsOverFiftyTurns is the addition of the manager: a chat that
// grows over fifty turns on one host, 4.0 bytes a token in truth and 2.97 by the ratio, stays on
// that host, and its estimate never runs far ahead of the truth. Through the real retry handler
// and the real sticky selector, so that the number really is kept with the pin.
func TestExecuteWithRetry_AChatThatGrowsOverFiftyTurns(t *testing.T) {
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 3.5})
	sessions := balancer.NewStickySessionWrapper(&firstSelector{}, config.StickySessionConfig{
		Enabled: true, IdleTTLSeconds: 60, MaxSessions: 100, KeySources: []string{balancer.StickySourceConversation},
	})
	sessions.Start()
	t.Cleanup(sessions.Stop)
	endpoints := []*domain.Endpoint{
		longChatHost(),
		{Name: "other", URLString: "http://other", ContextSize: 1048576, Status: domain.StatusHealthy},
	}
	const truth, perToken = 4.0, 2.97 // what the host takes, and what the ratio says

	before, previous := 0, ""
	worst, atTheReport := 0.0, 0
	for turn := range turnsOfAChat {
		body := chatBody(wordsAt(turn), "}")
		key := fmt.Sprintf("conv:%016d", turn)
		lookup := []string{key}
		if previous != "" {
			lookup = append(lookup, previous)
		}
		ctx := constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{
			Key: key, Source: balancer.StickySourceConversation, Lookup: lookup, Tags: []string{domain.ChatTag(key)},
		})
		ctx = domain.WithChatMemory(ctx, sessions)
		ctx = domain.WithRequestProgress(ctx, domain.NewRequestProgress(domain.RequestAbout{Model: "m"}))

		// What the host will say of this turn, and what the estimate makes of it before.
		said := int64(len(body) / int(truth))
		guessed := h.promptTokens(ctx, "m", perToken, h.measureText([]byte(body)))
		if turn > 0 {
			// The first turn has nothing to build on, so the ratio is all it has. After that
			// the growth of this turn counted by the ratio is allowed on top of the truth.
			if allowance := float64(said)*1.02 + float64(len(body)-before)/perToken; float64(guessed) > allowance {
				t.Errorf("turn %d of %d bytes: estimate %d is above the allowance %v of a truth of %d",
					turn, len(body), guessed, allowance, said)
			}
			if atTheReport == 0 && len(body) >= aChatOfTheReport {
				atTheReport = turn
				t.Logf("turn %d is the chat of the report: %d bytes, %d tokens by the host, %d by the estimate",
					turn, len(body), said, guessed)
			}
		}
		if ratio := float64(guessed) / float64(said); turn > 0 && ratio > worst {
			worst = ratio
		}

		asked := ""
		err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(),
			httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body))),
			endpoints, sessions, &ports.RequestStats{Model: "m"},
			func(_ context.Context, w http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
				asked = e.Name
				answer := `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":` +
					strconv.FormatInt(said, 10) + `,"completion_tokens":2}}`
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(answer))}
				WatchAnswer(ctx, resp, nil)
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				w.WriteHeader(http.StatusOK)
				return nil
			})
		if err != nil {
			t.Fatalf("turn %d of %d bytes: %v", turn, len(body), err)
		}
		if asked != "host" {
			t.Fatalf("turn %d of %d bytes went to %q, want the host that has been reading it", turn, len(body), asked)
		}
		before, previous = len(body), key
	}

	// The last turn is the chat of the report, and the ratio alone would have sent it away:
	// 230,814 tokens for the prompt plus the 65,536 it allows is above the host's 294,912.
	if atTheReport == 0 {
		t.Fatal("the chat never reached the size of the report")
	}
	if away := float64(aChatOfTheReport)/perToken + longChatAnswer; away <= longChatHostContext {
		t.Errorf("the ratio alone would have kept a chat of %d bytes at %v tokens, inside the host", aChatOfTheReport, away)
	}
	t.Logf("%d turns to %d bytes, the estimate never above %.4f of the truth", turnsOfAChat, before, worst)
}
