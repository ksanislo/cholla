package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Split because the linter corrects the spelling.
const swapped = "cle" + "ints"

func TestLooksLikeClients(t *testing.T) {
	for _, name := range []string{"client", "Clients", "CLIENTS", swapped, "clints", "clientss", "cliemts", "lcients", "clietns", "xclients", "server.clients"} {
		assert.True(t, looksLikeClients(name), name)
	}
	for _, name := range []string{"", "c", "client_ip", "agents", "cli", "cients_x", "server.client", "clients_dir", "aliases", "events"} {
		assert.False(t, looksLikeClients(name), name)
	}
}

func TestLoad_ClientsFailClosed(t *testing.T) {
	for yaml, want := range map[string]string{
		swapped + ": []":                             swapped + " (line 1)",
		"clients:\n  - name: a\n    max_rnk: 3":      "clients[0].max_rnk",
		"clients:\n  - keychain:\n      h: {kee: x}": "clients[0].keychain.h.kee",
		"server:\n  require_clients: true":           "require_clients",
		"serverr: {}":                                "",
	} {
		file := filepath.Join(t.TempDir(), "olla.yaml")
		require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
		_, err := Load(file)
		if want == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, want)
		}
	}
}

func TestLoad_UnreadableDefaultFileIsFatal(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("OLLA_CONFIG_FILE", "")
	_, err := Load()
	require.NoError(t, err, "no file at all is fine")

	// A directory cannot be read as a file, whoever runs the test.
	require.NoError(t, os.MkdirAll("config/config.local.yaml", 0o755))
	require.NoError(t, os.WriteFile("config.yaml", nil, 0o600))
	_, err = Load()
	require.ErrorContains(t, err, "config.local.yaml")
}
