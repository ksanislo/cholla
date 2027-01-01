package discovery

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

func polledSaguaro(t *testing.T, capacity string, cfg config.EndpointConfig) (*domain.Endpoint, *fakeSaguaro) {
	t.Helper()
	fake := &fakeSaguaro{bodies: map[string]string{"/capacity": capacity, "/v1/models": saguaroModels}}
	poller, _, endpoint := saguaroPoller(t, fake, cfg)
	poller.pollAll(t.Context())
	return endpoint, fake
}

func TestPollSaguaro_HostReport(t *testing.T) {
	now := time.Now()
	endpoint, _ := polledSaguaro(t, fmt.Sprintf(`{"format":1,"version":"1.4.5","started_at":%d,"state":"ready","model":"M",
		"slots":{"total":2,"busy":2},"queued":1,"paused":1,"error":{"code":"no_vram","message":"no\nroom","at":%d},
		"read_tps":2400.5,"write_tps":41.2,"bytes_per_token":3.9,"priority_range":[0,9],"params_active":"3B","family":"qwen4",
		"abilities":{"images":false,"video":true,"tools":true,"thinking":"always","thinking_levels":["low","high"]},
		"hardware":{"cards":[{"name":"T4","vram_total":16000,"vram_used":9000,"vram_other":100},{"name":"T5"}],"ram_total":64000,"ram_available":32000}}`,
		now.Add(-time.Hour).Unix(), now.Add(-time.Minute).Unix()), config.EndpointConfig{})
	a := endpoint.Availability
	assert.Equal(t, "1.4.5", a.Version())
	report := a.Report()
	require.NotNil(t, report)
	assert.WithinDuration(t, now.Add(-time.Hour), report.StartedAt, 3*time.Second)
	assert.Equal(t, "no room", report.Error.Message)
	assert.Equal(t, []int{0, 9}, report.PriorityRange)
	assert.True(t, a.RanksRunning())
	assert.EqualValues(t, 4, a.Others(), "those that wait there count too")
	require.Len(t, report.Hardware.Cards, 2)
	assert.EqualValues(t, 100, *report.Hardware.Cards[0].Other)
	assert.Nil(t, report.Hardware.Cards[1].Other, "not known is not 0")
	assert.InDelta(t, 2400.5, a.ReadSpeed([]string{"nick"}), 0)
	assert.InDelta(t, 3.9, a.BytesPerToken("M"), 0)
	assert.True(t, a.AlwaysThinks("nick"))
	can, known := a.Can("M", domain.NeedVision)
	assert.Equal(t, []bool{false, true}, []bool{can, known})
	about := a.About("M")
	assert.Equal(t, []string{"3B", "qwen4"}, []string{about.ActiveParams, about.Family})
	assert.Nil(t, about.Error, "it is loaded, so the error is about another one")
}

func TestPollSaguaro_OddFieldsCostNothingElse(t *testing.T) {
	endpoint, _ := polledSaguaro(t, `{"format":1,"state":"ready","model":"M","slots":{"total":3},"error":"text","abilities":[1],"load":7,
		"hardware":"none","read_tps":"fast","bytes_per_token":4000,"priority_range":["a"],"started_at":"yesterday","version":1.5,"family":5}`, config.EndpointConfig{})
	a := endpoint.Availability
	assert.EqualValues(t, 3, a.Limit(0, "M"))
	assert.Empty(t, a.Version())
	assert.Nil(t, a.Report().Error)
	assert.Zero(t, a.BytesPerToken("M"))
	assert.False(t, a.RanksRunning())
}

func TestPollSaguaro_FailedAndBlocked(t *testing.T) {
	failed := func(ago time.Duration, more string) string {
		return fmt.Sprintf(`{"format":1,"state":"failed","model":"M","error":{"message":"no room","at":%d}%s}`, time.Now().Add(-ago).Unix(), more)
	}
	const blocked = `,"blocked":{"reason":"card in use by another program"}`
	for _, tt := range []struct {
		name, body string
		paused     string
		mayLoad    bool
	}{
		{"just failed", failed(time.Minute, ""), "failed", false},
		{"failed a while ago", failed(6*time.Minute, ""), "", true},
		{"and has no room now", failed(6*time.Minute, blocked), "blocked", true},
		{"nothing loaded, no room", `{"format":1,"state":"unloaded"` + blocked + `}`, "blocked", true},
		{"a load that waits", `{"format":1,"state":"loading","target":"M"` + blocked + `}`, "loading", true},
		{"ready is never blocked", `{"format":1,"state":"ready","model":"M"` + blocked + `}`, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, _ := polledSaguaro(t, tt.body, config.EndpointConfig{})
			a := endpoint.Availability
			assert.Equal(t, tt.paused, a.Paused())
			assert.Equal(t, tt.mayLoad, a.MayLoad("M"))
			assert.Empty(t, a.Arriving(), "nobody waits for a load that may never come")
			if strings.Contains(tt.body, "failed") {
				assert.Equal(t, "no room", a.Report().Error.Message, "it is shown for as long as the host says so")
			}
		})
	}
}

