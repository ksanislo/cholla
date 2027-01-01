package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

const wildcardRanking = `
ranking: [Big, Small]
tasks:
  coding: {at_least: Big, aliases: ["old-coder:*", "old-coder:7b-exact"]}
  chat: {at_least: Small, aliases: ["old-*", "old-coder:7b"]}
  house: Small
`

func wildcardApp(t *testing.T) *Application {
	t.Helper()
	ranking, err := config.ParseModelRanking([]byte(wildcardRanking))
	require.NoError(t, err)
	log := &mockStyledLogger{}
	cfg := config.DefaultConfig()
	endpoints := []*domain.Endpoint{{Name: "a", URLString: "http://a"}, {Name: "b", URLString: "http://b"}}
	app := &Application{
		Config: cfg, logger: log, repository: &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return endpoints }},
		modelRegistry: &mockSimpleModelRegistry{strict: true, endpointsForModel: map[string][]string{
			"old-real": {"http://a"}, "hidden": {"http://b"}, "Big": {"http://a"}, "Small": {"http://a"},
		}},
	}
	app.liveNaming.Store(newModelNaming(cfg, ranking, log))
	return app
}

func TestSettleName(t *testing.T) {
	onA := map[string]domain.ClientCredential{"a": {}}
	house := &domain.Client{Name: "house", AnyModel: "house", Keychain: onA}
	other := &domain.Client{Name: "other", Keychain: onA}
	const chat, embed = "/v1/chat/completions", "/v1/embeddings"

	for _, tt := range []struct {
		name, model, path, want string
		client                  *domain.Client
		viaOlla, refused        bool
	}{
		{name: "a pattern", model: "old-thing/x.v2", want: "chat"},
		{name: "in any case", model: "OLD-Thing", want: "chat"},
		{name: "the longest prefix", model: "old-coder:13b", want: "coding"},
		{name: "an exact alias before a longer pattern", model: "old-coder:7b", want: "old-coder:7b"},
		{name: "a task", model: "coding", client: house, want: "coding"},
		{name: "a real model before a pattern", model: "old-real", client: house, want: "old-real"},
		{name: "a level", model: "min:nothing", client: house, want: "min:nothing"},
		{name: "a pattern before any_model", model: "old-thing", client: house, want: "chat"},
		{name: "any model", model: "typo", client: house, want: "house"},
		{name: "a model of a host the client may not use", model: "hidden", client: house, want: "house"},
		{name: "not for other clients", model: "typo", client: other, want: "typo"},
		{name: "nor without clients", model: "typo", want: "typo"},
		{name: "no model", client: house, want: "house"},
		{name: "no model of another client", client: other},
		{name: "messages", model: "typo", path: "/v1/messages", client: house, want: "house"},
		{name: "Ollama's chat", model: "typo", path: "/api/chat", client: house, want: "house"},
		{name: "embeddings", model: "typo", path: embed, client: house, want: "typo", refused: true},
		{name: "embeddings by pattern", model: "old-embedder", path: embed, want: "old-embedder", refused: true},
		{name: "embeddings without a model", path: embed, client: house},
		{name: "rerank", model: "typo", path: "/v1/rerank", client: house, want: "typo", refused: true},
		{name: "speech", model: "typo", path: "/v1/audio/speech", client: house, want: "typo", refused: true},
		{name: "settled by another Olla", model: "old-thing", client: house, viaOlla: true, want: "old-thing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := wildcardApp(t)
			if tt.path == "" {
				tt.path = chat
			}
			body := `{"messages":[]}`
			if tt.model != "" {
				body = fmt.Sprintf(`{"model":%q,"messages":[]}`, tt.model)
			}
			r := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(body))
			ctx := r.Context()
			if tt.client != nil {
				ctx = domain.WithClient(ctx, tt.client)
			}
			if tt.viaOlla {
				ctx = domain.WithViaOlla(ctx)
			}
			r = r.WithContext(ctx)
			pr := &proxyRequest{model: tt.model, targetPath: tt.path, stats: &ports.RequestStats{}, profile: &domain.RequestProfile{ModelName: tt.model}}
			app.settleName(r, pr)

			assert.Equal(t, tt.want, pr.model)
			assert.Equal(t, tt.want, pr.profile.ModelName)
			assert.Equal(t, tt.refused, pr.notForTask)
			sent := string(app.bufferBody(r))
			assert.EqualValues(t, len(sent), r.ContentLength)
			if tt.model == "" && tt.want != "" {
				assert.JSONEq(t, `{"model":"house","messages":[]}`, sent, "a backend needs a model field to rewrite")
			} else {
				assert.Equal(t, body, sent)
			}
		})
	}
}

