package handlers

import (
	"context"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	rankingPollInterval = 2 * time.Second
	// rankingGrace is how long after the start a model may still be missing because its
	// host has not been asked yet.
	rankingGrace = 30 * time.Second
)

// RankingStatus is what is known about the model ranking file.
type RankingStatus struct {
	LoadedAt time.Time `json:"loaded_at"`
	// Tasks maps each task to the model it needs at least.
	Tasks map[string]string `json:"tasks,omitempty"`
	// TaskAliases lists the other names of each task that has some.
	TaskAliases map[string][]string `json:"task_aliases,omitempty"`
	// TaskContexts holds the context that a task asks for, in tokens, for those that do.
	TaskContexts map[string]int64 `json:"task_contexts,omitempty"`
	File         string           `json:"file"`
	// Error is why the file as it is now is not used. The last good one stays in force.
	Error string `json:"error,omitempty"`
	// Ranking lists the levels, best first.
	Ranking [][]string `json:"ranking"`
	// MissingModels are on no host at the moment. That is no fault: the file only says which
	// model is better. It helps to find a name that is spelled wrong.
	MissingModels []string `json:"missing_models,omitempty"`
	// UnknownHosts are preferred by a task and are no endpoint here. The file may be shared
	// with an Olla that has them.
	UnknownHosts []string `json:"unknown_hosts,omitempty"`
	// ShadowedModels are on a host but cannot be asked for, because a task has their name.
	ShadowedModels []string `json:"shadowed_models,omitempty"`
	// WildcardNames are the unknown names that requests used and a task answered.
	WildcardNames []WildcardName `json:"wildcard_names,omitempty"`
}

// rankingWatch follows the ranking file. Polling needs no more than permission to read, and
// it works however the file is replaced.
type rankingWatch struct {
	app      *Application
	onChange func(*config.ModelRanking)
	ranking  *config.ModelRanking
	warned   map[string]struct{} // models already warned about
	file     string              // with its path, which the status leaves out
	problem  string              // as in the log
	previous string
	status   RankingStatus
	// saidMissing is set once the log has the names that no host offers, or could have had them.
	saidMissing bool
}

