package core

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// recallKeeper gives a place in the peer's line, which it asks back at once, and then one here.
type recallKeeper struct {
	domain.EndpointSelector
	peer, own *domain.Endpoint
	tickets   []domain.Ticket
	outcomes  chan domain.RecallOutcome
}

func (*recallKeeper) Queues() bool { return true }

func (k *recallKeeper) Admit(_ context.Context, ticket *domain.Ticket, _ []*domain.Endpoint) (*domain.Place, error) {
	k.tickets = append(k.tickets, *ticket)
	if len(k.tickets) > 1 {
		return domain.NewPlace(k.own, func() {}), nil
	}
	line := ticket.JoinLine(k.peer.URLString, 20*time.Second)
	place, recall := domain.NewPlace(k.peer, func() {}), make(chan struct{}, 1)
	recall <- struct{}{}
	place.Line, place.Closing, place.Recall = &line, context.Background(), recall
	place.OnRecalled(func(outcome domain.RecallOutcome) { k.outcomes <- outcome })
	return place, nil
}

func TestExecuteWithRetry_Recall(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   domain.RecallOutcome
	}{
		{"given back", 200, `{"given_back":true}`, domain.RecallGivenBack},
		{"it has begun", 200, `{"given_back":false}`, domain.RecallNotWaiting},
		{"an older one sends its report", 200, `{"object":"list","data":[]}`, domain.RecallFailed},
		{"a proxy refuses", 405, `<html>`, domain.RecallFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := make(chan *http.Request, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked <- r
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			peer := &domain.Endpoint{Name: "peer", URLString: server.URL, LoadedModelsURLString: server.URL + "/olla/fleet", Peer: true, Status: domain.StatusHealthy}
			own := &domain.Endpoint{Name: "own", URLString: "http://own", Status: domain.StatusHealthy}
			keeper := &recallKeeper{peer: peer, own: own, outcomes: make(chan domain.RecallOutcome, 2)}
			h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			ctx := domain.WithClient(t.Context(), &domain.Client{Name: "k", Keychain: map[string]domain.ClientCredential{"peer": {Key: "key-there"}}})
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
			r.Header.Set(constants.HeaderAuthorization, "Bearer key-here")
			var ran []string
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{peer, own}, keeper, &ports.RequestStats{},
				func(_ context.Context, w http.ResponseWriter, _ *http.Request, endpoint *domain.Endpoint, _ *ports.RequestStats) error {
					ran = append(ran, endpoint.Name)
					if endpoint == peer {
						assert.Equal(t, tt.want, <-keeper.outcomes)
						if tt.want == domain.RecallGivenBack {
							return &RefusalError{Endpoint: "peer", Status: 503, Header: http.Header{"X-Olla-Unserved": {constants.UnservedWaiting}}}
						}
					}
					w.WriteHeader(http.StatusOK)
					return nil
				})
			require.NoError(t, err)
			req := <-asked
			assert.Equal(t, http.MethodPost, req.Method)
			assert.Equal(t, "/olla/fleet", req.URL.Path)
			assert.NotEmpty(t, req.URL.Query().Get(domain.FleetRecall))
			assert.Equal(t, "Bearer key-there", req.Header.Get(constants.HeaderAuthorization))
			if tt.want != domain.RecallGivenBack {
				assert.Equal(t, []string{"peer"}, ran, "only its own answer says that it did not begin")
				return
			}
			assert.Equal(t, []string{"peer", "own"}, ran)
			assert.False(t, keeper.tickets[1].DeclinedLine(peer.URLString), "it may wait there again")
		})
	}
}
