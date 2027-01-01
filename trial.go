package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/trial"
)

const trialUsage = "address | history | answer | loaded AT | peers | all STAGED [LIVE] | log STAGED LIVE"

var errTrialFailed = errors.New("the trial has found faults, see BAD above")

// ownAddress is where the instance that runs with cfg can be reached from this machine. An
// address for "everywhere", such as 0.0.0.0, reaches it too when it is dialled.
func ownAddress(cfg *config.Config) string {
	return "http://" + net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
}

// runTrial is what the deploy tool asks the program for, since only the program knows its
// settings.
func runTrial(what, file string, args []string) error {
	cfg, err := config.Load(file)
	if err != nil {
		return err
	}
	t := &trial.Trial{Config: cfg, Out: os.Stdout, Stage: ownAddress(cfg)}
	if t.Local, err = trial.ReadLocal(filepath.Join(filepath.Dir(file), "trial.yaml")); err != nil {
		return err
	}
	t.Prepare()
	faults := 0
	switch {
	case what == "address" && len(args) == 0:
		fmt.Println(t.Stage)
	case what == "history" && len(args) == 0:
		// Only a folder that the settings name. Any other is in the state folder of the service.
		if folder, chosen, off := cfg.HistoryPlace(); chosen && !off && filepath.IsAbs(folder) {
			fmt.Println(folder)
		}
	case what == "peers" && len(args) == 0:
		return t.Peers(context.Background())
	case what == "answer" && len(args) == 0:
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return t.One(ctx)
	case what == "loaded" && len(args) == 1:
		t.Stage = args[0]
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return t.Loaded(ctx)
	case what == "all" && (len(args) == 1 || len(args) == 2):
		if t.Stage = args[0]; len(args) == 2 {
			t.Live = args[1]
		}
		faults = t.Run(context.Background())
	case what == "log" && len(args) == 2:
		stage, openErr := os.Open(args[0])
		if openErr != nil {
			return openErr
		}
		defer stage.Close()
		live, openErr := os.Open(args[1])
		if openErr != nil {
			return openErr
		}
		defer live.Close()
		faults = t.NewWarnings(stage, live)
	default:
		return errors.New("--trial takes " + trialUsage)
	}
	if faults > 0 {
		return errTrialFailed
	}
	return nil
}
