package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func TestMarkViaOlla_PeerWait(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		via, wait     string
		passes, waits bool
	}{
		{"1.1 olla/v1", "20s; id=x", false, true},
		{"1.1 olla/v1", "", true, false},
		{"1.1 olla/v1", "nonsense", true, false},
		{"", "20s; id=x", false, false}, // from a client, which waits as ever
	} {
		r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		r.Header.Set(constants.HeaderVia, tt.via)
		r.Header.Set(constants.HeaderXOllaPeerWait, tt.wait)
		MarkViaOlla(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, waits := domain.PeerWaitFrom(r.Context())
			assert.Equal(t, tt.waits, waits, tt)
			assert.Equal(t, tt.passes, domain.PassesThrough(r.Context()), tt)
		})).ServeHTTP(httptest.NewRecorder(), r)
	}
}

func TestMarkViaOlla_NeededContext(t *testing.T) {
	t.Parallel()
	for via, want := range map[string]int64{"1.1 olla/v1": 500, "": 0} {
		r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		r.Header.Set(constants.HeaderVia, via)
		r.Header.Set(constants.HeaderXOllaMinContext, "500")
		MarkViaOlla(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			assert.Equal(t, want, domain.NeededContext(r.Context()), "only another Olla may ask for it")
		})).ServeHTTP(httptest.NewRecorder(), r)
	}
}
