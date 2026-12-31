package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

type arrivedBody struct {
	body   string
	length int64
}

// recordingBackend answers with status and remembers what it was sent.
func recordingBackend(t *testing.T, status int) (server *httptest.Server, arrived func() []arrivedBody) {
	t.Helper()
	var mu sync.Mutex
	var seen []arrivedBody
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, arrivedBody{string(body), r.ContentLength})
		mu.Unlock()
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server, func() []arrivedBody {
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

// Some simple backends only read Content-Length and take a chunked body for an empty one.
func TestBodyLength_BothEngines(t *testing.T) {
	t.Parallel()
	const sent = `{"model":"name","x":1}`
	for _, tt := range []struct {
		name          string
		method        string
		body          string
		first, second string // the models that the endpoints call it
		wantA, wantB  string
		chunked       bool
	}{
		{name: "plain", body: sent, wantA: sent, wantB: sent},
		{name: "chunked from the client", body: sent, chunked: true, wantA: sent, wantB: sent},
		{name: "rewritten for both", body: sent, first: "a-longer-name", second: "b", wantA: `{"model":"a-longer-name","x":1}`, wantB: `{"model":"b","x":1}`},
		{name: "rewritten for the first only", body: sent, first: "a-longer-name", wantA: `{"model":"a-longer-name","x":1}`, wantB: sent},
		{name: "chunked and rewritten", body: sent, chunked: true, second: "a-longer-name", wantA: sent, wantB: `{"model":"a-longer-name","x":1}`},
		{name: "empty"},
		{name: "empty and chunked", chunked: true},
		{name: "a GET", method: http.MethodGet},
	} {
		for _, engine := range []string{DefaultProxySherpa, DefaultProxyOlla} {
			t.Run(engine+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				a, atA := recordingBackend(t, http.StatusServiceUnavailable)
				b, atB := recordingBackend(t, http.StatusOK)
				discovery := &mockDiscoveryService{endpoints: []*domain.Endpoint{
					createTestEndpoint("a", a.URL, domain.StatusHealthy), createTestEndpoint("b", b.URL, domain.StatusHealthy),
				}}
				collector := createTestStatsCollector()
				svc, err := NewFactory(collector, nil, createTestLogger()).Create(engine, discovery, newMockEndpointSelector(collector), &Configuration{})
				require.NoError(t, err)

				names := map[string]string{}
				if tt.first != "" {
					names[a.URL] = tt.first
				}
				if tt.second != "" {
					names[b.URL] = tt.second
				}
				method := tt.method
				if method == "" {
					method = http.MethodPost
				}
				_, stats, rlog := createTestRequestWithBody(method, "/v1/chat/completions", "")
				// A real server in front, since its requests differ from those of httptest.
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := constants.WithModelAliasMap(r.Context(), names)
					assert.NoError(t, svc.ProxyRequestToEndpoints(ctx, w, r.WithContext(ctx), discovery.endpoints, stats, rlog))
				}))
				defer front.Close()
				var body io.Reader = strings.NewReader(tt.body)
				if tt.chunked {
					body = io.MultiReader(body)
				}
				req, err := http.NewRequestWithContext(t.Context(), method, front.URL+"/v1/chat/completions", body)
				require.NoError(t, err)
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()

				assert.Equal(t, []arrivedBody{{tt.wantA, int64(len(tt.wantA))}}, atA())
				assert.Equal(t, []arrivedBody{{tt.wantB, int64(len(tt.wantB))}}, atB())
			})
		}
	}
}
