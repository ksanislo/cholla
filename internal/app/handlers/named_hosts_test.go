package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func naming(hosts ...string) func(*http.Request) {
	return func(r *http.Request) {
		for _, h := range hosts {
			r.Header.Add(constants.HeaderXOllaHost, h)
		}
		*r = *r.WithContext(domain.WithViaOlla(r.Context()))
	}
}

// The fleet's discovery returns every endpoint whatever the request may use, so this holds on
// each path by its own checks.
func TestNamedHosts_EveryRoute(t *testing.T) {
	t.Parallel()
	const chat, anthropicPath = "/olla/proxy/v1/chat/completions", "/olla/anthropic/v1/messages"
	for _, passthrough := range []bool{true, false} {
		f, h := newClientFleet(t, passthrough, func(c *config.Config) {
			c.Clients[0].ShowHosts = config.ShowHostsFor(domain.HostView{Access: domain.HostsFull, Named: true})
		})
		vllm := f.providers[domain.ProfileVLLM]
		for _, tt := range []struct {
			name, path, key, model string
			hosts                  []string
			backend                *recordingBackend // nil when refused
			status                 int               // of a refusal, 0 for any
			mark                   string
		}{
			{"the host", chat, aliceKey, "mistral-small3.2", []string{"ollama-1"}, f.ollama, 0, ""},
			{"the other one", chat, aliceKey, ctxKeysVllmModel, []string{"vllm-1"}, vllm, 0, ""},
			{"a list", chat, aliceKey, ctxKeysVllmModel, []string{"ollama-1, vllm-1"}, vllm, 0, ""},
			{"a list with a host of others", chat, aliceKey, ctxKeysVllmModel, []string{"lmstudio-1,vllm-1"}, vllm, 0, ""},
			{"no model", chat, aliceKey, "", []string{"vllm-1"}, vllm, 0, ""},
			{"anthropic", anthropicPath, aliceKey, "mistral-small3.2", []string{"ollama-1"}, f.ollama, 0, ""},
			{"provider", "/olla/ollama/v1/chat/completions", aliceKey, "mistral-small3.2", []string{"ollama-1"}, f.ollama, 0, ""},

			{"a host without the model", chat, aliceKey, "mistral-small3.2", []string{"vllm-1"}, nil, 0, "true"},
			{"an alias that is elsewhere", chat, aliceKey, aliasOllamaChat, []string{"vllm-1"}, nil, 0, "true"},
			{"another provider", "/olla/ollama/v1/chat/completions", aliceKey, "", []string{"vllm-1"}, nil, 0, "true"},
			// No Olla sends another one anything there, so this has never had a mark.
			{"anthropic, without the model", anthropicPath, aliceKey, "mistral-small3.2", []string{"vllm-1"}, nil, 0, ""},
			{"no such host", chat, aliceKey, "mistral-small3.2", []string{"nowhere"}, nil, 404, constants.UnservedNoHost},
			{"outside the keychain", chat, aliceKey, lmStudioTarget, []string{"lmstudio-1"}, nil, 404, constants.UnservedNoHost},
			{"the same without a model", chat, aliceKey, "", []string{"lmstudio-1"}, nil, 404, constants.UnservedNoHost},
			{"a peer's host", chat, aliceKey, "mistral-small3.2", []string{"alice/ollama-1"}, nil, 404, constants.UnservedNoHost},
			{"another case", chat, aliceKey, "mistral-small3.2", []string{"OLLAMA-1"}, nil, 404, constants.UnservedNoHost},
			{"sent twice", chat, aliceKey, "mistral-small3.2", []string{"ollama-1", "ollama-1"}, nil, 400, "true"},
			{"empty", chat, aliceKey, "mistral-small3.2", []string{""}, nil, 400, "true"},
			{"odd characters", chat, aliceKey, "mistral-small3.2", []string{"ollama-1\x00"}, nil, 400, "true"},
			{"a very long list", chat, aliceKey, "mistral-small3.2", []string{strings.Repeat("ollama-1,", 5000) + "ollama-1"}, nil, 400, "true"},
			{"a very long list, anthropic", anthropicPath, aliceKey, "mistral-small3.2", []string{strings.Repeat("ollama-1,", 5000) + "ollama-1"}, nil, 400, "true"},

			// bob has no show_hosts. For him the header does not exist.
			{"without the permission", chat, bobKey, lmStudioTarget, []string{"ollama-1"}, f.lmStudio, 0, ""},
			{"without it, nonsense", chat, bobKey, lmStudioTarget, []string{"", "\x00"}, f.lmStudio, 0, ""},
			{"without it, for a model there", chat, bobKey, "mistral-small3.2", []string{"ollama-1"}, nil, 0, "true"},
			{"without a key", chat, "", "mistral-small3.2", []string{"ollama-1"}, nil, 401, "true"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				before := map[*recordingBackend]int{}
				for _, b := range f.providers {
					before[b] = len(b.recorded())
				}
				w := sendAs(h, http.MethodPost, tt.path, tt.key, chatBody(tt.model), naming(tt.hosts...))
				for _, b := range f.providers {
					hits := b.recorded()[before[b]:]
					if b != tt.backend {
						assert.Empty(t, hits, "%s must not be used", b.name)
						continue
					}
					require.Len(t, hits, 1, w.Body.String())
					assert.NotContains(t, hits[0].header, constants.HeaderXOllaHost, "never passed on")
				}
				if tt.backend != nil {
					assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
					return
				}
				assert.GreaterOrEqual(t, w.Code, 400)
				if tt.status != 0 {
					assert.Equal(t, tt.status, w.Code, w.Body.String())
				}
				assert.Equal(t, tt.mark, w.Header().Get(constants.HeaderXOllaUnserved))
			})
		}
	}
}

// Whether a name exists here must not show in the answer.
func TestNamedHosts_NamesCannotBeTriedOut(t *testing.T) {
	t.Parallel()
	_, h := newClientFleet(t, true, func(c *config.Config) {
		c.Clients[0].ShowHosts = config.ShowHostsFor(domain.HostView{Access: domain.HostsFull, Named: true})
	})
	answer := func(host string) (int, string) {
		w := sendAs(h, http.MethodPost, "/olla/proxy/v1/chat/completions", aliceKey, chatBody("mistral-small3.2"), naming(host))
		return w.Code, w.Body.String()
	}
	code, body := answer("lmstudio-1")
	otherCode, otherBody := answer("nowhere-1")
	assert.Equal(t, code, otherCode)
	assert.Equal(t, body, otherBody)
	assert.NotContains(t, body, "lmstudio")
}

func TestNamedHosts_WithoutClients(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, nil)
	f.app.SetMembers(&Members{Config: f.app.Config})
	mux := http.NewServeMux()
	var seen http.Header
	var named []string
	mux.HandleFunc("/", func(_ http.ResponseWriter, r *http.Request) { seen, named = r.Header, domain.NamedHosts(r.Context()) })
	h := f.app.RequireClientKey(mux)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/x", http.NoBody)
	naming("ollama-1")(r)
	h.ServeHTTP(w, r)
	assert.NotContains(t, seen, constants.HeaderXOllaHost)
	assert.Nil(t, named)
}
