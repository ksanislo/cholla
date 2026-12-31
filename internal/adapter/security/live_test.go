package security

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func carrying(key string) http.Header { return http.Header{"Authorization": {"Bearer " + key}} }

func registry(t *testing.T, clients ...config.ClientConfig) *ClientRegistry {
	t.Helper()
	r, err := NewClientRegistry(clientsConfig(clients...))
	require.NoError(t, err)
	return r
}

func TestKeyHash(t *testing.T) {
	key, hash := NewClientKey()
	other, _ := NewClientKey()
	assert.NotEqual(t, key, other)
	assert.GreaterOrEqual(t, len(key), 40)
	r := registry(t, config.ClientConfig{Name: "alice", KeyHash: hash})
	require.NotNil(t, r.Authenticate(carrying(key)))
	assert.Nil(t, r.Authenticate(carrying(other)))
	assert.Nil(t, r.Authenticate(carrying(hash)), "the hash itself opens nothing")
	assert.Nil(t, r.Authenticate(http.Header{}))

	for name, c := range map[string]config.ClientConfig{
		"a key instead":   {KeyHash: testClientKey},
		"no method":       {KeyHash: hash[len("sha256:"):]},
		"cut off":         {KeyHash: hash[:len(hash)-2]},
		"of an empty key": {KeyHash: HashClientKey("")},
		"and a key":       {KeyHash: hash, Key: testClientKey},
		"and a file":      {KeyHash: hash, KeyFile: "/some/file"},
		"and networks":    {KeyHash: hash, TrustedNetworks: []string{"192.168.1.0/24"}},
	} {
		c.Name = "alice"
		_, err := NewClientRegistry(clientsConfig(c))
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), testClientKey, name)
		assert.NotContains(t, err.Error(), hash[10:40], name)
	}
	_, err := NewClientRegistry(clientsConfig(config.ClientConfig{Name: "alice", Key: key}, config.ClientConfig{Name: "bob", KeyHash: hash}))
	assert.ErrorContains(t, err, "same as client")
}

func TestTakeOver(t *testing.T) {
	shared := map[string]config.KeychainEntry{"open": {Shared: true}}
	const aliceNew, bobKey = "alice-new-0123456789", "bob-secret-0123456789"
	first := registry(t, config.ClientConfig{Name: "alice", Key: testClientKey, RequestsPerMinute: 2, Keychain: shared},
		config.ClientConfig{Name: "bob", Key: bobKey, Keychain: shared})
	alice, bob := first.Authenticate(carrying(testClientKey)), first.Authenticate(carrying(bobKey))
	for range 2 {
		_, ok := alice.Allow()
		require.True(t, ok)
	}

	second := registry(t, config.ClientConfig{Name: "alice", Key: aliceNew, RequestsPerMinute: 2, MaxConcurrent: 3, Keychain: map[string]config.KeychainEntry{"bearer": {Shared: true}}})
	added, changed, removed, same := second.Changes(first)
	assert.Empty(t, added)
	assert.Equal(t, []string{"alice"}, changed)
	assert.Equal(t, []string{"bob"}, removed)
	assert.False(t, same)
	second.TakeOver(first, 1)

	assert.Nil(t, second.Authenticate(carrying(testClientKey)), "the old key")
	now := second.Authenticate(carrying(aliceNew))
	require.NotNil(t, now)
	_, ok := now.Allow()
	assert.False(t, ok, "a new key is no new allowance")
	assert.Nil(t, first.Authenticate(carrying(bobKey)), "not even by a request that still looks at the old set")

	current, valid := alice.Client.Current()
	assert.True(t, valid)
	assert.Equal(t, 3, current.MaxConcurrent)
	assert.True(t, bob.Client.Removed())
	open, bearer, later := &domain.Endpoint{Name: "open"}, &domain.Endpoint{Name: "bearer"}, &domain.Endpoint{Name: "bearer", Since: 1}
	assert.False(t, alice.Client.Allows(open), "it was taken out of the keychain")
	assert.True(t, alice.Client.Allows(bearer))
	assert.False(t, alice.Client.Allows(later), "a host that came after the request")
	assert.True(t, now.Client.Allows(later))

	third := registry(t, config.ClientConfig{Name: "alice", Key: aliceNew}, config.ClientConfig{Name: "bob", Key: bobKey, Keychain: shared})
	third.TakeOver(second, 2)
	assert.True(t, bob.Client.Removed(), "another client of that name does not bring back the old one's requests")
	assert.False(t, third.Authenticate(carrying(bobKey)).Client.Removed())

	_, _, _, same = registry(t, config.ClientConfig{Name: "alice", Key: aliceNew}, config.ClientConfig{Name: "bob", Key: bobKey, Keychain: shared}).Changes(third)
	assert.True(t, same)
}
