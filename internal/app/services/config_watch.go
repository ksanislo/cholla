package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/thushan/olla/internal/app/handlers"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
)

const (
	configPollInterval = 2 * time.Second

	// configSettle is how long after a SIGHUP the files are read a second time. The one who
	// sent it says that they are complete, so this only has to outlast a slow rename.
	configSettle = 200 * time.Millisecond
)

// configWatch applies changes to the config file, and to the files that it reads keys from.
// Like the ranking file they are polled: that needs no more than permission to read, and it
// works however a file is replaced.
type configWatch struct {
	logger  logger.StyledLogger
	members *Members
	app     *handlers.Application
	// started is the configuration of the start, which all that needs a restart still has.
	started  *config.Config
	status   handlers.ConfigStatus
	file     string // with its path, which the status leaves out
	problem  string // as in the log
	secrets  []string
	previous fingerprint
	// done is what was last dealt with, applied or not.
	done fingerprint
}

// fingerprint stands for the content of all the files. It is a hash, so that no key stays in
// memory for this.
type fingerprint [sha256.Size]byte

func newConfigWatch(cfg *config.Config, members *Members, app *handlers.Application, log logger.StyledLogger) *configWatch {
	w := &configWatch{
		logger: log, members: members, app: app, started: cfg, secrets: cfg.SecretFiles(),
		file: cfg.Filename, status: handlers.ConfigStatus{File: filepath.Base(cfg.Filename), LoadedAt: time.Now()},
	}
	app.SetConfigStatus(w.status)
	return w
}

// run follows the files until ctx ends. What is in them at first is applied too, in case they
// have changed since the start read them: then nothing differs, and nothing happens.
func (w *configWatch) run(ctx context.Context) {
	hangup := make(chan os.Signal, 1)
	signal.Notify(hangup, syscall.SIGHUP)
	defer signal.Stop(hangup)
	ticker := time.NewTicker(configPollInterval)
	defer ticker.Stop()
	for {
		w.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-hangup:
			w.logger.Info("Reading the config again, as asked by SIGHUP", "file", w.file)
			// Forgotten, so that what is wrong is logged again even if it is the same.
			w.previous, w.done, w.problem = fingerprint{}, fingerprint{}, ""
			w.poll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(configSettle):
			}
		}
	}
}

func (w *configWatch) poll(ctx context.Context) {
	data, now, err := w.read()
	stable := now == w.previous
	w.previous = now
	// Seen twice, so that a file is not read while it is being written or replaced.
	if !stable || now == w.done {
		return
	}
	if err == nil {
		var again bool
		if again, err = w.apply(ctx, data, now); again {
			_, w.previous, _ = w.read() // perhaps of other files now
			return
		}
	}
	w.done = now
	w.report(err)
}

// read returns the config file and the fingerprint of all the files. A file that cannot be
// read has one too, so that this is noticed and reported like any other state of it.
func (w *configWatch) read() (data []byte, now fingerprint, err error) {
	hash := sha256.New()
	add := func(name string) ([]byte, error) {
		content, readErr := os.ReadFile(name)
		if readErr != nil {
			fmt.Fprintf(hash, "%q: %v\n", name, readErr)
			return nil, readErr
		}
		fmt.Fprintf(hash, "%q: %d\n", name, len(content))
		_, _ = hash.Write(content) // never fails
		return content, nil
	}
	if data, err = add(w.file); err != nil {
		err = fmt.Errorf("cannot read the config file: %w", err)
	}
	for _, name := range w.secrets {
		_, _ = add(name) // whether it matters shows when it is used
	}
	if name := w.started.RankingPath(); name != "" {
		// A client may only be valid once the ranking has the task that it names.
		_, _ = add(name)
	}
	return data, fingerprint(hash.Sum(nil)), err
}

// apply checks the file as at the start and puts its clients and endpoints in force. again is
// set when it has to be looked at once more, because it names other files than before or
// something was changed in the meantime.
func (w *configWatch) apply(ctx context.Context, data []byte, seen fingerprint) (again bool, err error) {
	if len(bytes.TrimSpace(data)) == 0 {
		// Valid YAML that means the defaults, but nobody wants those by emptying the file.
		return false, errors.New("the config file is empty")
	}
	next, err := config.ParseLive(data, w.file)
	if err != nil {
		return false, err
	}
	if files := next.SecretFiles(); !slices.Equal(files, w.secrets) {
		w.secrets = files
		return true, nil
	}
	if err = next.ValidateModelAliases(); err != nil {
		return false, err
	}
	pending, err := w.started.NeedsRestart(next)
	if err != nil {
		return false, err
	}
	changed := false
	err = w.members.Apply(ctx, func(config.Members) (config.Members, error) {
		// The keys are read from their files once more by the check that follows. This is as
		// late as it can be found out that one of them is being changed.
		if _, now, _ := w.read(); now != seen {
			changed = true
			return config.Members{}, errChangedMeanwhile
		}
		return next.Members(), nil
	})
	if changed {
		return true, nil
	}
	if err != nil {
		if len(pending) > 0 {
			err = fmt.Errorf("%w (these settings of the file need a restart before they count: %s)", err, strings.Join(pending, ", "))
		}
		return false, err
	}
	w.status.LoadedAt = time.Now()
	w.warnUnknownKeys(next)
	if len(pending) > 0 && !slices.Equal(pending, w.status.NeedsRestart) {
		w.logger.Warn("Some changes in the config file need a restart, the rest is in force", "file", w.file, "settings", strings.Join(pending, ", "))
	}
	w.status.NeedsRestart = pending
	return false, nil
}

var errChangedMeanwhile = errors.New("the files are being changed")

func (w *configWatch) warnUnknownKeys(next *config.Config) {
	for _, key := range next.UnknownKeys {
		if !slices.Contains(w.started.UnknownKeys, key) {
			w.logger.Warn("Unknown key in the config file is ignored", "file", w.file, "key", key.String())
		}
	}
}

func (w *configWatch) report(err error) {
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if problem != "" && problem != w.problem {
		w.logger.Error("Config file cannot be used, everything stays as it was", "file", w.file, "error", problem)
	}
	w.problem = problem
	paths := append(slices.Clone(w.secrets), w.file, w.started.RankingPath(), w.started.Dashboard.ViewerKeyFile)
	w.status.Error = handlers.WithoutDirectories(problem, paths...)
	w.app.SetConfigStatus(w.status)
}
