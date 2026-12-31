package version

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scratchRepo is a git repository of its own with a copy of the given scripts, so that no
// test depends on, or touches, the tags of the checkout it runs in.
type scratchRepo struct {
	t   *testing.T
	dir string
}

func newScratchRepo(t *testing.T, scripts ...string) *scratchRepo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	r := &scratchRepo{t: t, dir: t.TempDir()}
	for _, script := range scripts {
		text, err := os.ReadFile(filepath.Join("..", "..", "scripts", script))
		require.NoError(t, err)
		r.write("scripts/"+script, string(text))
	}
	return r
}

func (r *scratchRepo) write(name, text string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(r.t, os.WriteFile(path, []byte(text), 0o600))
}

// run returns what the command printed, on both outputs.
func (r *scratchRepo) run(name string, args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), name, args...)
	cmd.Dir = r.dir
	for _, entry := range os.Environ() {
		// A git hook sets these, and make its own, which would lead back to the real checkout.
		if !strings.HasPrefix(entry, "GIT_") && !strings.HasPrefix(entry, "MAKE") && !strings.HasPrefix(entry, "MFLAGS") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env,
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_CEILING_DIRECTORIES="+filepath.Dir(r.dir),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (r *scratchRepo) git(args ...string) string {
	r.t.Helper()
	out, err := r.run("git", args...)
	require.NoError(r.t, err, "git %v: %s", args, out)
	return out
}

func (r *scratchRepo) commit(message string) {
	r.t.Helper()
	r.git("add", ".")
	r.git("commit", "-q", "--allow-empty", "-m", message)
}

func (r *scratchRepo) version() string {
	r.t.Helper()
	out, err := r.run("sh", "scripts/version.sh")
	require.NoError(r.t, err, out)
	return out
}

func TestVersionScript(t *testing.T) {
	t.Parallel()
	r := newScratchRepo(t, "version.sh")
	assert.Equal(t, "0.0.0-dev", r.version(), "outside of git")

	r.git("init", "-q")
	r.write("file", "one")
	r.commit("first")
	head := func() string { return r.git("rev-parse", "--short", "HEAD") }
	r.git("tag", "v0.2.0")
	assert.Equal(t, "0.0.0-dev+"+head(), r.version(), "a tag of Olla's does not count")
	r.write("file", "two")
	assert.Equal(t, "0.0.0-dev+"+head()+"-dirty", r.version())

	r.commit("second")
	r.git("tag", "-a", "cholla-v0.9.0", "-m", "0.9.0")
	assert.Equal(t, "0.9.0", r.version())
	r.write("file", "three")
	assert.Equal(t, "0.9.0-dirty", r.version())

	r.commit("third")
	r.git("tag", "v0.3.0")
	r.commit("fourth")
	assert.Equal(t, "0.9.0+2.g"+head(), r.version(), "Olla's tag is nearer")
	r.write("file", "four")
	assert.Equal(t, "0.9.0+2.g"+head()+"-dirty", r.version())

	r.commit("fifth")
	r.git("tag", "cholla-v1.0.0-rc.1") // lightweight
	assert.Equal(t, "1.0.0-rc.1", r.version())
	r.commit("sixth")
	assert.Equal(t, "1.0.0-rc.1+1.g"+head(), r.version())
}
