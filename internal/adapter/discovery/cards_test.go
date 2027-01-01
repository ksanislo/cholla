package discovery

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestCardsTaken(t *testing.T) {
	const gib = 1 << 30
	p := NewLoadedModelsPoller(nil, nil, createTestLogger())
	endpoint, start := &domain.Endpoint{URLString: "x", MaxOtherVRAM: 4 * gib}, time.Now()
	for _, step := range []struct {
		at    int // seconds
		other int64
		want  bool
	}{
		{0, 1, false}, {2, 9, false}, {4, 1, false}, {6, 9, false}, {14, 9, false}, {16, 9, true},
		{18, 1, true}, {20, 9, true}, {22, 4, true}, {24, -1, true}, {32, 4, false},
		// Unknown is not for ever, but starts anew with each answer.
		{34, 9, false}, {44, 9, true}, {50, -1, true}, {100, -1, true}, {105, 9, true}, {110, -1, true}, {168, -1, true}, {170, -1, false},
		{180, -1, false}, {182, 9, false}, {192, 9, true},
	} {
		other := step.other * gib
		hardware := &domain.Hardware{Cards: []domain.Card{{}, {Other: &other}}}
		if step.other < 0 {
			hardware = nil
		}
		assert.Equal(t, step.want, p.cardsTaken(endpoint, hardware, start.Add(time.Duration(step.at)*time.Second)), "after %d s", step.at)
	}
	assert.False(t, p.cardsTaken(&domain.Endpoint{URLString: "x"}, nil, start), "no limit set")
}

func TestPollSaguaro_PausesForCards(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{
		"/v1/models": saguaroModels,
		"/capacity":  `{"format":1,"state":"ready","model":"M","slots":{"total":2,"busy":1},"hardware":{"cards":[{"vram_other":9000000000}]}}`,
	}}
	poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{PauseWhenVRAMOtherGB: 2.5})
	require.Equal(t, int64(2.5*(1<<30)), endpoint.MaxOtherVRAM)
	poller.pollAll(t.Context())
	assert.Empty(t, endpoint.Availability.Paused())
	poller.cards.Store(endpoint.URLString, cardUse{crossed: time.Now().Add(-time.Minute)})
	poller.pollAll(t.Context())
	assert.Equal(t, domain.PausedForCards, endpoint.Availability.Paused())
	assert.Equal(t, int64(1), endpoint.Availability.Others(), "what runs there still counts")

	for _, cfg := range []config.EndpointConfig{
		{PauseWhenVRAMOtherGB: -1, LoadedModelsFormat: domain.LoadedModelsSaguaro}, {PauseWhenVRAMOtherGB: 1}, {PauseWhenVRAMOtherGB: 1, Peer: true},
	} {
		assert.Error(t, validateAvailability(&cfg))
	}
}
