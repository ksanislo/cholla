package security

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestTrustedNetworks_Errors(t *testing.T) {
	for network, want := range map[string]string{
		"0.0.0.0/0": "public", "::/0": "public", "8.8.8.0/24": "public", "10.0.0.0/7": "public", "192.168.0.0/15": "public",
		"172.0.0.0/8": "public", "128.0.0.0/1": "public", "2000::/3": "public", "fc00::/6": "public", "1.1.1.1": "public",
		"::ffff:10.0.0.0/104": "public", "::ffff:0:0/96": "public", "192.0.2.7/24": "bits set after its prefix",
		"": "not a network", "localhost": "not a network", "fe80::1%eth0": "not a network", "10.0.0.0/33": "not a network",
	} {
		_, err := NewClientRegistry(clientsConfig(config.ClientConfig{Name: "home", TrustedNetworks: []string{network}}))
		assert.ErrorContains(t, err, want, network)
	}
	home := config.ClientConfig{Name: "home", TrustedNetworks: []string{"192.0.2.0/24"}}
	withKey, allPaths, showHosts := home, home, home
	withKey.Key, allPaths.AllowAllPaths = testClientKey, true
	showHosts.ShowHosts = config.ShowHostsFor(domain.HostView{Named: true})
	for want, clients := range map[string][]config.ClientConfig{
		"either a key":       {withKey},
		"allow_all_paths":    {allPaths},
		"show_hosts needs":   {showHosts},
		"also a network of":  {home, {Name: "other", TrustedNetworks: []string{"198.51.100.1", "192.0.2.0/24"}}},
		"leave_free must be": {{Name: "x", Key: testClientKey, LeaveFree: -1}},
		"only matters":       {{Name: "x", Key: testClientKey, AcceptWrongKey: true}},
		"key_file is requir": {{Name: "x"}},
	} {
		_, err := NewClientRegistry(clientsConfig(clients...))
		assert.ErrorContains(t, err, want)
	}
}

// The one with the smallest network counts, in whatever order they stand, and what it may not do
// is not made up for by the others.
func TestFromNetwork_TheSmallestCounts(t *testing.T) {
	everybody := config.ClientConfig{Name: "everybody", TrustedNetworks: []string{"192.0.2.0/24", "2001:db8::/32"}, AcceptWrongKey: true}
	part := config.ClientConfig{Name: "part", TrustedNetworks: []string{"192.0.2.128/25"}}
	one := config.ClientConfig{Name: "one", TrustedNetworks: []string{"192.0.2.200", "2001:db8::7"}}
	for _, clients := range [][]config.ClientConfig{{everybody, part, one}, {one, part, everybody}} {
		r, err := NewClientRegistry(clientsConfig(clients...))
		require.NoError(t, err)
		ask := func(addr, key string) string {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req.RemoteAddr = addr
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			if client, _ := r.FromNetwork(req); client != nil {
				return client.Client.Name
			}
			return ""
		}
		for addr, want := range map[string]string{
			"192.0.2.9:1": "everybody", "192.0.2.129:1": "part", "192.0.2.200:1": "one", "[::ffff:192.0.2.200]:1": "one",
			"[2001:db8::7]:1": "one", "[2001:db8::8]:1": "everybody", "198.51.100.1:1": "",
		} {
			assert.Equal(t, want, ask(addr, ""), addr)
		}
		assert.Equal(t, "everybody", ask("192.0.2.9:1", "unknown"))
		assert.Empty(t, ask("192.0.2.200:1", "unknown"), "the wider network takes unknown keys, this one does not")
	}
}

func TestFromNetwork(t *testing.T) {
	r, err := NewClientRegistry(clientsConfig(
		config.ClientConfig{Name: "alice", Key: testClientKey},
		config.ClientConfig{Name: "strict", TrustedNetworks: []string{"192.0.2.0/24", "fd00::/8"}},
		config.ClientConfig{Name: "dummy", TrustedNetworks: []string{"198.51.100.7"}, AcceptWrongKey: true},
	))
	require.NoError(t, err)
	assert.Equal(t, 3, r.Len())
	assert.Equal(t, []string{"strict: 192.0.2.0/24, fd00::/8", "dummy: 198.51.100.7/32 (also with an unknown key)"}, r.Networks())

	const strict, dummy, outside = "192.0.2.9:1", "198.51.100.7:1", "203.0.113.5:1"
	for name, tt := range map[string]struct {
		from   string
		header http.Header
		want   string
	}{
		"inside":                    {strict, nil, "strict"},
		"mapped into IPv6":          {"[::ffff:192.0.2.9]:1", nil, "strict"},
		"IPv6":                      {"[fd00::5]:1", nil, "strict"},
		"outside":                   {outside, nil, ""},
		"next to a single address":  {"198.51.100.8:1", nil, ""},
		"no address":                {"@", nil, ""},
		"no port":                   {"192.0.2.9", nil, ""},
		"empty bearer":              {strict, http.Header{"Authorization": {"Bearer "}}, "strict"},
		"wrong key":                 {strict, http.Header{"Authorization": {"Bearer nope"}}, ""},
		"wrong x-api-key":           {strict, http.Header{"X-Api-Key": {"nope"}}, ""},
		"other scheme":              {strict, http.Header{"Authorization": {"Basic dTpw"}}, ""},
		"wrong key accepted":        {dummy, http.Header{"Authorization": {"Bearer nope"}}, "dummy"},
		"claims to be inside":       {outside, http.Header{"X-Forwarded-For": {"192.0.2.9"}}, ""},
		"claims it otherwise":       {outside, http.Header{"X-Real-Ip": {"192.0.2.9"}, "Forwarded": {"for=192.0.2.9"}}, ""},
		"through a proxy inside":    {strict, http.Header{"X-Forwarded-For": {"192.0.2.9"}}, ""},
		"an empty forwarded header": {strict, http.Header{"X-Forwarded-For": {""}}, ""},
		"only the protocol":         {strict, http.Header{"X-Forwarded-Proto": {"https"}}, ""},
		"with underscores":          {strict, http.Header{"X_forwarded_for": {"1.1.1.1"}}, ""},
		"Via":                       {strict, http.Header{"Via": {"1.1 olla"}}, ""},
		"Forwarded":                 {strict, http.Header{"Forwarded": {"for=1.1.1.1"}}, ""},
		"CDN":                       {dummy, http.Header{"Cf-Connecting-Ip": {"1.1.1.1"}}, ""},
		"a web page":                {strict, http.Header{"Origin": {"http://192.0.2.1"}}, ""},
		"a sandboxed page":          {strict, http.Header{"Origin": {"null"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/", nil)
			req.RemoteAddr, req.Header = tt.from, tt.header
			got := ""
			if client, _ := r.FromNetwork(req); client != nil {
				got = client.Client.Name
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
