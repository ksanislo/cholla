package core

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func rawFields(t testing.TB, text string) map[string]json.RawMessage {
	t.Helper()
	if text == "" {
		return nil
	}
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(text), &fields))
	return fields
}

func TestAddRequestFields(t *testing.T) {
	const chat, messages = "/v1/chat/completions", "/v1/messages"
	const noThinking = `{"chat_template_kwargs":{"enable_thinking":false}}`
	for name, tt := range map[string]struct{ path, body, set, setFor, force, want string }{
		"added first":           {path: chat, body: `{ "model":"m" }`, set: `{"top_p":0.5,"stop":["x"]}`, want: `{"stop":["x"],"top_p":0.5, "model":"m" }`},
		"empty body":            {path: chat, body: `{}`, set: `{"a":1,"b":2}`, want: `{"a":1,"b":2}`},
		"the client's stays":    {path: chat, body: `{"top_p":0.9}`, set: `{"top_p":0.5}`, want: `{"top_p":0.9}`},
		"unless forced":         {path: chat, body: `{"top_p":0.9,"n":1}`, force: `{"top_p":0.5}`, want: `{"top_p":0.5,"n":1}`},
		"forced in repeats too": {path: chat, body: `{"top_p":0.9,"top_p":0.8}`, force: `{"top_p":0.5}`, want: `{"top_p":0.5,"top_p":0.5}`},
		"null is not sent":      {path: chat, body: `{"top_p":null}`, set: `{"top_p":0.5}`, want: `{"top_p":0.5}`},
		"objects are merged":    {path: chat, body: `{"chat_template_kwargs":{"x":1}}`, set: noThinking, want: `{"chat_template_kwargs":{"enable_thinking":false,"x":1}}`},
		"inner values stay":     {path: chat, body: `{"chat_template_kwargs":{"enable_thinking":true}}`, set: noThinking, want: `{"chat_template_kwargs":{"enable_thinking":true}}`},
		"inner values forced":   {path: chat, body: `{"chat_template_kwargs":{"enable_thinking":true,"x":1}}`, force: noThinking, want: `{"chat_template_kwargs":{"enable_thinking":false,"x":1}}`},
		"the model's own first": {path: chat, body: `{"model":"m"}`, set: `{"top_p":0.5,"top_k":1}`, setFor: `{"top_p":0.7}`, want: `{"top_k":1,"top_p":0.7,"model":"m"}`},
		"the other name":        {path: chat, body: `{"max_completion_tokens":9}`, set: `{"max_tokens":5}`, want: `{"max_completion_tokens":9}`},
		"the other name forced": {path: chat, body: `{"max_completion_tokens":9}`, force: `{"max_tokens":5}`, want: `{"max_completion_tokens":5}`},
		"numbers keep digits":   {path: chat, body: `{"chat_template_kwargs":{"id":12345678901234567890}}`, set: noThinking, want: `{"chat_template_kwargs":{"enable_thinking":false,"id":12345678901234567890}}`},
		"text is no field":      {path: chat, body: `{"messages":[{"content":"\"top_p\":1"}]}`, set: `{"top_p":0.5}`, want: `{"top_p":0.5,"messages":[{"content":"\"top_p\":1"}]}`},
		"not for OpenAI":        {path: chat, body: `{"model":"m"}`, set: `{"thinking":{"type":"disabled"}}`, want: `{"model":"m"}`},
		"for Anthropic":         {path: messages, body: `{"model":"m"}`, set: `{"thinking":{"type":"disabled"},"frequency_penalty":1}`, want: `{"thinking":{"type":"disabled"},"model":"m"}`},
		"template on Anthropic": {path: messages, body: `{"model":"m"}`, set: noThinking, want: `{"chat_template_kwargs":{"enable_thinking":false},"model":"m"}`},
		"unless it says itself": {path: messages, body: `{"thinking":{"type":"enabled"}}`, set: noThinking, want: `{"thinking":{"type":"enabled"}}`},
		"not for embeddings":    {path: "/v1/embeddings", body: `{"input":"x"}`, set: `{"top_p":0.5}`, want: `{"input":"x"}`},
		"nor for token counts":  {path: "/v1/messages/count_tokens", body: `{"model":"m"}`, set: `{"top_p":0.5}`, want: `{"model":"m"}`},
		"not JSON":              {path: chat, body: `{"model":`, set: `{"top_p":0.5}`, want: `{"model":`},
	} {
		t.Run(name, func(t *testing.T) {
			fields := &domain.RequestFields{Set: rawFields(t, tt.set), Force: rawFields(t, tt.force),
				SetFor: map[string]map[string]json.RawMessage{"M:latest": rawFields(t, tt.setFor), "other": rawFields(t, `{"top_p":0.1}`)}}
			assert.Equal(t, tt.want, string(addRequestFields([]byte(tt.body), tt.path, "m", fields)))
		})
	}
}

func FuzzAddRequestFields(f *testing.F) {
	for _, body := range []string{`{}`, `{"a":1}`, ` { "top_p" : null, "x":{"a":[1]} } `, `{"x":1,"x":{"b":2}}`, `[]`, `{"x":"\u0000"}`} {
		f.Add(body)
	}
	f.Fuzz(func(t *testing.T, body string) {
		fields := &domain.RequestFields{Set: rawFields(t, `{"top_p":0.5,"x":{"y":1}}`), Force: rawFields(t, `{"z":2}`)}
		got := addRequestFields([]byte(body), "/v1/chat/completions", "m", fields)
		if !json.Valid([]byte(body)) || !strings.HasPrefix(strings.TrimLeft(body, " \t\r\n"), "{") {
			assert.Equal(t, body, string(got))
			return
		}
		var now map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got, &now), string(got))
		assert.JSONEq(t, "2", string(now["z"]))
		assert.NotEmpty(t, now["top_p"])
	})
}

// Each attempt starts from what the client sent, so values for one model do not reach another.
func TestRequestFieldsPerAttempt(t *testing.T) {
	task := &domain.RequestTask{Name: "house", Context: 500, Fields: &domain.RequestFields{SetFor: map[string]map[string]json.RawMessage{
		"one": rawFields(t, `{"top_k":1}`), "two": rawFields(t, `{"top_p":2}`),
	}}}
	a, b := &domain.Endpoint{URLString: "http://a"}, &domain.Endpoint{URLString: "http://b", Peer: true}
	ctx := constants.WithModelChoice(t.Context(), domain.NewModelChoice(map[string][]string{"http://a": {"one"}, "http://b": {"two"}}, nil))
	ctx = domain.WithRequestTask(ctx, task)
	for endpoint, want := range map[*domain.Endpoint]string{a: `{"top_k":1,"model":"one"}`, b: `{"top_p":2,"model":"two"}`} {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"house"}`)).WithContext(ctx)
		r.Header.Set(constants.HeaderXOllaTask, "made up")
		r.Header.Set(constants.HeaderXOllaMinContext, "1")
		RewriteModelForAlias(ctx, r, endpoint)
		body := make([]byte, 100)
		n, _ := r.Body.Read(body)
		assert.Equal(t, want, string(body[:n]))
		assert.EqualValues(t, len(want), r.ContentLength)

		out := httptest.NewRequest("POST", "/", nil)
		CopyHeaders(out, r, endpoint)
		assert.Equal(t, map[bool]string{true: "house"}[endpoint.Peer], out.Header.Get(constants.HeaderXOllaTask), "only a peer learns the task")
		assert.Equal(t, map[bool]string{true: "500"}[endpoint.Peer], out.Header.Get(constants.HeaderXOllaMinContext), "or how long its requests may be")
	}
}
