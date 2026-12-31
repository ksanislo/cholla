package core

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// aheadSelector sends every request to busy and wants empty to load.
type aheadSelector struct {
	busy, empty *domain.Endpoint
	active      atomic.Int64 // on empty
	done        atomic.Bool
	failed      atomic.Bool
}

func (s *aheadSelector) Name() string { return "test" }

func (s *aheadSelector) Select(ctx context.Context, _ []*domain.Endpoint) (*domain.Endpoint, error) {
	if ahead := domain.LoadAheadFrom(ctx); ahead != nil {
		ahead.Endpoint, ahead.Model, ahead.Done = s.empty, "real-name", func(failed bool) { s.done.Store(true); s.failed.Store(failed) }
	}
	return s.busy, nil
}

func (s *aheadSelector) IncrementConnections(e *domain.Endpoint) {
	if e == s.empty {
		s.active.Add(1)
	}
}

func (s *aheadSelector) DecrementConnections(e *domain.Endpoint) {
	if e == s.empty {
		s.active.Add(-1)
	}
}

func TestLoadAhead(t *testing.T) {
	for _, tt := range []struct {
		path, limit string // of what is sent
		held        bool
		sent        bool
	}{
		{path: "/v1/chat/completions", limit: `"max_tokens":1`, sent: true},
		{path: "/v1/messages", limit: `"max_tokens":1`, sent: true},
		{path: "/api/chat", limit: `"num_predict":1`, sent: true},
		{path: "/v1/embeddings"},
		{path: "/v1/chat/completions", held: true},
	} {
		t.Run(tt.path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				holds := func() []domain.Hold {
					if tt.held {
						return []domain.Hold{{Path: "x"}}
					}
					return nil
				}
				s := &aheadSelector{
					busy:  &domain.Endpoint{Name: "busy", URLString: "http://busy"},
					empty: &domain.Endpoint{Name: "empty", URLString: "http://empty", Availability: domain.NewAvailability(holds, false, 0)},
				}
				var body string
				var own *http.Request
				proxy := func(ctx context.Context, w http.ResponseWriter, r *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
					if e == s.busy {
						w.WriteHeader(http.StatusOK)
						return nil
					}
					time.Sleep(time.Minute) // the load
					if ctx.Err() != nil {
						t.Error("the load ended with the client's request")
					}
					sent, _ := io.ReadAll(r.Body)
					own, body = r, string(sent)
					w.WriteHeader(http.StatusOK)
					return nil
				}
				ctx, leave := context.WithCancel(constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{Key: "chat", Tags: []string{"tag"}}))
				ctx = constants.WithRequestRank(ctx, domain.RequestRank{Rank: 9, Band: domain.RankBandHigh, Claimed: true})
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, tt.path, strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"secret"}]}`))
				r.Header.Set("Authorization", "Bearer key")
				r.Header.Set("X-Session-Id", "chat")
				start := time.Now()
				err := retryHandlerWith(proxyconfig.RetryPolicy{}).ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{s.busy, s.empty}, s, &ports.RequestStats{Model: "m"}, proxy)
				if err != nil || time.Since(start) != 0 {
					t.Fatalf("%v, and the client waited %v", err, time.Since(start))
				}
				leave()
				if tt.sent && s.active.Load() != 1 {
					t.Error("the load is not counted on the host")
				}
				time.Sleep(2 * time.Minute)
				if s.active.Load() != 0 || (tt.sent || tt.held) != s.done.Load() {
					t.Errorf("left over: %d, done %t", s.active.Load(), s.done.Load())
				}
				if !tt.sent {
					if own != nil {
						t.Errorf("sent %s", body)
					}
					return
				}
				rank, _ := constants.GetRequestRank(own.Context())
				affinity := constants.GetStickyAffinity(own.Context())
				if !strings.Contains(body, tt.limit) || !strings.Contains(body, `"model":"real-name"`) || strings.Contains(body, "secret") ||
					own.Header.Get("Authorization") != "Bearer key" || own.Header.Get("X-Session-Id") != "" ||
					rank.Rank != domain.MinSentRank || affinity.Key != "" || len(affinity.Tags) != 0 {
					t.Errorf("sent %s, %v, rank %+v, %+v", body, own.Header, rank, affinity)
				}
			})
		})
	}
}

func TestLoadAhead_Panic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &aheadSelector{busy: &domain.Endpoint{Name: "busy", URLString: "http://busy"}, empty: &domain.Endpoint{Name: "empty", URLString: "http://empty"}}
		proxy := func(_ context.Context, w http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
			if e == s.empty {
				panic("boom")
			}
			w.WriteHeader(http.StatusOK)
			return nil
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		err := retryHandlerWith(proxyconfig.RetryPolicy{}).ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, []*domain.Endpoint{s.busy, s.empty}, s, &ports.RequestStats{Model: "m"}, proxy)
		synctest.Wait()
		if err != nil || s.active.Load() != 0 || !s.done.Load() || !s.failed.Load() {
			t.Errorf("%v, left over: %d, done %t", err, s.active.Load(), s.done.Load())
		}
	})
}

func TestLoadAhead_Outcome(t *testing.T) {
	host := &domain.Endpoint{Name: "empty", URLString: "http://empty"}
	for _, tt := range []struct {
		name   string
		status int
		body   string
		err    error
		failed bool
	}{
		{"answered", 200, `{"choices":[]}`, nil, false},
		{"an error after a 200", 200, `{"error":{"message":"the engine ended"}}`, nil, true},
		{"an error", 500, `{}`, nil, true},
		{"loading now", 0, "", &RefusalError{Cause: ErrUnavailable, Status: 503}, false},
		{"loading behind a peer", 0, "", &RefusalError{Status: 503}, false},
		{"no right to load", 0, "", &RefusalError{Cause: ErrWontSwitch, Status: 403}, true},
		{"cards held", 0, "", &RefusalError{Cause: ErrCardsHeld, Status: 503}, true},
		{"no answer", 0, "", io.ErrUnexpectedEOF, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &aheadSelector{empty: host}
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
				ctx, ahead := offerLoadAhead(t.Context(), r)
				_, _ = s.Select(ctx, nil)
				retryHandlerWith(proxyconfig.RetryPolicy{}).loadAhead(ctx, r, s, ahead, func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					if tt.status != 0 {
						w.WriteHeader(tt.status)
						_, _ = io.WriteString(w, tt.body)
					}
					return tt.err
				})
				synctest.Wait()
				if !s.done.Load() || s.failed.Load() != tt.failed {
					t.Errorf("done %t, failed %t", s.done.Load(), s.failed.Load())
				}
			})
		})
	}
}
