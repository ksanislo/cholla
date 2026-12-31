package discovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	maxHoldBytes = 16 << 10
	maxHoldNote  = 120
	holdSuffix   = ".json"
)

// holdFinder returns the function that looks for the endpoint's holds, or nil without any
// hold_files.
func holdFinder(paths []string) func() []domain.Hold {
	if len(paths) == 0 {
		return nil
	}
	return func() []domain.Hold {
		now := time.Now()
		holds := make([]domain.Hold, 0, len(paths))
		for _, path := range paths {
			holds = append(holds, holdsAt(path, now)...)
		}
		return holds
	}
}

// holdsAt returns the holds at path: the file itself if there is one, or for a directory
// the hold files in it. Only "there is nothing at this path" means not held. A path that
// cannot be read may well be a hold, and a request sent to a held host does harm that a
// request sent elsewhere does not.
func holdsAt(path string, now time.Time) []domain.Hold {
	// Lstat, so that a link to something missing is still a file that exists.
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		if target, statErr := os.Stat(path); statErr == nil {
			info = target
		}
	}
	switch {
	case err != nil:
		return []domain.Hold{{Path: path, Note: "cannot be read"}}
	case info.IsDir():
		return holdsIn(path, now)
	default:
		return []domain.Hold{{Path: path, Since: info.ModTime(), Note: holdNote(readHold(path, info))}}
	}
}

// holdsIn reads a directory with one JSON file per hold. Each may name the time it ends,
// in which case it is over by then, and the process that took it, whose end ends it too.
// Holds are reported under the directory, because a file may be named after its token.
func holdsIn(dir string, now time.Time) []domain.Hold {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []domain.Hold{{Path: dir, Note: "cannot be read"}}
	}
	var holds []domain.Hold
	for _, entry := range entries {
		name := entry.Name()
		// A leading dot marks a file still being written.
		if !strings.HasSuffix(name, holdSuffix) || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dir, name)
		info, statErr := os.Stat(path)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue // released since the listing
		}
		if statErr != nil {
			holds = append(holds, domain.Hold{Path: dir, Note: "cannot be read"})
			continue
		}
		text := readHold(path, info)
		var hold struct {
			Until time.Time `json:"until"`
		}
		if json.Unmarshal(text, &hold) == nil && !hold.Until.IsZero() && !now.Before(hold.Until) {
			continue
		}
		if holderIsGone(text) {
			continue
		}
		holds = append(holds, domain.Hold{Path: dir, Since: info.ModTime(), Note: holdNote(text)})
	}
	return holds
}

// holder is the process that a hold belongs to, if it names one.
type holder struct {
	Host string `json:"host"`
	// PIDStart is the process's start time as the kernel counts it. A process ID alone may
	// have gone to another process since.
	PIDStart json.RawMessage `json:"pid_start"`
	PID      int             `json:"pid"`
}

// holderIsGone reports whether a hold was left behind by a process that ended without
// releasing it. Only a clear answer counts: a hold without a process, from another machine
// or whose process cannot be looked at stays in force.
func holderIsGone(text []byte) bool {
	var h holder
	if json.Unmarshal(text, &h) != nil || h.PID <= 0 {
		return false
	}
	if here, err := os.Hostname(); err != nil || h.Host != here || !seesAllProcesses() {
		return false
	}
	return processIsGone(h.PID, strings.Trim(string(h.PIDStart), `"`))
}

// initialPIDNamespace is a constant of the Linux kernel.
const initialPIDNamespace = "pid:[4026531836]"

// seesAllProcesses is false in a container, which has process IDs of its own, and where the
// system hides other users' processes. A living process looks gone there.
func seesAllProcesses() bool {
	namespace, err := os.Readlink("/proc/self/ns/pid")
	if err != nil || namespace != initialPIDNamespace {
		return false
	}
	_, err = os.Stat("/proc/1/stat")
	return err == nil
}

// processIsGone looks in /proc. started is the start time to expect, or empty or "null" if
// it is not known.
func processIsGone(pid int, started string) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	// The name in brackets may contain anything, so count from the end of it.
	text := string(stat)
	fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	if len(fields) < 20 {
		return false
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return true
	}
	return started != "" && started != "null" && fields[19] != started
}

// readHold returns the start of a hold file, or nothing if it has no readable text. Only
// regular files are opened, because opening a pipe would wait for a writer.
func readHold(path string, info fs.FileInfo) []byte {
	if !info.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	text, err := io.ReadAll(io.LimitReader(f, maxHoldBytes))
	if err != nil {
		return nil
	}
	return text
}

// holdNote says in a few words what a hold file says about itself. Of a JSON hold only
// known fields are shown: it may also carry the token that lets its owner past it.
func holdNote(text []byte) string {
	first, _, _ := strings.Cut(strings.TrimSpace(string(text)), "\n")
	if strings.HasPrefix(first, "{") {
		var hold struct {
			Who    string `json:"who"`
			Reason string `json:"reason"`
			Until  string `json:"until"`
		}
		if json.Unmarshal(text, &hold) != nil {
			return ""
		}
		first = hold.Who
		if hold.Reason != "" {
			first = strings.TrimPrefix(first+": "+hold.Reason, ": ")
		}
		if hold.Until != "" {
			first = strings.TrimSpace(first + " (until " + hold.Until + ")")
		}
	}
	return cleanNote(first)
}