func TestPollSaguaro_WhyBlocked(t *testing.T) {
	for _, tt := range []struct{ blocked, want string }{
		{`{"reason":"cards_in_use","message":"a game has 9 GiB of card 0"}`, "a game has 9 GiB of card 0"},
		{`{"reason":"cards_in_use"}`, "another program is using its cards"},
		{`{"reason":"cards_held","message":" "}`, "its cards are reserved for a while"},
		{`{"reason":"new_code"}`, "it cannot load a model now"},
		{`{}`, "it cannot load a model now"},
		{`{"reason":"card in use by another program"}`, "card in use by another program"},
	} {
		endpoint, _ := polledSaguaro(t, `{"format":1,"state":"unloaded","blocked":`+tt.blocked+`}`, config.EndpointConfig{})
		assert.Equal(t, domain.PausedBlocked, endpoint.Availability.Paused(), tt.blocked)
		assert.Equal(t, tt.want, endpoint.Availability.Report().Blocked.Reason, tt.blocked)
	}
}

func TestLogPauses_SaysWhyBlocked(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{
		"/capacity": `{"format":1,"state":"unloaded","blocked":{"reason":"cards_in_use","message":"a game runs"}}`, "/v1/models": saguaroModels,
	}}
	poller, _, _ := saguaroPoller(t, fake, config.EndpointConfig{})
	var out bytes.Buffer
	poller.logger = logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(&out, nil)))
	poller.pollAll(t.Context())
	poller.logPauses(t.Context())
	assert.Contains(t, out.String(), `message="a game runs"`)
}

func TestPollSaguaro_ExpiryFromCapacity(t *testing.T) {
	for _, tt := range []struct {
		field  string
		loaded bool
		asksPS int
	}{{`,"unloads_in_s":null`, true, 0}, {`,"unloads_in_s":900`, true, 0}, {`,"unloads_in_s":20`, false, 0}, {``, true, 1}} {
		endpoint, fake := polledSaguaro(t, `{"format":1,"state":"ready","model":"M","slots":{"total":1,"busy":0}`+tt.field+`}`,
			config.EndpointConfig{OnlyWhenLoaded: true})
		assert.Equal(t, tt.loaded, len(endpoint.Availability.Loaded([]string{"M"})) > 0, tt.field)
		assert.Equal(t, tt.asksPS, fake.asked["GET /api/ps"], tt.field)
	}
}

func TestInstalled_AliasesInsideTheirModel(t *testing.T) {
	endpoint := &domain.Endpoint{LoadedModelsFormat: domain.LoadedModelsSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
	body := fmt.Sprintf(`{"data":[{"id":"Big","loaded":true,"aliases":["nick","Big"],"abilities":{"tools":false}},
		{"id":"Other","loaded":false,"load_s":400,"error":{"message":"m","at":%d}}]}`, time.Now().Unix())
	models := learnInstalled(endpoint, []*domain.ModelInfo{{Name: "Big"}, {Name: "Other"}}, []byte(body), 0)
	names := make([]string, 0, len(models))
	for _, model := range models {
		names = append(names, model.Name)
	}
	assert.Equal(t, []string{"Big", "Other", "nick"}, names)
	can, known := endpoint.Availability.Can("NICK", domain.NeedTools)
	assert.Equal(t, []bool{false, true}, []bool{can, known})
	assert.False(t, endpoint.Availability.MayLoad("other"))
	assert.Len(t, endpoint.Availability.NotLoaded(), 1, "an alias is no model of its own")
	assert.Equal(t, []string{"nick"}, endpoint.Availability.ModelNames().AliasesOf("BIG"))
}

// Names for whatever is loaded are no models, in both forms of the list. A model that really has
// such a name is one.
func TestLearnInstalled_LeavesOutNamesForAnyModel(t *testing.T) {
	for list, want := range map[string][]string{
		`{"id":"Big","loaded":true,"aliases":["nick","*/*","DEFAULT","gpt-*"]}`:                                       {"Big", "nick"},
		`{"id":"Big"},{"id":"nick","alias_of":"Big"},{"id":"*/*","alias_of":"Big"},{"id":"Default","alias_of":"Big"}`: {"Big", "nick"},
		`{"id":"default","loaded":true,"aliases":["nick"]}`:                                                           {"default", "nick"},
		`{"id":"default"},{"id":"nick","alias_of":"default"}`:                                                         {"default", "nick"},
	} {
		endpoint := &domain.Endpoint{LoadedModelsFormat: domain.LoadedModelsSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
		var models []*domain.ModelInfo
		for _, entry := range gjson.Get("["+list+"]", "#.id").Array() {
			models = append(models, &domain.ModelInfo{Name: entry.Str})
		}
		var names []string
		for _, model := range learnInstalled(endpoint, models, []byte(`{"data":[`+list+`]}`), 0) {
			names = append(names, model.Name)
		}
		assert.Equal(t, want, names, list)

		other := learnInstalled(&domain.Endpoint{}, []*domain.ModelInfo{{Name: "*/*"}}, []byte(`{"data":[{"id":"*/*","alias_of":"m"}]}`), 0)
		assert.Len(t, other, 1, "another kind of backend is believed")
	}
}

func TestHostClock(t *testing.T) {
	ahead := time.Now().Add(time.Hour)
	clock := clockOf(http.Header{"Date": {ahead.UTC().Format(http.TimeFormat)}})
	assert.WithinDuration(t, time.Now().Add(-time.Minute), clock.time(float64(ahead.Add(-time.Minute).Unix())), 3*time.Second)
	assert.Zero(t, clockOf(http.Header{"Date": {time.Now().UTC().Format(http.TimeFormat)}}))
	assert.True(t, clock.time(-5).IsZero())
	assert.False(t, hostClock(0).time(float64(ahead.Unix())).After(time.Now()))
}
