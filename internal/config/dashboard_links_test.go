package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDashboard_TitleAndLinks(t *testing.T) {
	t.Parallel()
	validate := func(change func(*Config)) error {
		cfg := DefaultConfig()
		cfg.Dashboard.Enabled = true
		cfg.Discovery.Static.Endpoints = []EndpointConfig{{Name: "host-a"}, {Name: "site", Peer: true}}
		change(cfg)
		return cfg.Validate()
	}
	link := func(l DashboardLink) func(*Config) {
		return func(c *Config) { c.Dashboard.Links = []DashboardLink{l} }
	}
	require.NoError(t, validate(func(c *Config) {
		c.Dashboard.Title = "Our models é"
		c.Dashboard.Links = []DashboardLink{{Name: "Host A", URL: "https://host-a.example/x?y=1", Endpoint: "host-a"}, {Name: "Docs", URL: "http://docs.example:8080"}}
	}))
	require.NoError(t, validate(link(DashboardLink{Name: "x", URL: "https://a.example", Endpoint: "site/gpu-1"})), "a host behind a peer")
	for _, url := range []string{"", "host-a.example", "//host-a.example", "javascript:alert(1)", "JAVASCRIPT:alert(1)", "data:text/html,x", "ftp://host-a.example",
		"https://", "https://:443", "https://me:secret@host-a.example", "https://host-a.example/\n", "https://x.example/" + strings.Repeat("a", 2048)} {
		err := validate(link(DashboardLink{Name: "x", URL: url}))
		require.ErrorContains(t, err, "links[0]", url)
		assert.NotContains(t, err.Error(), "secret")
	}
	for _, name := range []string{"", " ", "a\nb", "a\u202eb", strings.Repeat("a", 41)} {
		require.Error(t, validate(link(DashboardLink{Name: name, URL: "https://a.example"})), "%q", name)
	}
	require.ErrorContains(t, validate(func(c *Config) { c.Dashboard.Title = "a\tb" }), "title")
	require.ErrorContains(t, validate(func(c *Config) { c.Dashboard.ViewerKeyFile = "key" }), "needs clients")
}

func TestDashboard_LinkToUnknownHostIsLeftOut(t *testing.T) {
	t.Parallel()
	link := func(endpoint string) DashboardLink {
		return DashboardLink{Name: "x", URL: "https://a.example", Endpoint: endpoint}
	}
	cfg := DefaultConfig()
	cfg.Dashboard.Enabled = true
	cfg.Discovery.Static.Endpoints = []EndpointConfig{{Name: "host-a"}, {Name: "site", Peer: true}}
	written := []DashboardLink{link("gone"), link("host-a"), link("host-a/gpu-1"), link("site/gpu-1"), link("")}
	cfg.Dashboard.Links = written
	require.NoError(t, cfg.Validate())
	assert.Equal(t, []DashboardLink{link("host-a"), link("site/gpu-1"), link("")}, cfg.Dashboard.Links)
	assert.Equal(t, "gone", written[0].Endpoint, "what was handed in is not changed")

	broken := link("gone")
	broken.URL = "javascript:alert(1)"
	cfg.Dashboard.Links = []DashboardLink{broken}
	require.ErrorContains(t, cfg.Validate(), "links[0]", "a bad address is still an error")
}
