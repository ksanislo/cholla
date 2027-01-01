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

	// Whoever builds must not run what somebody has put into the name of a tag.
	for _, tag := range []string{"cholla-v9;id", "cholla-v9$(id)", "cholla-v9`id`", "cholla-v9'x", "cholla-v9+x", "cholla-v9\u00e9"} {
		r.git("tag", tag)
		assert.Equal(t, "1.0.0-rc.1+1.g"+head(), r.version(), tag)
	}
	r.git("tag", "cholla-v1.0.0-rc.2")
	assert.Equal(t, "1.0.0-rc.2", r.version(), "next to such tags")

	// Several tags on one commit, in an order that is not that of the versions.
	r.commit("seventh")
	for _, step := range []struct{ tag, want string }{
		{"cholla-v1.1.0-beta.10", "1.1.0-beta.10"}, {"cholla-v1.1.0-beta.2", "1.1.0-beta.10"},
		{"cholla-v1.1.0-rc.1", "1.1.0-rc.1"}, {"cholla-v1.1.0", "1.1.0"}, {"cholla-v1.1.0-rc.2", "1.1.0"},
	} {
		r.git("tag", "-a", step.tag, "-m", "x")
		assert.Equal(t, step.want, r.version(), "with %s too", step.tag)
	}
	r.write("file", "five")
	assert.Equal(t, "1.1.0-dirty", r.version())
	r.commit("eighth")
	assert.Equal(t, "1.1.0+1.g"+head(), r.version())
}

