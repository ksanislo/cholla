package balancer

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
)

const secondTurn = `{"prompt_cache_key":"body","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`

func TestSessionIDs(t *testing.T) {
	cfg := config.StickySessionConfig{
		KeySources:        []string{"session_header"},
		SessionHeaders:    []string{"X-Session-Id", "X-Session-Affinity"},
		SessionBodyFields: []string{"prompt_cache_key", "metadata.session"},
	}
	key := func(cfg config.StickySessionConfig, body string, headers ...string) string {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		return ComputeStickyAffinity(r, "m", cfg, []byte(body)).Key
	}
	one := key(cfg, "", "X-Session-Id", "one")
	if one == "" || one != key(cfg, "", "X-Session-Affinity", "one") || one != key(cfg, `{"prompt_cache_key":"one"}`) ||
		one != key(cfg, `{"metadata":{"session":"one"}}`) {
		t.Error("the same ID must give the same key wherever it is")
	}
	if one != key(cfg, `{"prompt_cache_key":"two"}`, "X-Session-Affinity", "two", "X-Session-Id", "one") {
		t.Error("the first configured place wins")
	}
	if key(cfg, "", constants.HeaderXOllaSessionID, "one") != "" {
		t.Error("only the configured headers count")
	}
	if key(cfg, `{"prompt_cache_key":{"x":1}}`) != "" {
		t.Error("only text is an ID")
	}
	if one != key(config.StickySessionConfig{KeySources: cfg.KeySources}, "", constants.HeaderXOllaSessionID, "one") {
		t.Error("the default header must keep its keys")
	}

	r := httptest.NewRequest("POST", "/", nil)
	if !NeedsFullBody(r, cfg) {
		t.Error("the ID may be in the body")
	}
	r.Header.Set("X-Session-Id", "one")
	if NeedsFullBody(r, cfg) {
		t.Error("the header has it")
	}
}

func TestSessionAndHistoryTogether(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set(constants.HeaderXOllaSessionID, "one")
	for _, sources := range [][]string{{"conversation", "session_header"}, {"session_header", "conversation"}} {
		got := ComputeStickyAffinity(r, "m", config.StickySessionConfig{KeySources: sources}, []byte(secondTurn))
		at := slices.Index(got.Lookup, got.Also)
		if got.Source != StickySourceConversation || got.AlsoSource != "session_header" || len(got.Lookup) != 3 {
			t.Fatalf("%v: %+v", sources, got)
		}
		if want := map[string]int{"conversation": 2, "session_header": 0}[sources[0]]; at != want {
			t.Errorf("%v: session is looked up at %d", sources, at)
		}
		if got := ComputeStickyAffinity(r, "m", config.StickySessionConfig{KeySources: sources}, []byte(`{"prompt":"x"}`)); got.Source != "session_header" || got.Lookup != nil {
			t.Errorf("without a history: %+v", got)
		}
	}
}
