package core

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/core/domain"
)

func TestCopyHeaders_Keychain(t *testing.T) {
	const ollaKey = "olla-key"
	client := &domain.Client{Name: "alice", Keychain: map[string]domain.ClientCredential{
		"own": {Key: "host-key"}, "shared": {Shared: true},
	}}
	for name, tt := range map[string]struct {
		endpoint domain.Endpoint
		want     http.Header
	}{
		"no auth block":                       {domain.Endpoint{Name: "own"}, http.Header{"Authorization": {"Bearer host-key"}}},
		"bearer":                              {domain.Endpoint{Name: "own", AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer olla-own"}, http.Header{"Authorization": {"Bearer host-key"}}},
		"api_key":                             {domain.Endpoint{Name: "own", AuthHeaderName: "X-Api-Key", AuthHeaderValue: "olla-own"}, http.Header{"X-Api-Key": {"host-key"}}},
		"keychain beats the client's own key": {domain.Endpoint{Name: "own", AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer olla-own", ForwardClientKey: true}, http.Header{"Authorization": {"Bearer host-key"}}},
		"shared":                              {domain.Endpoint{Name: "shared", AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer olla-own"}, http.Header{"Authorization": {"Bearer olla-own"}}},
		"shared without auth":                 {domain.Endpoint{Name: "shared"}, http.Header{}},
		"not in the keychain":                 {domain.Endpoint{Name: "other", AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer olla-own"}, http.Header{}},
		"not listed, forwards":                {domain.Endpoint{Name: "other", AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer olla-own", ForwardClientKey: true}, http.Header{}},
	} {
		for _, sent := range []http.Header{{"Authorization": {"Bearer " + ollaKey}}, {"X-Api-Key": {ollaKey}}} {
			t.Run(name, func(t *testing.T) {
				orig := httptest.NewRequest(http.MethodPost, "/", nil)
				orig.Header = sent
				orig = orig.WithContext(domain.WithClient(orig.Context(), client))
				out := httptest.NewRequest(http.MethodPost, "/", nil)
				CopyHeaders(out, orig, &tt.endpoint)

				got := http.Header{}
				for _, name := range []string{"Authorization", "X-Api-Key"} {
					if v := out.Header.Values(name); len(v) > 0 {
						got[name] = v
					}
				}
				assert.Equal(t, tt.want, got)
				for name, values := range out.Header {
					for _, v := range values {
						assert.NotContains(t, v, ollaKey, name)
					}
				}
			})
		}
	}
}
