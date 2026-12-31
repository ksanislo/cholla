package config

import (
	"slices"
	"testing"
)

func TestRankNames(t *testing.T) {
	cfg := DefaultConfig()
	if got := cfg.RankFields(); !slices.Equal(got, []string{"priority", "rank"}) {
		t.Errorf("fields %v", got)
	}
	if got := cfg.RankHeaders(); len(got) != 3 || !slices.Contains(got, "X-Saguaro-Rank") {
		t.Errorf("headers %v", got)
	}
	cfg.Proxy.RankRouting.BodyField = ""
	if got := cfg.RankFields(); len(got) != 0 {
		t.Errorf("fields without a body_field: %v", got)
	}
	cfg.Proxy.RankRouting.RankHeader = "X-Mine"
	for _, ep := range []EndpointConfig{{Peer: true}, {Type: "saguaro"}} {
		cfg.Discovery.Static.Endpoints = []EndpointConfig{ep}
		if got := cfg.RankFields(); !slices.Equal(got, []string{"rank", "priority"}) {
			t.Errorf("%+v reads the usual fields, got %v", ep, got)
		}
	}
	cfg.Proxy.RankRouting.RankHeader = ""

	cfg.Proxy.RankRouting.Headers = []string{"X-Mine"}
	for header, want := range map[string]bool{"x_saguaro_priority": true, "X-Mine": true, "X-Team": false, "": false} {
		cfg.Discovery.Static.Endpoints = []EndpointConfig{{}, {Headers: map[string]string{header: "low"}}}
		if got := cfg.FixesRank(); got != want {
			t.Errorf("%q: %v", header, got)
		}
	}
}
