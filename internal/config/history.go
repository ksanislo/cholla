package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// stateDirectory is set by systemd for a unit with StateDirectory=, and by our container image.
const stateDirectory = "STATE_DIRECTORY"

// HistoryPlace is the folder for the history of requests, or "" for none. chosen is set if
// somebody has asked for that folder, and off if somebody wants none.
//
// Without a setting the folder has the name of the config file in it, so that two Ollas on one
// machine do not get the same one.
func (c *Config) HistoryPlace() (folder string, chosen, off bool) {
	folder = strings.TrimSpace(c.HistoryFolder)
	switch {
	case slices.Contains([]string{"off", "false", "no"}, strings.ToLower(folder)):
		return "", false, true
	case filepath.IsAbs(folder) || folder != "" && c.Filename == "":
		return folder, true, false
	case folder != "":
		return filepath.Join(filepath.Dir(c.Filename), folder), true, false
	}
	name := "history"
	if c.Filename != "" {
		file := filepath.Base(c.Filename)
		name = strings.TrimSuffix(file, filepath.Ext(file)) + "-history"
	}
	// There may be several, separated like a PATH.
	if given := filepath.SplitList(os.Getenv(stateDirectory)); len(given) > 0 && filepath.IsAbs(given[0]) {
		return filepath.Join(given[0], name), true, false
	}
	if c.Filename == "" {
		return "", false, false
	}
	return filepath.Join(filepath.Dir(c.Filename), name), false, false
}
