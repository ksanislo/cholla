package olla

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

func unreachableEndpoint(t *testing.T) *domain.Endpoint {
	t.Helper()
	u, err := url.Parse("http://127.0.0.1:9")
	require.NoError(t, err)
	return &domain.Endpoint{Name: "asleep", URL: u, URLString: u.String(), Status: domain.StatusHealthy}
}

func TestOllaDialTimeout_FailsOverAndDemotes(t *testing.T) {
	asleep := unreachableEndpoint(t)
	var got atomic.Value
	okEP := recordingBackend(t, &got)
	disc := &demotionRecorder{}
	svc := newEOFTestService(t, disc)
	// Only this endpoint's dials time out; the error is Go's own.
	svc.getOrCreateEndpointPool(asleep.Name).transport.DialContext = (&net.Dialer{Timeout: time.Nanosecond}).DialContext

	rec, err := postVia(t, svc, `{"prompt":"hi"}`, asleep, okEP)

	require.NoError(t, err)
	assert.Equal(t, "success", rec.Body.String())
	assert.Equal(t, `{"prompt":"hi"}`, got.Load(), "POST body must reach the second backend intact")
	assert.Equal(t, []string{"asleep"}, disc.names())
	assert.Equal(t, int64(1), svc.GetCircuitBreaker("asleep").Failures())
}

// The backend accepted the request and may be working on it, so replaying it
// elsewhere could run the prompt twice.
func TestOllaResponseHeaderTimeout_DoesNotFailOver(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	u, err := url.Parse(slow.URL)
	require.NoError(t, err)
	slowEP := &domain.Endpoint{Name: "slow", URL: u, URLString: slow.URL, Status: domain.StatusHealthy}

	var got atomic.Value
	okEP := recordingBackend(t, &got)
	disc := &demotionRecorder{}
	svc := newEOFTestService(t, disc)
	svc.getOrCreateEndpointPool(slowEP.Name).transport.ResponseHeaderTimeout = 50 * time.Millisecond

	_, err = postVia(t, svc, `{"prompt":"hi"}`, slowEP, okEP)

	require.Error(t, err)
	assert.Nil(t, got.Load(), "second backend must not see the request")
	assert.Empty(t, disc.names())
}

func TestOllaClientLeavesDuringDial_NoDemotion(t *testing.T) {
	asleep := unreachableEndpoint(t)
	var got atomic.Value
	okEP := recordingBackend(t, &got)
	disc := &demotionRecorder{}
	svc := newEOFTestService(t, disc)
	dialling := make(chan struct{})
	svc.getOrCreateEndpointPool(asleep.Name).transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(dialling)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-dialling
		cancel()
	}()
	req := httptest.NewRequest(http.MethodPost, "/olla/test", strings.NewReader("{}"))
	err := svc.ProxyRequestToEndpoints(ctx, httptest.NewRecorder(), req.WithContext(ctx),
		[]*domain.Endpoint{asleep, okEP}, &ports.RequestStats{StartTime: time.Now()}, createTestLogger())

	require.Error(t, err)
	assert.Nil(t, got.Load())
	assert.Empty(t, disc.names())
	assert.Zero(t, svc.GetCircuitBreaker("asleep").Failures())
}
