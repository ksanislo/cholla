package util

import (
	"net/http"
	"testing"
)

func TestViaProxy(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-Server", "X-Real-IP", "Forwarded", "Via",
		"CF-Connecting-IP", "True-Client-IP", "X_Forwarded_For",
	} {
		for _, value := range []string{"something", ""} {
			h := http.Header{}
			h.Set(name, value)
			if !ViaProxy(h) {
				t.Errorf("%s: %q does not count", name, value)
			}
		}
	}
	if ViaProxy(http.Header{"Accept": {"*/*"}, "User-Agent": {"via"}, "X-Requested-With": {"x"}}) {
		t.Error("a browser on its own counts as a proxy")
	}
}
