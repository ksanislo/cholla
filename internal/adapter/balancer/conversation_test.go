package balancer

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func conversationConfig() config.StickySessionConfig {
	return config.StickySessionConfig{
		Enabled:        true,
		IdleTTLSeconds: 60,
		MaxSessions:    10000,
		KeySources:     []string{"session_header", StickySourceConversation},
	}
}

func conversationCtx(t *testing.T, path, body string) (context.Context, *StickyOutcome) {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	outcome := &StickyOutcome{}
	ctx := constants.WithStickyAffinity(t.Context(), ComputeStickyAffinity(r, "m", conversationConfig(), []byte(body)))
	return constants.WithStickyOutcome(ctx, outcome), outcome
}

func newConversationWrapper(t *testing.T) *StickySessionWrapper {
	t.Helper()
	w := NewStickySessionWrapper(NewPrioritySelector(NewTestStatsCollector()), conversationConfig())
	w.Start()
	t.Cleanup(w.Stop)
	return w
}

// conversationFleet returns two backends; the first is preferred but holds one request.
func conversationFleet() (primary, backup *domain.Endpoint) {
	primary = createPriorityEndpoint("primary", 11434, domain.StatusHealthy, 200)
	primary.MaxActive = 1
	backup = createPriorityEndpoint("backup", 11435, domain.StatusHealthy, 100)
	return primary, backup
}

func TestConversation_EveryLaterTurnHits(t *testing.T) {
	const big = `"tools":[{"type":"function","function":{"name":"f","description":"` // padded below
	tools := big + strings.Repeat("x", 4096) + `"}}],`
	image := strings.Repeat("A", 2<<20)

	tests := []struct {
		name  string
		path  string
		turns []string
	}{
		{"openai", "/v1/chat/completions", []string{
			`{"messages":[{"role":"user","content":"a"}]}`,
			`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`,
			`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"},{"role":"assistant","content":"d"},{"role":"user","content":"e"}]}`,
		}},
		{"system prompt changes every turn", "/v1/chat/completions", []string{
			`{"messages":[{"role":"system","content":"10:01"},{"role":"user","content":"a"}]}`,
			`{"messages":[{"role":"system","content":"10:02"},{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`,
		}},
		{"openai tool loop with regenerated ids", "/v1/chat/completions", []string{
			`{` + tools + `"messages":[{"role":"user","content":"a"}]}`,
			`{` + tools + `"messages":[{"role":"user","content":"a"},{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"1","content":"r"}]}`,
			`{` + tools + `"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"","tool_calls":[{"id":"9","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"9","content":"r"},{"role":"assistant","content":"done"},{"role":"user","content":"next"}]}`,
		}},
		{"anthropic moves cache_control and drops thinking", "/v1/messages", []string{
			`{"system":"s1","messages":[{"role":"user","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}]}]}`,
			`{"system":"s2","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"tool_use","id":"t1","name":"f","input":{"p":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"r","cache_control":{"type":"ephemeral"}}]}]}`,
			`{"system":"s3","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{ "p": 1 }}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"r"}]}]},{"role":"assistant","content":"ok"},{"role":"user","content":"b"}]}`,
		}},
		{"ollama with a body over 1MB", "/api/chat", []string{
			`{"messages":[{"role":"user","content":"a","images":["` + image + `"]}]}`,
			`{"messages":[{"role":"user","content":"a","images":["` + image + `"]},{"role":"assistant","content":"b","thinking":"x"},{"role":"user","content":"c"}]}`,
		}},
		{"responses from a bare string", "/v1/responses", []string{
			`{"input":"a"}`,
			`{"input":[{"role":"user","content":[{"type":"input_text","text":"a"}]},{"type":"reasoning","summary":[]},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"r"}]}`,
			`{"input":[{"type":"message","role":"user","content":"a"},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"r"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"d"}]},{"role":"user","content":"e"}]}`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newConversationWrapper(t)
			primary, backup := conversationFleet()
			endpoints := []*domain.Endpoint{primary, backup}

			// Start on the backup, so a miss on a later turn shows as a move.
			w.IncrementConnections(primary)
			for i, body := range tt.turns {
				ctx, outcome := conversationCtx(t, tt.path, body)
				got, err := w.Select(ctx, endpoints)
				if err != nil {
					t.Fatal(err)
				}
				want := "hit"
				if i == 0 {
					want = "miss"
					w.DecrementConnections(primary)
				}
				if got != backup || outcome.Result != want || outcome.Source != StickySourceConversation {
					t.Fatalf("turn %d: got %s %+v, want backup %s", i+1, got.Name, *outcome, want)
				}
			}
			// Resending the last turn unchanged is a regenerate.
			ctx, outcome := conversationCtx(t, tt.path, tt.turns[len(tt.turns)-1])
			if got, err := w.Select(ctx, endpoints); err != nil || got != backup || outcome.Result != "hit" {
				t.Fatalf("regenerate: got %v, %v, %+v", got, err, *outcome)
			}
		})
	}
}

