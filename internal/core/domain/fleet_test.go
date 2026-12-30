package domain

import (
	"net/http"
	"testing"
)

func TestForwardedByOlla(t *testing.T) {
	tests := []struct {
		name, header, value string
		want                bool
	}{
		{"none", "Accept", "olla/v1", false},
		{"via", "Via", "1.1 olla/v0.2.0", true},
		{"via after another proxy", "Via", "1.0 nginx, 1.1 olla/v0.2.0", true},
		{"via before another proxy", "Via", "1.1 olla/dev, 1.1 caddy", true},
		{"another proxy", "Via", "1.1 caddy", false},
		{"olla only mentioned", "Via", "1.1 caddy (for olla/v1)", false},
		{"proxied by", "X-Proxied-By", "Olla/v0.2.0", true},
		{"proxied by another", "X-Proxied-By", "Ollama", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			h.Set(tt.header, tt.value)
			if got := ForwardedByOlla(h); got != tt.want {
				t.Errorf("got %t", got)
			}
		})
	}
}
