package discovery

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestPollSaguaro_Capacity(t *testing.T) {
	const ready = `{"format":1,"state":"ready","model":"M","new_field":{},"slots":{"total":4,"busy":3,"advised":2},
		"context":{"per_chat":1000,"advised":800,"total":3000,"active":700,"kept":900},"queued":0,"version":"9","quant":"Q8_0"}`
	for _, tt := range []struct {
		name, body  string
		loaded      []string
		paused      string
		coming      string
		limit       int64
		others      int64
		reliable    int64
		contextUsed int64 // -1 when not known
	}{
		{name: "ready", body: ready, loaded: []string{"M", "nick"}, limit: 2, others: 2, reliable: 800, contextUsed: 700},
		{
			name: "unloaded, but it knows what it would have", limit: 4, reliable: 800, contextUsed: -1,
			body: `{"format":1,"state":"unloaded","model":"M","slots":{"total":4,"busy":0},"context":{"per_chat":1000,"advised":800}}`,
		},
		{
			name: "a model that it has not run yet", loaded: []string{"M", "nick"}, limit: 4, reliable: 1000, contextUsed: -1,
			body: `{"format":1,"state":"ready","model":"M","slots":{"total":4},"context":{"per_chat":1000,"total":3000},"quant":"Q8_0"}`,
		},
		{
			name: "all its memory is less than one chat may ask for", limit: 4, reliable: 600, contextUsed: -1,
			body: `{"format":1,"state":"unloaded","model":"M","slots":{"total":4},"context":{"per_chat":1000,"total":600}}`,
		},
		{name: "switching", body: `{"format":1,"state":"switching","model":"M","target":"N"}`, paused: "switching", coming: "N", contextUsed: -1},
		{name: "a state of a later version", body: `{"format":1,"state":"napping"}`, paused: "napping", contextUsed: -1},
		{name: "a later format", body: `{"format":2,"state":"ready","model":"X"}`, loaded: []string{"M", "nick"}, limit: 1, contextUsed: -1},
		{name: "a page instead", body: `<html>`, loaded: []string{"M", "nick"}, limit: 1, contextUsed: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSaguaro{bodies: map[string]string{
				"/capacity": tt.body, "/v1/models": saguaroModels, "/slots": `[{"id":0}]`, "/health": `{"status":"ok","model":"M"}`,
			}}
			poller, sink, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
			poller.CountOwnRequests(func(string) int64 { return 1 })
			for range 3 {
				poller.pollAll(t.Context())
			}
			a := endpoint.Availability
			assert.Equal(t, tt.loaded, sink.loaded[endpoint.URLString])
			assert.Equal(t, tt.paused, a.Paused())
			assert.Equal(t, tt.coming, a.Coming())
			assert.Equal(t, tt.limit, a.Limit(0, "nick"))
			assert.Equal(t, tt.others, a.Others())
			assert.Equal(t, tt.reliable, endpoint.ReliableContext("M"))
			if use := a.ContextUse(); tt.contextUsed < 0 {
				assert.Nil(t, use)
			} else {
				require.NotNil(t, use)
				assert.Equal(t, []int64{3000, tt.contextUsed}, []int64{use.Total, use.Active})
			}
			if older := fake.asked["GET /health"]; older > 0 {
				assert.Equal(t, 1, fake.asked["GET /capacity"], "a host without it is not asked at every poll")
			} else {
				assert.Zero(t, fake.asked["GET /slots"], "one question is enough")
			}
		})
	}
}

func TestOlderSaguaro_UnbackedContext(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{"/health": `{"status":"ok","model":"M","max_context":500,"context_unbacked":true}`}}
	poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
	poller.pollAll(t.Context())
	assert.EqualValues(t, 500, endpoint.Availability.ContextOf("M"))
	assert.Zero(t, endpoint.ReliableContext("M"))
}

func TestCapacityReport_AdvisedIsNeverMoreThanThereIs(t *testing.T) {
	capacity, err := parseCapacity(200, []byte(`{"format":1,"state":"ready","slots":{"total":2,"advised":9,"busy":-1}}`))
	require.NoError(t, err)
	assert.Equal(t, slotReport{total: 2, all: 2, counted: true}, capacity.report(time.Now()))
	capacity, err = parseCapacity(200, []byte(`{"format":1,"state":"ready","slots":{"total":16,"advised":4}}`))
	require.NoError(t, err)
	assert.Equal(t, slotReport{total: 4, all: 16, counted: true}, capacity.report(time.Now()))
	_, err = parseCapacity(404, []byte(`{"format":1,"state":"ready"}`))
	require.Error(t, err)
}

func TestPollSaguaro_QuantFromHealth(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{
		"/capacity": `{"format":1,"state":"ready","model":"M","slots":{"total":2},"params":35000000000,"size_bytes":2.1e10}`,
		"/health":   `{"status":"ok","model":"M","model_quant":"Q4_K"}`,
	}}
	poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
	for range 3 {
		poller.pollAll(t.Context())
	}
	about := endpoint.Availability.About("m")
	assert.Equal(t, domain.InstalledModel{Name: "m", Quant: "Q4_K", Params: "35B", Size: 21_000_000_000, Slots: 2}, about)
	assert.Equal(t, 1, fake.asked["GET /health"], "not at every poll")
}