func TestConversation_NewChatsSpreadDespiteSharedPrompt(t *testing.T) {
	w := newConversationWrapper(t)
	primary, backup := conversationFleet()
	primary.MaxActive, backup.MaxActive = 25, 25
	system := strings.Repeat("shared ", 2000)
	count := map[string]int{}
	for i := range 50 {
		ctx, outcome := conversationCtx(t, "/v1/chat/completions",
			fmt.Sprintf(`{"messages":[{"role":"system","content":%q},{"role":"user","content":"chat %d"}]}`, system, i))
		got, err := w.Select(ctx, []*domain.Endpoint{primary, backup})
		if err != nil || outcome.Result != "miss" {
			t.Fatalf("chat %d: %v, %+v", i, err, *outcome)
		}
		w.IncrementConnections(got)
		count[got.Name]++
	}
	if count["primary"] != 25 || count["backup"] != 25 {
		t.Fatalf("chats did not spread by capacity: %v", count)
	}
}

func TestConversation_PinLifecycle(t *testing.T) {
	w := newConversationWrapper(t)
	primary, backup := conversationFleet()
	both := []*domain.Endpoint{primary, backup}
	turn := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"messages":[{"role":"user","content":"0"}`)
		for i := range n - 1 {
			fmt.Fprintf(&b, `,{"role":"assistant","content":"a%d"},{"role":"user","content":"u%d"}`, i, i)
		}
		b.WriteString(`]}`)
		return b.String()
	}
	check := func(n int, endpoints []*domain.Endpoint, want *domain.Endpoint, result string) {
		t.Helper()
		ctx, outcome := conversationCtx(t, "/v1/chat/completions", turn(n))
		got, err := w.Select(ctx, endpoints)
		if err != nil || got != want || outcome.Result != result {
			t.Fatalf("turn %d: got %v, %v, %+v, want %s %s", n, got, err, *outcome, want.Name, result)
		}
	}

	check(1, both, primary, "miss")
	w.IncrementConnections(primary)
	check(2, both, primary, "hit") // over max_active

	// A health flap between turns purges pins; this one must survive it.
	w.PurgeDeadEndpoints([]*domain.Endpoint{backup})
	check(3, both, primary, "hit")

	// Offline, or failed over within one request: move once, then stay put.
	check(4, []*domain.Endpoint{backup}, backup, "repin")
	w.DecrementConnections(primary)
	check(5, both, backup, "hit")

	if s := w.Stats(); s.Hits < 3 || s.Misses != 1 {
		t.Errorf("stats count per-key probes: %+v", s)
	}
}

func TestConversation_DistinctHistoriesDiffer(t *testing.T) {
	const call = `{"role":"user","content":"a"},{"role":"assistant","tool_calls":[{"id":"1","function":{"name":"f","arguments":"x"}},{"id":"2","function":{"name":"f","arguments":"y"}}]}`
	bodies := map[string]string{
		"base":            `{"role":"user","content":"ab"}`,
		"split":           `{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`,
		"two messages":    `{"role":"user","content":"a"},{"role":"user","content":"b"}`,
		"other role":      `{"role":"tool","content":"ab"}`,
		"image":           `{"role":"user","content":[{"type":"text","text":"ab"},{"type":"image_url","image_url":{"url":"u1"}}]}`,
		"other image":     `{"role":"user","content":[{"type":"text","text":"ab"},{"type":"image_url","image_url":{"url":"u2"}}]}`,
		"unknown block":   `{"role":"user","content":[{"type":"text","text":"ab"},{"type":"new","v":1}]}`,
		"unknown block 2": `{"role":"user","content":[{"type":"text","text":"ab"},{"type":"new","v":2}]}`,
		"results":         call + `,{"role":"tool","tool_call_id":"1","content":"p"},{"role":"tool","tool_call_id":"2","content":"q"}`,
		"results swapped": call + `,{"role":"tool","tool_call_id":"2","content":"p"},{"role":"tool","tool_call_id":"1","content":"q"}`,
	}
	seen := map[string]string{}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for name, messages := range bodies {
		affinity, ok := conversationAffinity(r, []byte(`{"messages":[`+messages+`]}`), "m")
		if !ok {
			t.Fatalf("%s: no key", name)
		}
		if other, dup := seen[affinity.Key]; dup {
			t.Errorf("%s and %s share a key", name, other)
		}
		seen[affinity.Key] = name
	}
	a, _ := conversationAffinity(r, []byte(`{"messages":[{"role":"user","content":"a"}]}`), "m1")
	b, _ := conversationAffinity(r, []byte(`{"messages":[{"role":"user","content":"a"}]}`), "m2")
	if a.Key == b.Key {
		t.Error("keys must be scoped to the model")
	}
}

func TestConversation_FallsThroughWithoutHistory(t *testing.T) {
	cfg := conversationConfig()
	cfg.KeySources = []string{StickySourceConversation, "ip"}
	for path, body := range map[string]string{
		"/v1/chat/completions": `{"messages":[{"role":"user"`,
		"/v1/completions":      `{"prompt":"a"}`,
		"/v1/embeddings":       `{"input":"a"}`,
		"/v1/responses":        `{"previous_response_id":"r1","input":[{"role":"user","content":"a"}]}`,
		"/v1/messages":         `{"messages":[{"role":"system","content":"only"}]}`,
		"/api/chat":            ``,
	} {
		r := httptest.NewRequest("POST", path, nil)
		if got := ComputeStickyAffinity(r, "m", cfg, []byte(body)); got.Source != "ip" || got.Lookup != nil {
			t.Errorf("%s: got %+v, want the ip source", path, got)
		}
	}
}

func TestNeedsFullBody(t *testing.T) {
	r := httptest.NewRequest("POST", "/", nil)
	if !NeedsFullBody(r, conversationConfig()) {
		t.Error("conversation source needs the body")
	}
	r.Header.Set(constants.HeaderXOllaSessionID, "s")
	if !NeedsFullBody(r, conversationConfig()) {
		t.Error("a chat is recognised by its history as well as its session ID")
	}
	if NeedsFullBody(r, defaultStickyConfig()) {
		t.Error("existing sources must not buffer the body")
	}
	cfg := conversationConfig()
	cfg.KeySources = append(cfg.KeySources, "conversaton")
	if got := UnknownKeySources(cfg); len(got) != 1 || got[0] != "conversaton" {
		t.Errorf("UnknownKeySources = %v", got)
	}
}

func TestConversationAffinity_NestedTooDeeply(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("[", 9_000_000) + strings.Repeat("]", 9_000_000)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	_, ok := conversationAffinity(r, []byte(`{"messages":[{"role":"user","content":"hi"}],"x":`+deep+`}`), "m")
	if ok {
		t.Error("a body that is nested too deeply was looked through")
	}
}
