package domain

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNamedHosts(t *testing.T) {
	t.Parallel()
	odd := []string{"gpu-1", "gpu 2", "a,b", "50%", "alice/gpu", "Köln", "a\nb"}
	written := FormatNamedHosts(odd)
	assert.NotContains(t, written, "\n")
	names, err := ParseNamedHosts([]string{written})
	require.NoError(t, err)
	assert.Equal(t, odd, names)

	names, err = ParseNamedHosts([]string{" gpu-1 ,\tgpu-2,gpu-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"gpu-1", "gpu-2"}, names)

	most := strings.TrimSuffix(strings.Repeat("h,", MaxFleetHosts), ",")
	_, err = ParseNamedHosts([]string{most})
	require.NoError(t, err)

	for name, values := range map[string][]string{
		"none": nil, "empty": {""}, "blank": {"  "}, "sent twice": {"gpu-1", "gpu-1"}, "a gap": {"gpu-1,,gpu-2"}, "a comma at the end": {"gpu-1,"},
		"too many": {most + ",h"}, "a long name": {strings.Repeat("n", maxNamedHost+1)}, "very long": {strings.Repeat("gpu-1,", 1<<16)},
		"a control character": {"gpu\x00"}, "a line": {"gpu-1\r\nX: y"}, "a space within": {"gpu 1"}, "not ASCII": {"gpü"}, "a bad escape": {"gpu%2"}, "another": {"%zz"},
	} {
		_, err := ParseNamedHosts(values)
		assert.ErrorIs(t, err, ErrNamedHosts, name)
	}
}

func TestMayUse_NamedHosts(t *testing.T) {
	t.Parallel()
	client := &Client{Name: "c", Keychain: map[string]ClientCredential{"gpu": {}, "spare": {}, "alice": {}, "alice/gpu": {}}}
	may := func(ctx context.Context, e *Endpoint) bool {
		allowed := AllowedEndpoints(ctx, []*Endpoint{e})
		assert.Equal(t, MayUse(ctx, e), len(allowed) == 1, "both answer alike")
		return len(allowed) == 1
	}
	named := WithNamedHosts(WithClient(t.Context(), client), []string{"gpu", "secret", "alice", "alice/gpu"})
	assert.True(t, may(named, &Endpoint{Name: "gpu"}))
	assert.False(t, may(named, &Endpoint{Name: "spare"}), "not named")
	assert.False(t, may(named, &Endpoint{Name: "secret"}), "named, but not in the keychain")
	assert.False(t, may(named, &Endpoint{Name: "GPU"}))
	assert.False(t, may(named, &Endpoint{Name: "alice", Peer: true}), "a peer is not a host")
	assert.False(t, may(named, &Endpoint{Name: "alice/gpu", Peer: true}))
	assert.False(t, may(WithNamedHosts(t.Context(), []string{"gpu"}), &Endpoint{Name: "spare"}), "without client keys, too")
	assert.False(t, may(WithNamedHosts(t.Context(), []string{}), &Endpoint{Name: "spare"}), "none is not any")
	assert.True(t, may(WithClient(t.Context(), client), &Endpoint{Name: "alice", Peer: true}))
}
