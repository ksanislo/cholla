package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func TestAskCount_HostThatDoesNotAnswer(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		answer http.HandlerFunc
		leaves bool // the client does, before the answer
		count  int64
		until  time.Duration // not asked again
	}{
		{name: "counts", answer: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"input_tokens":7}`)) }, count: 7},
		{name: "hangs", answer: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, until: countPause},
		{name: "stops halfway", answer: func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"input_`))
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, until: countPause},
		{name: "breaks off", answer: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, until: countPause},
		{name: "cannot count", answer: http.NotFound, until: countRetry},
		{name: "refuses this one", answer: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }},
		{name: "client leaves", answer: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, leaves: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body) // only then does the server notice that the caller has left
				tt.answer(w, r)
			}))
			defer host.Close()
			a := &Application{}
			timeout := 200 * time.Millisecond
			if tt.leaves {
				timeout = 10 * time.Second
			}
			a.counts.once.Do(func() { a.counts.client = &http.Client{Timeout: timeout} })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.leaves {
				time.AfterFunc(50*time.Millisecond, cancel)
			}
			endpoint := &domain.Endpoint{Name: "a", URLString: host.URL, Type: domain.ProfileSaguaro}
			r := httptest.NewRequest(http.MethodPost, countPath, http.NoBody).WithContext(ctx)
			count, ok := a.askCount(r, endpoint, []byte(`{}`))
			assert.Equal(t, tt.count, count)
			assert.Equal(t, tt.count > 0, ok)
			require.Equal(t, tt.until > 0, a.counts.unable(endpoint))
			if tt.until > 0 {
				until, _ := a.counts.without.Load(endpoint.URLString)
				assert.WithinDuration(t, time.Now().Add(tt.until), until.(time.Time), 5*time.Second)
			}
		})
	}
}
