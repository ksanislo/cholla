package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// namingSelector offers the hosts in order and names the first of them in the note, as the
// balancer names a host it chose for a reason of its own rather than the order of the day.
type namingSelector struct{ asked int }

func (s *namingSelector) Name() string { return "naming" }

func (s *namingSelector) Select(ctx context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	host := endpoints[min(s.asked, len(endpoints)-1)]
	s.asked++
	if note := constants.GetHostChoice(ctx); note != nil && s.asked == 1 {
		note.Host, note.Reason = host.Name, "soonest: 0.40s of 1.20s"
	}
	return host, nil
}

func (s *namingSelector) IncrementConnections(*domain.Endpoint) {}

func (s *namingSelector) DecrementConnections(*domain.Endpoint) {}

// An answer that came after a retry names no host, because the host it would have named is
// not the one that answered.
func TestTurn_AnswerNamesTheHostThatAnswered(t *testing.T) {
	host, other := namedEndpoint("host"), namedEndpoint("other")
	ctx := constants.WithRequestRank(t.Context(), domain.RequestRank{Rank: domain.HighRank, Claimed: true})
	ctx = constants.WithHostChoice(ctx)

	err := retryHandlerWith(proxyconfig.RetryPolicy{}).ExecuteWithRetry(ctx, httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody),
		[]*domain.Endpoint{host, other}, &namingSelector{}, &ports.RequestStats{},
		func(_ context.Context, _ http.ResponseWriter, _ *http.Request, endpoint *domain.Endpoint, _ *ports.RequestStats) error {
			if endpoint == host {
				return &connectionResetError{}
			}
			return nil
		})
	require.NoError(t, err)

	note := constants.GetHostChoice(ctx)
	require.NotNil(t, note)
	assert.Empty(t, note.Host)
	assert.Empty(t, note.Reason)
}
