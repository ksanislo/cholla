package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// sizedHost has m, and says that it takes requests of size tokens, unless that is 0. unproven
// is one that doubts it.
func sizedHost(name string, size int64, unproven bool) *domain.Endpoint {
	said := domain.NewAvailability(nil, false, 0)
	said.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}, Contexts: map[string]int64{"m": size}, ContextsUnproven: unproven})
	return &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, Availability: said}
}

func TestNeededContext(t *testing.T) {
	t.Parallel()
	small, large, silent, doubts := sizedHost("small", 100, false), sizedHost("large", 500, false), sizedHost("silent", 0, false), sizedHost("doubts", 500, true)
	vouched := sizedHost("vouched", 0, false)
	vouched.ContextSize = 500
	capped := sizedHost("capped", 500, false)
	capped.ContextSize = 100
	for _, tt := range []struct {
		name   string
		tokens int64
		hosts  []*domain.Endpoint
		out    []*domain.Endpoint // have the model too, but are held or down
		want   []*domain.Endpoint
		reason string
		status int
	}{
		{name: "nothing was promised", hosts: []*domain.Endpoint{small, large}, want: []*domain.Endpoint{small, large}},
		{name: "one is long enough", tokens: 500, hosts: []*domain.Endpoint{small, large, silent}, want: []*domain.Endpoint{large}},
		{name: "by the operator's word here", tokens: 500, hosts: []*domain.Endpoint{small, vouched, capped}, want: []*domain.Endpoint{vouched}},
		{name: "one of unknown size only if none says so", tokens: 500, hosts: []*domain.Endpoint{small, silent, doubts}, want: []*domain.Endpoint{silent, doubts}},
		{name: "the one that says so is held", tokens: 500, hosts: []*domain.Endpoint{small, silent}, out: []*domain.Endpoint{large}, reason: qualityCodeUnavailable, status: http.StatusServiceUnavailable},
		{name: "one that does not say is down", tokens: 500, hosts: []*domain.Endpoint{small}, out: []*domain.Endpoint{silent}, reason: qualityCodeUnavailable, status: http.StatusServiceUnavailable},
		{name: "one that doubts too little is down", tokens: 501, hosts: []*domain.Endpoint{small}, out: []*domain.Endpoint{doubts}, reason: qualityCodeNoContext, status: http.StatusNotFound},
		{name: "all are too small", tokens: 501, hosts: []*domain.Endpoint{small, large, doubts}, reason: qualityCodeNoContext, status: http.StatusNotFound},
		{name: "none has the model", tokens: 500},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pr := &proxyRequest{model: "m", profile: domain.NewRequestProfile("/v1/chat/completions")}
			choose := func(ctx context.Context) ([]*domain.Endpoint, error) {
				if domain.IncludesUnavailable(ctx) {
					return append(append([]*domain.Endpoint{}, tt.hosts...), tt.out...), nil
				}
				return tt.hosts, nil
			}
			ctx := domain.WithNeededContext(t.Context(), tt.tokens)
			got, err := (&Application{}).withNeededContext(ctx, pr, choose)(ctx)
			require.NoError(t, err)
			assert.Equal(t, len(tt.want), len(got))
			for i := range tt.want {
				assert.Equal(t, tt.want[i].Name, got[i].Name)
			}
			if tt.reason != "" {
				require.NotNil(t, pr.profile.RoutingDecision)
				assert.Equal(t, tt.reason, pr.profile.RoutingDecision.Reason)
				assert.Equal(t, tt.status, pr.profile.RoutingDecision.StatusCode)
			}
		})
	}
}

// Of several models that a name stands for, only those are left that have enough.
func TestNeededContext_Choice(t *testing.T) {
	t.Parallel()
	host := sizedHost("a", 100, false)
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"n"}, Contexts: map[string]int64{"n": 500}})
	pr := &proxyRequest{model: "either", profile: domain.NewRequestProfile("/v1/chat/completions")}
	storeModelChoice(pr.profile, domain.NewModelChoice(map[string][]string{host.URLString: {"m", "n"}}, nil))
	ctx := domain.WithNeededContext(t.Context(), 500)
	got, err := (&Application{}).withNeededContext(ctx, pr, func(context.Context) ([]*domain.Endpoint, error) { return []*domain.Endpoint{host}, nil })(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, []string{"n"}, pr.wantedModels(host))
}

func TestFleetReport_Context(t *testing.T) {
	t.Parallel()
	small, large, silent, peer := sizedHost("small", 100, false), sizedHost("large", 500, false), sizedHost("silent", 0, false), sizedHost("peer", 0, false)
	peer.Peer = true
	peer.Availability.SetPromised(map[string]domain.PeerContext{"m": {Tokens: 900}})
	app := &Application{
		Config: config.DefaultConfig(), logger: &mockStyledLogger{}, statsCollector: &mockStatsCollector{},
		discoveryService: &mockDiscoveryServiceWithHealthy{endpoints: []*domain.Endpoint{small, large, silent, peer}},
		modelRegistry: &fleetRegistry{models: map[string][]string{
			"http://small": {"m"}, "http://large": {"m"}, "http://silent": {"m", "other"}, "http://peer": {"m"},
		}},
	}
	contexts := func(ctx context.Context) map[string]domain.PeerContext {
		got := map[string]domain.PeerContext{}
		for _, model := range app.fleetReport(ctx).Models {
			got[model.ID] = domain.PeerContext{Tokens: model.Context, Open: model.ContextOpen}
		}
		return got
	}
	assert.Equal(t, map[string]domain.PeerContext{"m": {Tokens: 500, Open: true}, "other": {Open: true}}, contexts(t.Context()), "a peer's hosts are not ours to promise")
	only := &domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"small": {}}}
	assert.Equal(t, map[string]domain.PeerContext{"m": {Tokens: 100}}, contexts(domain.WithClient(t.Context(), only)), "nor is a host that the caller may not use")
}
