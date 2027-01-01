package handlers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBeingChanged(t *testing.T) {
	t.Setenv("RUNTIME_DIRECTORY", "")
	assert.False(t, beingChanged(), "without systemd nothing can say so")

	folder := t.TempDir()
	t.Setenv("RUNTIME_DIRECTORY", folder)
	assert.False(t, beingChanged())
	require.NoError(t, os.WriteFile(filepath.Join(folder, "changing"), nil, 0o600))
	assert.True(t, beingChanged())
}