func TestSettleName_NameTheInspectorMissed(t *testing.T) {
	app := wildcardApp(t)
	client := &domain.Client{Name: "house", AnyModel: "house", Keychain: map[string]domain.ClientCredential{"a": {}}}
	for sent, want := range map[string]string{
		`{"messages":[],"model":"old-real"}`: "old-real", `{"messages":[],"model":"typo"}`: "house",
		`{"model":null}`: "house", `{"model":" "}`: "house", `{}`: "house", `{"model":7}`: "", `[1]`: "", `{"mod`: "",
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(sent))
		pr := &proxyRequest{targetPath: r.URL.Path, stats: &ports.RequestStats{}, profile: &domain.RequestProfile{}}
		app.settleName(r.WithContext(domain.WithClient(r.Context(), client)), pr)
		assert.Equal(t, want, pr.model, sent)
	}
}

func TestWildcardsOnEveryRoute(t *testing.T) {
	hosts := map[string][]string{"a": {"Big", "Small"}, "b": {"Big", "Small"}}
	client := &domain.Client{Name: "c", AnyModel: "house", Keychain: map[string]domain.ClientCredential{"a": {}, "b": {}}}
	send := choiceFleet{hosts: hosts, ranking: wildcardRanking, client: client}.start(t)
	strict := choiceFleet{hosts: hosts, ranking: wildcardRanking}.start(t)
	for _, route := range choiceRoutes {
		for model, want := range map[string]string{"old-coder:30b": "Big", "gone/model.v1": "Small", "": "Small"} {
			got := send(t, route, model, nil)
			assert.Equal(t, http.StatusOK, got.status, got.body)
			assert.Equal(t, want, got.model, "%s %q", route, model)
			assert.Equal(t, want, got.headers.Get(constants.HeaderXOllaModel))
		}
		assert.Equal(t, http.StatusNotFound, strict(t, route, "gone/model.v1", nil).status, route)
	}
}

func TestWildcardLogIsBounded(t *testing.T) {
	app := wildcardApp(t)
	for i := range maxWildcardNames + 50 {
		app.noteWildcard(t.Context(), fmt.Sprintf("name-%d", i), "chat")
	}
	app.noteWildcard(t.Context(), "name-1", "chat")
	names := app.wildcards.list()
	require.Len(t, names, maxWildcardNames)
	assert.Equal(t, WildcardName{Name: "name-1", Task: "chat", Requests: 2}, names[1])

	app = wildcardApp(t)
	app.noteWildcard(t.Context(), "a\nb"+strings.Repeat("é", maxWildcardNameLength), "chat")
	name := app.wildcards.list()[0].Name
	assert.True(t, strings.HasPrefix(name, "abé") && len(name) <= maxWildcardNameLength, name)
}

func TestWildcardsAreNotListed(t *testing.T) {
	for alias := range wildcardApp(t).naming(t.Context()).aliases {
		assert.NotContains(t, alias, "*")
	}
}

func TestWithModel(t *testing.T) {
	for body, want := range map[string]string{
		`{}`:                       `{"model":"m"}`,
		` {"a": 1}`:                ` {"model":"m","a": 1}`,
		`{"a": 1, "model": null }`: `{"a": 1, "model": "m" }`,
	} {
		assert.Equal(t, want, string(core.WithModel([]byte(body), "m")))
	}
}

// A request goes by the aliases that it came in with, in all of its parts.
func TestAliasesChanged(t *testing.T) {
	app := wildcardApp(t)
	before := app.withNaming(t.Context())
	profile := domain.NewRequestProfile("/v1/chat/completions")
	profile.InspectionMeta.Store(inspectionMetaNamingKey, app.naming(before))

	next := *app.Config
	next.ModelAliases = map[string][]string{"talk": {"Small"}}
	app.SetMembers(&Members{Config: &next})
	var useOf func(string) domain.NameUse
	app.WatchOwnNames(func(use func(string) domain.NameUse) { useOf = use })
	assert.Equal(t, domain.NameUnused, useOf("talk"))
	app.AliasesChanged()
	assert.Equal(t, domain.NameDefined, useOf("talk"), "peers' names are judged again")

	assert.Equal(t, []string{"talk"}, app.modelsFor(before, "talk"))
	assert.Equal(t, []string{"talk"}, app.modelsFor(profileContext(profile), "talk"))
	assert.Equal(t, []string{"Small"}, app.modelsFor(t.Context(), "talk"))
	assert.Equal(t, []string{"Small"}, app.modelsFor(app.present(before), "talk"), "an answer that waits for news has them")
	assert.NotNil(t, app.naming(t.Context()).quality, "the ranking stays")

	// The ranking changes afterwards, and the alias is still there.
	ranking, err := config.ParseModelRanking([]byte("ranking: [Big, Small]\ntasks: {coding: Big}\n"))
	require.NoError(t, err)
	app.renameModels(ranking)
	assert.Equal(t, []string{"Small"}, app.modelsFor(t.Context(), "talk"))
}
