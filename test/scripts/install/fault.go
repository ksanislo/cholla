//go:build ignore

// This file is added to the program by test-install.sh, so that a release can pass its test and
// then fail as the live one. The linker sets fault.
package main

import (
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var fault string

// rewrite runs the program with a changed copy of the config.
func rewrite(change func(text string) string) {
	text, _ := os.ReadFile(os.Args[2])
	here, _ := os.Getwd()
	changed := strings.NewReplacer(`model_ranking_file: "`, `model_ranking_file: "`+here+"/settings/").Replace(change(string(text)))
	os.Args[2] = filepath.Join(os.Getenv("STATE_DIRECTORY"), "changed.yaml")
	_ = os.WriteFile(os.Args[2], []byte(changed), 0o600)
}

func init() {
	if len(os.Args) == 3 && os.Getenv("STATE_DIRECTORY") != "" {
		switch fault {
		case "rank": // it gives the client less than the settings say, beside the live one too
			rewrite(func(text string) string {
				return strings.Replace(text, "{name: agents,", "{name: agents, max_rank: 5,", 1)
			})
		case "later": // it has worked once, and then something on the machine changes
			if _, err := os.Stat("/var/tmp/breaks"); err == nil {
				os.Exit(3)
			}
		}
	}
	// Beside the live one, deploy.sh gives the address by the environment. Live it does not.
	if len(os.Args) != 3 || os.Getenv("OLLA_SERVER_PORT") != "" {
		return
	}
	switch fault {
	case "crash":
		os.Exit(3)
	case "hang":
		time.Sleep(time.Hour)
	case "die": // after it was healthy once
		time.AfterFunc(700*time.Millisecond, func() { os.Exit(3) })
	case "mute": // healthy, but all its hosts are gone
		rewrite(strings.NewReplacer(":19001", ":9", ":19002", ":9").Replace)
	case "nostop":
		go func() {
			for range time.Tick(time.Millisecond) {
				signal.Ignore(syscall.SIGTERM)
			}
		}()
	}
}
