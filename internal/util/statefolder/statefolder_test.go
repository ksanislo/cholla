package statefolder

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLock(t *testing.T) {
	t.Parallel()
	folder := filepath.Join(t.TempDir(), "state")
	ours, others := New(folder), New(folder)
	require.NoError(t, ours.Hold("a"))
	require.NoError(t, ours.Hold("b"))
	require.ErrorIs(t, others.Hold("a"), ErrInUse)
	ours.Release("a")
	require.ErrorIs(t, others.Hold("a"), ErrInUse, "b still holds it")
	ours.Release("b")
	require.NoError(t, others.Hold("a"))
	require.ErrorIs(t, ours.Hold("a"), ErrInUse)
	others.Release("a")
	others.Release("a")

	if runtime.GOOS == "windows" {
		return // nobody can remove the folder there
	}
	require.NoError(t, ours.Hold("a"))
	require.NoError(t, os.RemoveAll(folder))
	require.NoError(t, others.Hold("a"), "a new folder has a new lock")
	assert.ErrorIs(t, ours.Hold("a"), ErrInUse, "the old lock is worth nothing")
}
