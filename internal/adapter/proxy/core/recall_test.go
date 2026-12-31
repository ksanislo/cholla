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

// recallKeeper gives a place in the peer's line, which is asked back through recall, and then one here.
type recallKeeper struct {
	domain.EndpointSelector
	peer, own *domain.Endpoint
	recall    chan struct{}
	left      int
	tickets   []domain.Ticket
	outcomes  chan domain.RecallOutcome
}

func (*recallKeeper) Queues() bool { return true }

func (k *recallKeeper) Leave(*domain.Ticket) { k.left++ }

func (k *recallKeeper) Admit(_ context.Context, ticket *domain.Ticket, _ []*domain.Endpoint) (*domain.Place, error) {
	k.tickets = append(k.tickets, *ticket)
	if len(k.tickets) > 1 {
		return domain.NewPlace(k.own, func() {}), nil
	}
	line := ticket.JoinLine(k.peer.URLString, 20*time.Second)
	place := domain.NewPlace(k.peer, func() {})
	place.Line, place.Closing, place.Recall = &line, context.Background(), k.recall
	place.OnRecalled(func(outcome domain.RecallOutcome) { k.outcomes <- outcome })
	return place, nil
}

func TestExecuteWithRetry_Recall(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   domain.RecallOutcome
		change func(client *domain.Client, peer *domain.Endpoint) // while it waits there
		key    string                                             // that the peer is asked with
	}{
		{name: "given back", status: 200, body: `{"given_back":true}`, want: domain.RecallGivenBack, key: "key-there"},
		{name: "it has begun", status: 200, body: `{"given_back":false}`, want: domain.RecallNotWaiting, key: "key-there"},
		{name: "an older one sends its report", status: 200, body: `{"object":"list","data":[]}`, want: domain.RecallFailed, key: "key-there"},
		{name: "a proxy refuses", status: 405, body: `<html>`, want: domain.RecallFailed, key: "key-there"},
		{name: "the peer has another key for the client now", status: 401, body: `{}`, want: domain.RecallRefused, key: "key-there"},
		{name: "so has this side", status: 200, body: `{"given_back":true}`, want: domain.RecallGivenBack, key: "new-key",
			change: func(client *domain.Client, _ *domain.Endpoint) {
				client.Account().Update(&domain.Client{Name: "k", Keychain: map[string]domain.ClientCredential{"peer": {Key: "new-key"}, "own": {}}})
			}},
		{name: "the peer is removed", status: 200, body: `{"given_back":true}`, want: domain.RecallFailed,
			change: func(_ *domain.Client, peer *domain.Endpoint) { peer.Availability.Remove() }},
		{name: "the client is removed", status: 200, body: `{"given_back":true}`, want: domain.RecallFailed,
			change: func(client *domain.Client, _ *domain.Endpoint) { client.Account().Revoke() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := make(chan *http.Request, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked <- r
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			peer := &domain.Endpoint{Name: "peer", URLString: server.URL, LoadedModelsURLString: server.URL + "/olla/fleet", Peer: true, Status: domain.StatusHealthy, Availability: &domain.Availability{}}
			own := &domain.Endpoint{Name: "own", URLString: "http://own", Status: domain.StatusHealthy}
			keeper := &recallKeeper{peer: peer, own: own, outcomes: make(chan domain.RecallOutcome, 2), recall: make(chan struct{}, 1)}
			h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			client := &domain.Client{Name: "k", Keychain: map[string]domain.ClientCredential{"peer": {Key: "key-there"}, "own": {}}}
			domain.NewClientAccount(client)
			ctx := domain.WithClient(t.Context(), client)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
			r.Header.Set(constants.HeaderAuthorization, "Bearer key-here")
			var ran []string
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{peer, own}, keeper, &ports.RequestStats{},
				func(_ context.Context, w http.ResponseWriter, _ *http.Request, endpoint *domain.Endpoint, _ *ports.RequestStats) error {
					ran = append(ran, endpoint.Name)
					if endpoint == peer {
						if tt.change != nil {
							tt.change(client, peer)
						}
						keeper.recall <- struct{}{}
						assert.Equal(t, tt.want, <-keeper.outcomes)
						if tt.want == domain.RecallGivenBack {
							return &RefusalError{Endpoint: "peer", Status: 503, Header: http.Header{"X-Olla-Unserved": {constants.UnservedWaiting}}}
						}
					}
					w.WriteHeader(http.StatusOK)
					return nil
				})
			require.NoError(t, err)
			assert.Equal(t, 1, keeper.left, "what is kept for it here is for others now")
			if tt.key == "" {
				assert.Empty(t, asked, "it gets no more questions, and no key")
				return
			}
			req := <-asked
			assert.Equal(t, http.MethodPost, req.Method)
			assert.Equal(t, "/olla/fleet", req.URL.Path)
			assert.NotEmpty(t, req.URL.Query().Get(domain.FleetRecall))
			assert.Equal(t, "Bearer "+tt.key, req.Header.Get(constants.HeaderAuthorization))
			if tt.want != domain.RecallGivenBack {
				assert.Equal(t, []string{"peer"}, ran, "only its own answer says that it did not begin")
				return
			}
			assert.Equal(t, []string{"peer", "own"}, ran)
			assert.False(t, keeper.tickets[1].DeclinedLine(peer.URLString), "it may wait there again")
		})
	}
}