// cleanNote makes text from outside fit for a log line or a page.
func cleanNote(text string) string {
	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, " "))
	if runes := []rune(text); len(runes) > maxHoldNote {
		text = string(runes[:maxHoldNote]) + "..."
	}
	return strings.TrimSpace(text)
}

// holdPathWarnings describes hold_files that look as if they could never be seen.
func holdPathWarnings(paths []string) []string {
	var warnings []string
	privateTmp := hasPrivateTmp()
	for _, path := range paths {
		if dir := filepath.Dir(path); !isDir(dir) {
			warnings = append(warnings, fmt.Sprintf("the directory of hold file %s does not exist, so it cannot take effect until it does", path))
		}
		for _, tmp := range []string{"/tmp/", "/var/tmp/"} {
			if privateTmp && strings.HasPrefix(path, tmp) {
				warnings = append(warnings, fmt.Sprintf("hold file %s is not visible: systemd gives this service its own %s, set PrivateTmp=no", path, strings.TrimSuffix(tmp, "/")))
			}
		}
	}
	return warnings
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// hasPrivateTmp reports whether systemd runs this process with PrivateTmp, which mounts a
// directory of its own over /tmp and /var/tmp.
func hasPrivateTmp() bool {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	return mountsPrivateTmp(string(mounts))
}

func mountsPrivateTmp(mountinfo string) bool {
	for line := range strings.Lines(mountinfo) {
		// ID, parent, device, root within the file system, mount point, ...
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[4] != "/tmp" {
			continue
		}
		if strings.Contains(fields[3], "systemd-private-") || strings.Contains(line, "systemd-private") {
			return true
		}
	}
	return false
}

// validateAvailability checks the settings that decide when an endpoint may be used.
func validateAvailability(cfg *config.EndpointConfig) error {
	for _, path := range cfg.HoldFiles {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("hold_files must be absolute paths, got %q", path)
		}
	}
	switch cfg.LoadedModelsFormat {
	case "", domain.LoadedModelsLlamaSwap, domain.LoadedModelsSaguaro:
	default:
		return fmt.Errorf("unknown loaded_models_format %q, use %q or %q",
			cfg.LoadedModelsFormat, domain.LoadedModelsLlamaSwap, domain.LoadedModelsSaguaro)
	}
	if err := validateModelSlots(cfg); err != nil {
		return err
	}
	if cfg.OfflineAfter < 0 {
		return fmt.Errorf("offline_after must be non-negative, got %d", cfg.OfflineAfter)
	}
	if cfg.IdleUnload < 0 {
		return fmt.Errorf("idle_unload must be non-negative, got %v", cfg.IdleUnload)
	}
	if limit := cfg.PauseWhenVRAMOtherGB; limit < 0 || limit > 1<<20 {
		return fmt.Errorf("pause_when_vram_other_gb must be a size in GiB, got %v", limit)
	}
	if cfg.PauseWhenVRAMOtherGB > 0 && (cfg.Peer || cfg.LoadedModelsFormat != domain.LoadedModelsSaguaro) {
		return errors.New("pause_when_vram_other_gb needs a Saguaro, nothing else reports the memory of its cards")
	}
	if cfg.Peer {
		if cfg.OnlyWhenLoaded || cfg.LoadedModelsFormat != "" || cfg.SlotsURL != "" {
			return errors.New("only_when_loaded, loaded_models_format and slots_url do not apply to a peer, set them on its own endpoints")
		}
		return nil
	}
	if cfg.OnlyWhenLoaded && cfg.LoadedModelsURL == "" {
		return errors.New("only_when_loaded needs loaded_models_url, or nothing would ever count as loaded")
	}
	if cfg.IdleUnload > 0 && !cfg.OnlyWhenLoaded {
		return errors.New("idle_unload only matters together with only_when_loaded")
	}
	return nil
}

// applySaguaroDefaults fills in where Saguaro reports its state. A loaded_models_url set by
// the operator means something else is in front, such as llama-swap, which answers those
// paths itself or not at all.
func applySaguaroDefaults(cfg *config.EndpointConfig) {
	if cfg.Type == domain.ProfileSaguaro && !cfg.Peer && cfg.LoadedModelsURL == "" &&
		(cfg.LoadedModelsFormat == "" || cfg.LoadedModelsFormat == domain.LoadedModelsSaguaro) {
		cfg.LoadedModelsURL = "/health"
		cfg.LoadedModelsFormat = domain.LoadedModelsSaguaro
	}
	if cfg.LoadedModelsFormat == domain.LoadedModelsSaguaro && cfg.SlotsURL == "" {
		cfg.SlotsURL = "/slots"
	}
}

// pauseSettings puts the settings that make up an endpoint's Availability in one text, to
// compare them.
func pauseSettings(cfg *config.EndpointConfig) string {
	return fmt.Sprintf("%q %t %v", cfg.HoldFiles, cfg.OnlyWhenLoaded, cfg.IdleUnload)
}
