package discovery

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
)

func write(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHoldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.hold")
	find := holdFinder([]string{path})
	if got := find(); len(got) != 0 {
		t.Fatalf("no file is no hold: %v", got)
	}
	write(t, path, "busy\x1b[2J\x00 until ten\nsecret second line")
	old := time.Now().Add(-90 * 24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	got := find()
	if len(got) != 1 || got[0].Note != "busy [2J  until ten" || !got[0].Since.Equal(old.Truncate(0)) && time.Since(got[0].Since) < time.Hour {
		t.Errorf("a hold never ends by age: %+v", got)
	}
	if long := holdNote([]byte(strings.Repeat("ä", 500))); len([]rune(long)) != maxHoldNote+3 {
		t.Errorf("note of %d runes", len([]rune(long)))
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if len(holdFinder([]string{link})()) != 1 {
		t.Error("a dangling link exists, so it holds")
	}
	if holdFinder(nil) != nil {
		t.Error("nothing to look for")
	}
}

func TestHoldUnreadableIsHeld(t *testing.T) {
	dir := t.TempDir()
	// A path below a file fails with ENOTDIR, which works as root too.
	if len(holdFinder([]string{filepath.Join(write(t, filepath.Join(dir, "f"), ""), "x")})()) != 1 {
		t.Error("only a missing file is no hold")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{locked, filepath.Join(locked, "a.hold")} {
		if got := holdFinder([]string{path})(); len(got) != 1 || got[0].Note != "cannot be read" {
			t.Errorf("%s: %+v", path, got)
		}
	}
}

func TestHoldDirectory(t *testing.T) {
	dir := t.TempDir()
	find := holdFinder([]string{dir})
	write(t, filepath.Join(dir, ".new.json"), "{}")
	write(t, filepath.Join(dir, "README"), "not a hold")
	write(t, filepath.Join(dir, "over.json"), `{"who":"a","until":"2020-01-01T00:00:00+00:00"}`)
	if got := find(); len(got) != 0 {
		t.Fatalf("not held: %+v", got)
	}
	write(t, filepath.Join(dir, "t0k3n.json"), `{"who":"job","reason":"tuning","until":"2099-01-01T00:00:00Z","token":"t0k3n","pid":1}`)
	if got := find(); len(got) != 1 || got[0].Path != dir || got[0].Note != "job: tuning (until 2099-01-01T00:00:00Z)" {
		t.Errorf("got %+v", got)
	}
	for _, text := range []string{"", "{", `{"who":"x"}`, `{"until":"soon"}`, `{"until":12}`} {
		write(t, filepath.Join(dir, "t0k3n.json"), text)
		if got := find(); len(got) != 1 || strings.Contains(got[0].Note, "{") {
			t.Errorf("%q must hold: %+v", text, got)
		}
	}
}

func TestMountsPrivateTmp(t *testing.T) {
	private := "36 28 8:1 /tmp/systemd-private-0a1b-olla.service-x/tmp /tmp rw,nosuid - ext4 /dev/sda1 rw\n"
	if !mountsPrivateTmp("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n" + private) {
		t.Error("not recognised")
	}
	if mountsPrivateTmp("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n40 22 0:35 / /tmp rw - tmpfs tmpfs rw\n") {
		t.Error("an ordinary /tmp is not private")
	}
	if got := holdPathWarnings([]string{filepath.Join(t.TempDir(), "missing", "x")}); len(got) != 1 {
		t.Errorf("got %v", got)
	}
}

func TestValidateAvailability(t *testing.T) {
	for want, cfg := range map[string]config.EndpointConfig{
		"absolute":             {HoldFiles: []string{"a.hold"}},
		"loaded_models_format": {LoadedModelsFormat: "x"},
		"offline_after":        {OfflineAfter: -1},
		"idle_unload must":     {IdleUnload: -1},
		"needs loaded":         {OnlyWhenLoaded: true},
		"only matters":         {IdleUnload: time.Minute, LoadedModelsURL: "/running"},
		"peer":                 {Peer: true, OnlyWhenLoaded: true},
	} {
		if err := validateAvailability(&cfg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	direct, swapped := config.EndpointConfig{Type: "saguaro"}, config.EndpointConfig{Type: "saguaro", LoadedModelsURL: "/running"}
	applySaguaroDefaults(&direct)
	applySaguaroDefaults(&swapped)
	if direct.LoadedModelsURL != "/health" || direct.LoadedModelsFormat != "saguaro" || direct.SlotsURL != "/slots" {
		t.Errorf("direct: %+v", direct)
	}
	if swapped.LoadedModelsFormat != "" || swapped.SlotsURL != "" {
		t.Errorf("behind llama-swap: %+v", swapped)
	}
}
