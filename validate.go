package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/adapter/unifier"
	"github.com/thushan/olla/internal/config"
)

// validationItem captures the outcome of validating a single configuration
// source. Kept independent of how the report gets formatted (buildValidationReport)
// so the formatting/exit-code logic can be tested without touching the real
// filesystem or config packages.
type validationItem struct {
	Err       error    // the source is entirely unusable
	Name      string   // e.g. "config.yaml"
	Detail    string   // human-readable summary, shown when there's no fatal Err
	Warnings  []string // non-fatal issues - the source is usable, typically via fallback
	IgnoredIn string   // file the ignored keys came from, for the section heading
	Notes     []string // what is right, but may not be meant; never affects the verdict
	Ignored   []string // keys the file sets that nothing reads; reported but never affect the verdict
}

// buildValidationReport formats a human-readable --validate-config summary
// from already-gathered items and decides the process exit code.
//
// A file that exists but doesn't fully parse is treated as a hard-gate
// failure here (exit 1), even though the running server itself would just
// warn and fall back to defaults for the same file - that graceful runtime
// degradation is exactly what --validate-config exists to catch ahead of
// time, not paper over.
func buildValidationReport(items []validationItem) (report string, exitCode int) {
	var buf strings.Builder
	buf.WriteString("Olla Configuration Validation\n")
	buf.WriteString("==============================\n")

	clean := true
	for _, item := range items {
		switch {
		case item.Err != nil:
			fmt.Fprintf(&buf, "[FAIL] %-12s %v\n", item.Name, item.Err)
			clean = false
		case len(item.Warnings) > 0:
			fmt.Fprintf(&buf, "[WARN] %-12s %s (%d issue(s))\n", item.Name, item.Detail, len(item.Warnings))
			for _, w := range item.Warnings {
				fmt.Fprintf(&buf, "         - %s\n", w)
			}
			clean = false
		default:
			fmt.Fprintf(&buf, "[OK]   %-12s %s\n", item.Name, item.Detail)
		}
	}

	for _, item := range items {
		for _, note := range item.Notes {
			fmt.Fprintf(&buf, "[NOTE] %-12s %s\n", item.Name, note)
		}
	}

	// Ignored keys are an advisory only: Olla loads such files fine, so they
	// stay out of the WARN/FAIL path and cannot change the exit code (CI that
	// validates shipped-derived configs must not start failing because of them).
	for _, item := range items {
		if len(item.Ignored) == 0 {
			continue
		}
		fmt.Fprintf(&buf, "\nIgnored keys in %s (%d) - not read by Olla, no effect on the result:\n", item.IgnoredIn, len(item.Ignored))
		shown, more := capUnknownKeys(item.Ignored)
		for _, k := range shown {
			fmt.Fprintf(&buf, "         - %s\n", k)
		}
		if more > 0 {
			fmt.Fprintf(&buf, "         - and %d more\n", more)
		}
	}

	buf.WriteString("\n")
	if clean {
		buf.WriteString("Result: PASS - all configuration files are valid\n")
		return buf.String(), 0
	}
	buf.WriteString("Result: FAIL - one or more configuration files could not be fully parsed\n")
	return buf.String(), 1
}

// runValidateConfig loads the main config, models.yaml and all profiles the
// same way the running server would, and builds a validation report. Kept
// thin and deliberately not directly unit-tested (it touches the real
// filesystem and package-level singletons in the config/unifier packages) -
// buildValidationReport carries the testable logic, and this function is
// exercised end-to-end by running the binary against the shipped configs.
func runValidateConfig(configFile string) (string, int) {
	var items []validationItem

	cfg, err := config.Load(configFile)
	if err != nil {
		items = append(items, validationItem{Name: "config.yaml", Err: err})
	} else {
		source := cfg.Filename
		if source == "" {
			source = "(none found, using built-in defaults)"
		} else {
			source = "loaded from " + source
		}
		clients, clientErr := security.NewClientRegistry(cfg)
		items = append(items, validationItem{Name: "config.yaml", Detail: source, Notes: allHostsNotes(clients), IgnoredIn: cfg.Filename, Ignored: append(unknownKeyStrings(cfg.UnknownKeys), deprecatedProxyRetryKeys(cfg)...), Warnings: discovery.DuplicateEndpointURLWarnings(cfg.Discovery.Static.Endpoints), Err: errors.Join(endpointErrors(cfg.Discovery.Static.Endpoints), clientErr)})
		if ranking := cfg.Ranking(); cfg.ModelRankingFile != "" {
			items = append(items, validationItem{
				Name:   "ranking",
				Notes:  cutRankNotes(cfg),
				Detail: fmt.Sprintf("%d level(s), %d task(s) from %s", len(ranking.Tiers), len(ranking.Tasks), cfg.RankingPath()),
			})
		}
	}

	_, modelErr := unifier.LoadModelConfig()
	modelSource := unifier.ConfigSource()
	if modelSource == "" {
		modelSource = "using embedded defaults"
	} else {
		modelSource = "loaded from " + modelSource
	}
	items = append(items, validationItem{
		Name:     "models.yaml",
		Detail:   modelSource,
		Warnings: unifier.ConfigWarnings(),
		Err:      modelErr,
	})

	profileFactory, profileErr := profile.NewFactoryWithDefaults()
	if profileErr != nil {
		items = append(items, validationItem{Name: "profiles", Err: profileErr})
	} else {
		count := len(profileFactory.GetAvailableProfiles())
		items = append(items, validationItem{
			Name:     "profiles",
			Detail:   fmt.Sprintf("%d profile(s) loaded", count),
			Warnings: profileFactory.LoadWarnings(),
		})
	}

	return buildValidationReport(items)
}

