package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func saguaroHost(t *testing.T, url, loaded string, models ...domain.InstalledModel) *domain.Endpoint {
	t.Helper()
	host := &domain.Endpoint{
		Name: url[len("http://"):], URLString: url, Status: domain.StatusHealthy, Type: domain.ProfileSaguaro,
		LoadedModelsURLString: url + "/health", Availability: domain.NewAvailability(nil, false, 0),
	}
	host.Availability.SetInstalled(models)
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{strings.ToLower(loaded)}})
	return host
}

// What a host says about a model comes before the list in the ranking file, for that host.
func TestAbilities_HostBeforeRanking(t *testing.T) {
	says := func(name string, images, tools *bool) domain.InstalledModel {
		return domain.InstalledModel{Name: name, Images: images, Tools: tools}
	}
	a := saguaroHost(t, "http://a", "Big", says("Big", new(true), nil), says("Mid", new(false), new(false)))
	b := saguaroHost(t, "http://b", "Mid", says("Big", nil, nil), says("Mid", new(true), nil))
	hosts := []*domain.Endpoint{a, b}
	everywhere := []string{"Big", "Mid"}
	app := &Application{
		Config: config.DefaultConfig(), logger: &mockStyledLogger{},
		repository:    &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return hosts }},
		modelRegistry: &fleetRegistry{models: map[string][]string{a.URLString: everywhere, b.URLString: everywhere}},
	}
	parsed, err := config.ParseModelRanking([]byte("ranking: [Big, Mid]\ntasks: {coding: Mid}\nlacks: {vision: [Big, Mid]}\n"))
	require.NoError(t, err)
	ranking := newQualityRanking(parsed, config.QualityConfig{})

	const image, tools = `{"messages":[{"content":[{"type":"image_url"}]}]}`, `{"messages":[],"tools":[{}]}`
	for name, tt := range map[string]struct {
		body string
		want map[string][]string
	}{
		"text":    {`{"messages":[]}`, map[string][]string{"http://a": {"Mid", "Big"}, "http://b": {"Mid", "Big"}}},
		"picture": {image, map[string][]string{"http://a": {"Big"}, "http://b": {"Mid"}}},
		"tools":   {tools, map[string][]string{"http://a": {"Big"}, "http://b": {"Mid", "Big"}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tt.body))
			floor := &qualityFloor{ranking: ranking, rule: ranking.rules["coding"], asked: 2, rank: 1}
			floor.needs = app.needsOf(r, parsed.Lacks)
			profile := domain.NewRequestProfile("/v1/chat/completions")
			app.resolveLevelEndpoints(t.Context(), profile, floor, hosts, &mockStyledLogger{})
			raw, _ := profile.InspectionMeta.Load(constants.InspectionMetaModelChoiceKey)
			choice, ok := raw.(*domain.ModelChoice)
			require.True(t, ok)
			for url, want := range tt.want {
				assert.ElementsMatch(t, want, choice.Candidates(url), url)
			}
		})
	}
}

func TestNoThinking(t *testing.T) {
	host := saguaroHost(t, "http://a", "Deep", domain.InstalledModel{Name: "Deep", Thinking: domain.ThinkingAlways})
	app := &Application{repository: &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return []*domain.Endpoint{host} }}}
	parsed, err := config.ParseModelRanking([]byte(`
ranking: [Deep, Quick]
tasks:
  plain: Quick
  voice: {at_least: Quick, force: {reasoning_effort: none}}
  mostly: {at_least: Quick, set: {chat_template_kwargs: {enable_thinking: false}}, set_for: {Deep: {reasoning_effort: high}}}
`))
	require.NoError(t, err)
	for _, tt := range []struct {
		task, body  string
		deep, quick bool
	}{
		{"plain", `{}`, false, false},
		{"plain", `{"chat_template_kwargs":{"enable_thinking":false}}`, true, true},
		{"plain", `{"reasoning_effort":"none"}`, true, true},
		{"plain", `{"reasoning":{"effort":"none"}}`, true, true},
		{"plain", `{"thinking":{"type":"disabled"}}`, true, true},
		{"plain", `{"think":false}`, true, true},
		{"plain", `{"reasoning_effort":"low"}`, false, false},
		{"voice", `{"reasoning_effort":"high"}`, true, true},
		{"mostly", `{}`, false, true},
		{"mostly", `{"reasoning_effort":"none"}`, true, true},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
		unwanted := app.noThinkingFor(r, parsed.Rule(parsed.Tasks[tt.task]).Task)
		require.NotNil(t, unwanted)
		assert.Equal(t, []bool{tt.deep, tt.quick}, []bool{unwanted("Deep"), unwanted("Quick")}, "%s %s", tt.task, tt.body)
	}

	avoided := alwaysThinking([]*domain.Endpoint{host}, map[string][]string{host.URLString: {"Deep", "Quick"}}, func(string) bool { return true })
	assert.Equal(t, map[string][]string{host.URLString: {"Deep"}}, avoided)
	host.Availability.SetInstalled([]domain.InstalledModel{{Name: "Deep", Thinking: "none"}})
	assert.Nil(t, app.noThinkingFor(httptest.NewRequest(http.MethodPost, "/", nil), nil), "no host has such a model")
}
