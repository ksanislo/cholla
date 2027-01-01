package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHistoryPlace(t *testing.T) {
	type place struct {
		folder      string
		chosen, off bool
	}
	for name, tt := range map[string]struct {
		setting, file, state string
		want                 place
	}{
		"beside the config file":         {file: "/etc/olla/a.local.yaml", want: place{folder: "/etc/olla/a.local-history"}},
		"another file in the same place": {file: "/etc/olla/b.yaml", want: place{folder: "/etc/olla/b-history"}},
		"a relative config file":         {file: "config.yaml", want: place{folder: "config-history"}},
		"given by systemd":               {file: "/etc/olla/a.yaml", state: "/var/lib/olla:/var/lib/x", want: place{folder: "/var/lib/olla/a-history", chosen: true}},
		"without a config file":          {state: "/var/lib/olla", want: place{folder: "/var/lib/olla/history", chosen: true}},
		"no clear place":                 {},
		"chosen":                         {setting: "/srv/h", file: "/etc/olla/a.yaml", state: "/var/lib/olla", want: place{folder: "/srv/h", chosen: true}},
		"chosen, beside the file":        {setting: "h", file: "/etc/olla/a.yaml", want: place{folder: "/etc/olla/h", chosen: true}},
		"off":                            {setting: "off", file: "/etc/olla/a.yaml", state: "/var/lib/olla", want: place{off: true}},
		"off in other words":             {setting: "False", file: "/etc/olla/a.yaml", want: place{off: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(stateDirectory, tt.state)
			folder, chosen, off := (&Config{HistoryFolder: tt.setting, Filename: tt.file}).HistoryPlace()
			assert.Equal(t, tt.want, place{folder, chosen, off})
		})
	}
}

func TestHistoryFolder_InAFile(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "a.yaml")
	require.NoError(t, os.WriteFile(file, []byte("history_folder: off\n"), 0o600))
	cfg, err := Load(file)
	require.NoError(t, err)
	assert.Empty(t, cfg.UnknownKeys)
	_, _, off := cfg.HistoryPlace()
	assert.True(t, off, "a bare off is no boolean here")

	next, err := ParseLive([]byte("history_folder: /srv/h\n"), file)
	require.NoError(t, err)
	pending, err := cfg.NeedsRestart(next)
	require.NoError(t, err)
	assert.Equal(t, []string{"history_folder"}, pending)
}
