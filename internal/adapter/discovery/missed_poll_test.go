package discovery

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
)

func TestMissedPolls(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{"/health": `{"status":"ok","model":"M"}`, "/slots": `[{"id":0}]`}}
	poller, sink, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
	var log bytes.Buffer
	poller.logger = logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(&log, nil)))
	warnings := func() int { return strings.Count(log.String(), "Cannot read loaded models") }

	poller.pollAll(t.Context())
	poller.client = factory.NewBackendHTTPClient(factory.BackendClientOptions{Timeout: 1}) // too short for any answer
	for range quietMisses {
		poller.pollAll(t.Context())
	}
	assert.Zero(t, warnings(), "a slow host is no news")
	assert.Equal(t, []string{"M"}, sink.loaded[endpoint.URLString], "and what it said stays")
	assert.EqualValues(t, 1, endpoint.Availability.Limit(0, "M"))
	for range 3 {
		poller.pollAll(t.Context())
	}
	assert.Equal(t, 1, warnings(), "until it was silent for long, and then once")

	poller.logPoll(endpoint, nil)
	poller.logPoll(endpoint, context.DeadlineExceeded)
	poller.logPoll(endpoint, errors.New("unexpected status 500"))
	assert.Equal(t, 2, warnings(), "an error that it answers with counts at once")
}