func TestReleaseScript(t *testing.T) {
	t.Parallel()
	r := newScratchRepo(t, "release-cholla.sh")
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("needs make")
	}
	r.git("init", "-q")
	// It stands in for the real one, whose checks and builds take minutes.
	r.write("makefile", `ready ci-web:
	@echo gate $@ >> dist/log; if [ -f spoil ]; then echo changed >> readme.md; fi
build-platform:
	@echo "$(VERSION) $(GOOS)/$(GOARCH) $(USER)" > "$(OUT)"
`)
	r.write(".gitignore", "dist/\nspoil\n*.local.yaml\n")
	for _, name := range []string{"LICENSE", "readme.md", "config.yaml", "config/models.yaml", "config/config.local.yaml", "packaging/cholla.service", "dist/log"} {
		r.write(name, "")
	}
	r.write("packaging/deploy.sh", "the tool")
	r.write("CHANGELOG.md", "# Changelog\n\n## Unreleased\n\n- not yet\n\n## 0.9.1 - 2026-12-31\n\n- a fix\n\n## 0.9.2\n\n## 0.9.0\n\n- the first\n")
	r.commit("first")
	r.git("tag", "cholla-v0.9.0")

	refused := func(version, why string) {
		t.Helper()
		out, err := r.run("bash", "scripts/release-cholla.sh", version)
		require.Error(t, err, out)
		assert.Contains(t, out, why)
		assert.NotContains(t, out, "git push")
	}
	refused("", "MAJOR.MINOR.PATCH")
	refused("v0.9.1", "MAJOR.MINOR.PATCH")
	refused("0.9", "MAJOR.MINOR.PATCH")
	for _, version := range []string{"0.9.1-rc..1", "0.9.1-rc.", "0.9.1-rc1", "0.9.1-beta.01", "0.9.1-beta.0", "0.9.1-alpha.1", "0.9.1+5.gabc", "0.9.1-dirty"} {
		refused(version, "MAJOR.MINOR.PATCH")
	}
	refused("0.9.0", "exists already")
	refused("0.9.2-beta.1", "no entry")
	refused("0.9.10-rc.1", "no entry")
	refused("0.9.1", "has not been a release candidate")
	r.git("tag", "cholla-v0.9.1-beta.3")
	refused("0.9.1", "has not been a release candidate")
	refused("0.9.1-beta.2", "cholla-v0.9.1-beta.3 exists already and comes after")
	r.git("tag", "cholla-v0.9.1-rc.2")
	refused("0.9.1-beta.4", "cholla-v0.9.1-rc.2 exists already and comes after")
	refused("0.9.1-rc.1", "cholla-v0.9.1-rc.2 exists already and comes after")
	r.write("stray", "")
	refused("0.9.1", "has changes")
	require.NoError(t, os.Remove(filepath.Join(r.dir, "stray")))
	log, err := os.ReadFile(filepath.Join(r.dir, "dist", "log"))
	require.NoError(t, err)
	assert.Empty(t, log, "refused before the gate")
	r.write("spoil", "")
	refused("0.9.1", "checks changed files")
	require.NoError(t, os.Remove(filepath.Join(r.dir, "spoil")))
	r.git("checkout", "-q", "readme.md")

	candidate := "dist/cholla-0.9.1-rc.1-linux-amd64.tar.gz"
	r.write(candidate, "of another version")
	r.write("dist/cholla-0.9.1-checksums.txt", "of an earlier try")
	out, err := r.run("bash", "scripts/release-cholla.sh", "0.9.1")
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(r.dir, candidate))
	assert.NotContains(t, out, "rc.1")
	_, upload, _ := strings.Cut(out, "gh release create")
	assert.Contains(t, upload, "--notes-file dist/cholla-0.9.1-notes.md dist/cholla-0.9.1-linux-amd64.tar.gz dist/cholla-0.9.1-linux-arm64.tar.gz dist/cholla-0.9.1-darwin-arm64.tar.gz dist/deploy.sh dist/cholla-0.9.1-checksums.txt")
	assert.NotContains(t, upload, "*", "a pattern may match another version's files")
	assert.Contains(t, out, "git tag -a cholla-v0.9.1 -m \"Cholla 0.9.1\" "+r.git("rev-parse", "HEAD"))
	assert.Equal(t, "cholla-v0.9.0\ncholla-v0.9.1-beta.3\ncholla-v0.9.1-rc.2", r.git("tag"), "it only says how to tag")
	assert.Contains(t, upload, "--latest")
	assert.Empty(t, r.git("status", "--porcelain"))
	notes, err := os.ReadFile(filepath.Join(r.dir, "dist", "cholla-0.9.1-notes.md"))
	require.NoError(t, err)
	assert.Equal(t, "- a fix", strings.TrimSpace(string(notes)))
	sums, err := os.ReadFile(filepath.Join(r.dir, "dist", "cholla-0.9.1-checksums.txt"))
	require.NoError(t, err)
	for _, platform := range []string{"linux-amd64", "linux-arm64", "darwin-arm64"} {
		name := "cholla-0.9.1-" + platform
		assert.Contains(t, string(sums), name+".tar.gz")
		listed, err := r.run("tar", "-tzf", "dist/"+name+".tar.gz")
		require.NoError(t, err, listed)
		for _, file := range []string{"cholla", "deploy.sh", "cholla.service"} {
			assert.Contains(t, listed, name+"/"+file+"\n")
		}
		assert.Contains(t, listed, name+"/config/models.yaml")
		assert.NotContains(t, listed, "local.yaml", "somebody's own settings")
	}
	// A new machine fetches the tool by itself.
	assert.Contains(t, string(sums), "  deploy.sh\n")
	tool, err := os.ReadFile(filepath.Join(r.dir, "dist", "deploy.sh"))
	require.NoError(t, err)
	assert.Equal(t, "the tool", string(tool))
	binary, err := r.run("tar", "-xzOf", "dist/cholla-0.9.1-darwin-arm64.tar.gz", "cholla-0.9.1-darwin-arm64/cholla")
	require.NoError(t, err)
	assert.Equal(t, "0.9.1 darwin/arm64 release", binary)

	// Betas and candidates have the changelog of the release that they lead to.
	r.write("CHANGELOG.md", "# Changelog\n\n## 0.10.0 - unreleased\n\n- a feature\n\n## 0.9.1\n\n- a fix\n")
	r.commit("second")
	refused("0.9.1", "has not been a release candidate")
	refused("0.10.0-rc.1", "still says that 0.10.0 is unreleased")
	out, err = r.run("bash", "scripts/release-cholla.sh", "0.10.0-beta.1")
	require.NoError(t, err, out)
	_, upload, _ = strings.Cut(out, "gh release create")
	assert.Contains(t, upload, "cholla-v0.10.0-beta.1 --verify-tag --prerelease ")
	assert.Contains(t, upload, "dist/cholla-0.10.0-beta.1-linux-amd64.tar.gz")
	assert.NotContains(t, upload, "--latest")
	notes, err = os.ReadFile(filepath.Join(r.dir, "dist", "cholla-0.10.0-beta.1-notes.md"))
	require.NoError(t, err)
	assert.Equal(t, "This is a beta: more is to come before 0.10.0.\n\n- a feature\n", string(notes))

	r.write("CHANGELOG.md", "# Changelog\n\n## 0.10.0 - 2027-01-05\n\n- a feature\n")
	r.commit("third")
	out, err = r.run("bash", "scripts/release-cholla.sh", "0.10.0-rc.1")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "WARNING")
	r.git("tag", "cholla-v0.10.0-rc.1")
	r.write("CHANGELOG.md", "# Changelog\n\n## 0.10.0 - 2027-01-05\n\n- a feature\n- another feature\n")
	r.commit("fourth")
	out, err = r.run("bash", "scripts/release-cholla.sh", "0.10.0-rc.2")
	require.NoError(t, err, out)
	assert.Contains(t, out, "WARNING: new in the changelog since cholla-v0.10.0-rc.1")
	assert.Contains(t, out, "\n- another feature\n")
	r.git("tag", "cholla-v0.10.0-rc.2")
	out, err = r.run("bash", "scripts/release-cholla.sh", "0.10.0")
	require.NoError(t, err, out)
	r.git("checkout", "-q", "cholla-v0.10.0-rc.1")
	refused("0.10.0", "cholla-v0.10.0-rc.2 is a later candidate")
}