// WatchRanking applies changes to the ranking file until ctx ends. onChange hears of each new
// ranking. Requests that are already being handled keep the one they started with.
func (a *Application) WatchRanking(ctx context.Context, onChange func(*config.ModelRanking)) {
	w := &rankingWatch{app: a, onChange: onChange, file: a.Config.RankingPath()}
	w.status.File = filepath.Base(w.file)
	w.use(a.Config.Ranking())
	ticker := time.NewTicker(rankingPollInterval)
	defer ticker.Stop()
	for {
		w.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RankingInForce returns the last good ranking, nil if there is none.
func (a *Application) RankingInForce() *config.ModelRanking {
	if quality := a.naming(context.Background()).quality; quality != nil {
		return quality.ranking
	}
	return nil
}

func (w *rankingWatch) use(ranking *config.ModelRanking) {
	w.ranking, w.warned = ranking, make(map[string]struct{})
	w.status.LoadedAt, w.status.Error, w.problem = time.Now(), "", ""
	w.status.Tasks = make(map[string]string, len(ranking.Tasks))
	w.status.TaskContexts, w.status.TaskAliases = make(map[string]int64), make(map[string][]string)
	for name, task := range ranking.Tasks {
		w.status.Tasks[name] = task.AtLeast
		if len(task.Aliases) > 0 {
			w.status.TaskAliases[name] = task.Aliases
		}
		if task.Context > 0 {
			w.status.TaskContexts[name] = task.Context
		}
	}
	w.status.Ranking = make([][]string, 0, len(ranking.Tiers))
	for _, tier := range ranking.Tiers {
		w.status.Ranking = append(w.status.Ranking, tier.Models)
	}
	if beside := ranking.SizesBesideTask(); len(beside) > 0 {
		w.app.logger.Info("Names with a context size are written beside their task and do not follow it", "names", beside)
	}
}

func (w *rankingWatch) poll(ctx context.Context) {
	data, err := os.ReadFile(w.file)
	content := string(data)
	if err != nil {
		content = "unreadable: " + err.Error()
	}
	// Seen twice, so that a file is not read while it is being written or replaced.
	if content == w.previous {
		if err == nil && content != w.ranking.Source {
			err = w.change(ctx, data)
		}
		w.report(err)
	}
	w.previous = content
	w.checkHosts(ctx)
	status := w.status
	w.app.rankingStatus.Store(&status)
}

func (w *rankingWatch) change(ctx context.Context, data []byte) error {
	ranking, err := w.app.config(ctx).CheckRanking(data)
	if err != nil {
		return err
	}
	for _, name := range ranking.TaskNames() {
		// Only a model of an own host. A peer's names must not decide what is valid here.
		if w.app.onOwnHost(ctx, name) {
			return fmt.Errorf("tasks: %q is the name of a model", name)
		}
	}
	w.use(ranking)
	w.app.logger.Info("Model ranking changed", "file", w.file, "levels", len(ranking.Tiers), "tasks", len(ranking.Tasks))
	w.app.renameModels(ranking)
	w.onChange(ranking)
	return nil
}

func (w *rankingWatch) report(err error) {
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if problem != "" && problem != w.problem {
		w.app.logger.Warn("Model ranking file cannot be used, keeping the last good one", "file", w.file, "error", problem)
	}
	w.problem, w.status.Error = problem, WithoutDirectories(problem, w.file)
}

// checkHosts compares the names in force with what the hosts have. That can only be a
// warning: a host may be away for a while, or get a model later.
func (w *rankingWatch) checkHosts(ctx context.Context) {
	w.status.MissingModels, w.status.ShadowedModels, w.status.UnknownHosts = nil, nil, w.unknownHosts(ctx)
	for _, tier := range w.ranking.Tiers {
		for _, model := range tier.Models {
			if !w.onHost(ctx, model) {
				w.status.MissingModels = append(w.status.MissingModels, model)
			}
		}
	}
	for _, name := range w.ranking.TaskNames() {
		if w.app.onOwnHost(ctx, name) {
			w.status.ShadowedModels = append(w.status.ShadowedModels, name)
		}
	}
	if cut, most := w.app.config(ctx).CutTaskRanks(w.ranking); len(cut) > 0 {
		w.warnOnce("Task has a rank that no client may claim, so it runs with "+strconv.Itoa(most)+"; set max_rank for the client that is to have it", "task", cut)
	}
	for _, cut := range w.app.config(ctx).ClientRankCuts(w.ranking) {
		w.warnOnce("Client "+strconv.Quote(cut.Client)+" gets a task with rank "+strconv.Itoa(cut.Highest)+" and not its "+strconv.Itoa(cut.Rank)+
			"; set max_rank for the client if that is meant", "task", []string{cut.Task})
	}
	if time.Since(w.app.StartTime) < rankingGrace {
		return
	}
	w.warnOnce("Task prefers a host that is not an endpoint here", "host", w.status.UnknownHosts)
	if !w.saidMissing && len(w.status.MissingModels) > 0 {
		w.app.logger.Info("The ranking also has names that no host offers now", "models", strings.Join(w.status.MissingModels, ", "))
	}
	w.saidMissing = true
	w.warnOnce("Task has the name of a model, which can no longer be asked for", "model", w.status.ShadowedModels)
}

func (w *rankingWatch) unknownHosts(ctx context.Context) []string {
	var unknown []string
	for _, task := range w.ranking.Tasks {
		for _, host := range task.PreferHosts {
			if !slices.ContainsFunc(w.app.config(ctx).Discovery.Static.Endpoints, func(e config.EndpointConfig) bool { return strings.EqualFold(e.Name, host) }) {
				unknown = append(unknown, host)
			}
		}
	}
	slices.Sort(unknown)
	return slices.Compact(unknown)
}

func (w *rankingWatch) warnOnce(message, kind string, names []string) {
	for _, name := range names {
		if _, done := w.warned[message+name]; !done {
			w.warned[message+name] = struct{}{}
			w.app.logger.Warn(message, kind, name, "file", w.file)
		}
	}
}

func (w *rankingWatch) onHost(ctx context.Context, model string) bool {
	endpoints, err := w.app.modelRegistry.GetEndpointsForModel(ctx, model)
	return err == nil && len(endpoints) > 0
}

// onOwnHost reports whether an endpoint other than a peer has model.
func (a *Application) onOwnHost(ctx context.Context, model string) bool {
	if a.modelRegistry == nil {
		return false
	}
	urls, err := a.modelRegistry.GetEndpointsForModel(ctx, model)
	if err != nil || len(urls) == 0 || a.repository == nil {
		return err == nil && len(urls) > 0
	}
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		return false // no more than a warning is lost, and the file must load
	}
	return slices.ContainsFunc(domain.WithoutPeers(endpoints), func(e *domain.Endpoint) bool { return slices.Contains(urls, e.URLString) })
}

func hashRankingStatus(h hash.Hash, status *RankingStatus) {
	if status == nil {
		return
	}
	hashEtagInt64(h, status.LoadedAt.UnixNano())
	hashEtagString(h, status.Error)
	for _, model := range slices.Concat(status.MissingModels, status.ShadowedModels, status.UnknownHosts) {
		hashEtagString(h, model)
	}
	for i := range status.WildcardNames {
		hashEtagString(h, status.WildcardNames[i].Name)
		hashEtagInt64(h, status.WildcardNames[i].Requests)
	}
}
