package core

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// A request goes on to another host when its own is removed at the last moment, which does
// not count as an attempt, and ends when its client is.
func TestExecuteWithRetry_Removed(t *testing.T) {
	a := &domain.Endpoint{Name: "a", URLString: "http://a", Status: domain.StatusHealthy, Availability: &domain.Availability{}}
	b := &domain.Endpoint{Name: "b", URLString: "http://b", Status: domain.StatusHealthy, Availability: &domain.Availability{}}
	client := &domain.Client{Name: "alice", Keychain: map[string]domain.ClientCredential{"a": {}, "b": {}}}
	domain.NewClientAccount(client)
	ctx := domain.WithClient(t.Context(), client)
	h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
	h.policy.MaxAttempts = 1
	run := func(send func(*domain.Endpoint) error) (asked []string, err error) {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", http.NoBody)
		err = h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{a, b}, &firstSelector{}, &ports.RequestStats{},
			func(ctx context.Context, _ http.ResponseWriter, _ *http.Request, endpoint *domain.Endpoint, _ *ports.RequestStats) error {
				asked = append(asked, endpoint.Name)
				return send(endpoint)
			})
		return asked, err
	}

	asked, err := run(func(endpoint *domain.Endpoint) error {
		if endpoint == a {
			a.Availability.Remove() // after its credential was looked up
		}
		return StillAllowed(ctx, endpoint)
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, asked)

	asked, err = run(func(*domain.Endpoint) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, asked, "one that is gone is not even tried")

	client.Account().Revoke()
	asked, err = run(func(*domain.Endpoint) error { return nil })
	require.Error(t, err)
	assert.Empty(t, asked)
	refusal, ok := err.(*domain.AdmissionError) //nolint:errorlint // it is not wrapped
	require.True(t, ok)
	assert.Equal(t, http.StatusUnauthorized, refusal.Status)
}