// cutRankNotes says which tasks run with a lower rank than they have in the ranking file.
func cutRankNotes(cfg *config.Config) []string {
	tasks, most := cfg.CutTaskRanks(cfg.Ranking())
	notes := make([]string, 0, len(tasks))
	for _, task := range tasks {
		notes = append(notes, fmt.Sprintf("task %q has rank %d, but no client may claim more than %d, so it runs with that; set max_rank for the client that is to have it",
			task, *cfg.Ranking().Tasks[task].Rank, most))
	}
	for _, cut := range cfg.ClientRankCuts(cfg.Ranking()) {
		notes = append(notes, fmt.Sprintf("client %q gets task %q with rank %d and not its %d; set max_rank: %d for the client if that is meant",
			cut.Client, cut.Task, cut.Highest, cut.Rank, cut.Rank))
	}
	return notes
}

// deprecatedProxyRetryKeys lists the legacy proxy keys the operator set.
func deprecatedProxyRetryKeys(cfg *config.Config) []string {
	var set []string
	if cfg.Proxy.MaxRetries != 0 {
		set = append(set, "proxy.max_retries")
	}
	if cfg.Proxy.RetryBackoff != 0 {
		set = append(set, "proxy.retry_backoff")
	}
	return set
}

// deprecatedProxyRetryFields names the legacy proxy.max_retries / retry_backoff
// keys when the operator set them, or returns "". Both defaults are zero, so a
// non-zero value can only have come from the file. They were never read, and are
// deliberately not mapped onto proxy.retry: the old default of 3 would silently
// cap failover for anyone who copied it from an example.
func deprecatedProxyRetryFields(cfg *config.Config) string {
	set := deprecatedProxyRetryKeys(cfg)
	if len(set) == 0 {
		return ""
	}
	return strings.Join(set, " and ") + " do nothing and will be removed; failover is controlled by proxy.retry (enabled, max_attempts, non_idempotent)"
}

// warnDeprecatedProxyRetry emits one startup WARN when the legacy keys are set.
func warnDeprecatedProxyRetry(warn func(msg string, args ...any), cfg *config.Config) {
	if msg := deprecatedProxyRetryFields(cfg); msg != "" {
		warn("Deprecated config keys have no effect: " + msg)
	}
}

func unknownKeyStrings(keys []config.UnknownKey) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.String())
	}
	return out
}

// maxUnknownKeysShown bounds how many ignored keys are printed. The count still
// reports the true total; a pathological config should not produce a huge log line.
const maxUnknownKeysShown = 100

// capUnknownKeys splits keys into the ones to print and the number left out.
func capUnknownKeys(keys []string) (shown []string, more int) {
	if len(keys) <= maxUnknownKeysShown {
		return keys, 0
	}
	return keys[:maxUnknownKeysShown], len(keys) - maxUnknownKeysShown
}

// warnUnknownKeys emits a single startup WARN listing the ignored keys (capped
// at maxUnknownKeysShown), so a config with many typos is one log line rather
// than a flood. Silent when the config is clean.
func warnUnknownKeys(warn func(msg string, args ...any), keys []config.UnknownKey) {
	if len(keys) == 0 {
		return
	}
	shown, more := capUnknownKeys(unknownKeyStrings(keys))
	list := strings.Join(shown, ", ")
	if more > 0 {
		list += fmt.Sprintf(", and %d more", more)
	}
	warn("Ignoring unknown keys in config (not read by Olla, check for typos)",
		"count", len(keys), "keys", list)
}

// allHostsNotes says which clients may use every host, as the log does at the start.
func allHostsNotes(clients *security.ClientRegistry) []string {
	if clients == nil {
		return nil
	}
	all := clients.AllHosts()
	notes := make([]string, 0, len(all))
	for _, name := range slices.Sorted(maps.Keys(all)) {
		note := all[name].String() + ": " + name
		if except := all[name].Excluded; len(except) > 0 {
			note += ", except " + strings.Join(except, ", ")
		}
		notes = append(notes, note)
	}
	return notes
}

// endpointErrors loads each endpoint the way startup does, so that --validate-config cannot
// pass what startup refuses, and reports all that fail.
func endpointErrors(endpoints []config.EndpointConfig) error {
	var msgs []string
	repo := discovery.NewStaticEndpointRepository()
	for _, ep := range endpoints {
		if err := repo.LoadFromConfig(context.Background(), []config.EndpointConfig{ep}); err != nil {
			msgs = append(msgs, err.Error())
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	// Continuation lines align under the first, past the "[FAIL] <name> " prefix.
	return errors.New(strings.Join(msgs, "\n"+strings.Repeat(" ", 20)))
}
