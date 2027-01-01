package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorText returns the message of answer after checking that it has the format of api.
func errorText(t *testing.T, api, answer string) (message, kind string) {
	t.Helper()
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(answer), &got), answer)
	if api == "ollama" {
		assert.Len(t, got, 1, answer)
		message, _ = got["error"].(string)
		assert.NotEmpty(t, message, answer)
		return message, ""
	}
	detail, _ := got["error"].(map[string]any)
	if api == "anthropic" {
		assert.Equal(t, "error", got["type"], answer)
		assert.Len(t, detail, 2, answer)
	} else {
		assert.NotContains(t, got, "type", answer)
		// The schema requires all four, with null for nothing.
		for _, field := range []string{"message", "type", "param", "code"} {
			assert.Contains(t, detail, field, answer)
		}
	}
	message, _ = detail["message"].(string)
	kind, _ = detail["type"].(string)
	return message, kind
}

// Programs parse errors, so each refusal has the format of the API that was asked.
func TestRefusalsHaveTheFormatOfTheirAPI(t *testing.T) {
	openAI, ollama := newHost(t, "token-one"), newHost(t, "token-two")
	endpoints := openAI.endpoint("a") + strings.Replace(ollama.endpoint("b"), "openai-compatible", "ollama", 1)
	g := startGateway(t, clientEntry("alice", aliceKey, "", "a", "b"), endpoints)
	ask := func(path, key, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, g.url+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := g.client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s: %s", path, answer)
		return resp.StatusCode, string(answer)
	}
	g.eventually("a to be ready", func() bool {
		status, _ := ask("/olla/proxy/v1/chat/completions", aliceKey, `{"model":"m","messages":[]}`)
		return status == http.StatusOK
	})
	g.eventually("b to be ready", func() bool {
		status, _ := ask("/olla/ollama/v1/chat/completions", aliceKey, `{"model":"nobody-has-it","messages":[]}`)
		return status == http.StatusNotFound
	})

	for path, api := range map[string]string{
		"/olla/proxy/v1/chat/completions": "openai", "/olla/proxy/v1/completions": "openai", "/olla/proxy/v1/embeddings": "openai",
		"/olla/proxy/v1/responses": "openai", "/olla/openai/v1/chat/completions": "openai", "/olla/ollama/v1/chat/completions": "openai",
		"/olla/anthropic/v1/messages": "anthropic", "/olla/proxy/v1/messages": "anthropic",
		"/olla/ollama/api/chat": "ollama", "/olla/ollama/api/generate": "ollama", "/olla/ollama/api/embed": "ollama",
	} {
		t.Run(path, func(t *testing.T) {
			for _, stream := range []string{"", `,"stream":true`} {
				status, answer := ask(path, aliceKey, `{"model":"nobody-has-it","max_tokens":9,"messages":[{"role":"user","content":"hi"}]`+stream+`}`)
				assert.Equal(t, http.StatusNotFound, status, answer)
				message, kind := errorText(t, api, answer)
				assert.Equal(t, "model 'nobody-has-it' not found", message)
				switch api {
				case "openai":
					assert.Equal(t, "invalid_request_error", kind)
					assert.Contains(t, answer, `"param":"model","code":"model_not_found"`)
				case "anthropic":
					assert.Equal(t, "not_found_error", kind)
				}
			}
			status, answer := ask(path, "no-key-of-this-gateway", `{"model":"m"}`)
			assert.Equal(t, http.StatusUnauthorized, status)
			errorText(t, api, answer)
		})
	}

	status, answer := ask("/olla/ollama/api/show", aliceKey, `{"model":"nobody-has-it"}`)
	assert.Equal(t, http.StatusNotImplemented, status)
	errorText(t, "ollama", answer)
}
