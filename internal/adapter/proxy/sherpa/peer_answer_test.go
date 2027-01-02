package sherpa

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// The machine that answered behind a linked gateway is kept in the record of the request,
// although our own client still gets the name of the gateway.
func TestPeerAnswer_NamesTheMachineThatAnswered(t *testing.T) {
	t.Parallel()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(constants.HeaderXOllaEndpoint, "box-a")
		w.Header().Set(constants.HeaderXOllaModel, "real-model")
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()
	u, err := url.Parse(gateway.URL)
	require.NoError(t, err)
	endpoint := &domain.Endpoint{Name: "north", URL: u, URLString: gateway.URL, Status: domain.StatusHealthy, Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	endpoint.Availability.SetPeerHosts(&domain.PeerHosts{At: time.Now(), Revision: "r1", Hosts: []domain.FleetHost{{Name: "box-a"}}})

	config := &Configuration{StreamBufferSize: 8192}
	service, err := NewService(&testDiscoveryService{}, &testSelector{}, config, nil, nil, createRetryTestLogger())
	require.NoError(t, err)
	defer service.Cleanup()

	progress := domain.NewRequestProgress(domain.RequestAbout{Model: "asked"})
	r := httptest.NewRequest(http.MethodPost, "/olla/test", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	require.NoError(t, service.ProxyRequestToEndpointsWithRetry(domain.WithRequestProgress(t.Context(), progress), w, r,
		[]*domain.Endpoint{endpoint}, &ports.RequestStats{StartTime: time.Now()}, createRetryTestLogger()))

	at := progress.Snapshot()
	assert.Equal(t, "north", at.Host, "the gateway keeps its place")
	assert.Equal(t, "box-a", at.Behind)
	assert.Equal(t, "real-model", at.Model)
}
