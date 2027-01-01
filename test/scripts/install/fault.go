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

func init() {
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
		here, _ := os.Getwd()
		text, _ := os.ReadFile(os.Args[2])
		changed := strings.NewReplacer(":19001", ":9", ":19002", ":9", `model_ranking_file: "`, `model_ranking_file: "`+here+"/settings/").Replace(string(text))
		os.Args[2] = filepath.Join(os.Getenv("STATE_DIRECTORY"), "mute.yaml")
		_ = os.WriteFile(os.Args[2], []byte(changed), 0o600)
	case "nostop":
		go func() {
			for range time.Tick(time.Millisecond) {
				signal.Ignore(syscall.SIGTERM)
			}
		}()
	}
}
