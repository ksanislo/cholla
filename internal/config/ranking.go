package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/thushan/olla/internal/core/domain"
)

// maxTaskFieldBytes bounds what a task adds to each of its requests.
const maxTaskFieldBytes = 16 << 10

// ownFields are what a request is about, which a task may not change.
var ownFields = []string{"model", "messages", "stream", "system", "prompt", "input"}

// Which loaded model a task prefers when several are good enough.
const (
	TaskPreferNearest = "nearest"
	TaskPreferBest    = "best"
)

// What a task or a request may need of a model.
const (
	NeedVision = "vision"
	NeedTools  = "tools"
)

// ModelRanking is what model_ranking_file holds, or what quality_tiers says.
type ModelRanking struct {
	Tasks map[string]ModelTask
	// Lacks lists the models that cannot do something, by need.
	Lacks map[string][]string
	// Source is the file's content. It is empty for quality_tiers, whose tiers have names
	// of their own; otherwise the name of any model stands for its tier.
	Source string
	// Tiers are the levels, best first. In a file they have no names of their own, so each
	// is called after its first model.
	Tiers []QualityTier
}

// ModelTask is a name for "this model or a better one".
type ModelTask struct {
	// SwapProtect is how long a model is kept after a chat of this task used it.
	SwapProtect *time.Duration `yaml:"swap_protect"`
	// Set holds JSON fields for the task's requests that did not send them, and SetFor the
	// same for one model that may answer, which comes first. Force replaces what was sent.
	Set    map[string]any            `yaml:"set"`
	SetFor map[string]map[string]any `yaml:"set_for"`
	Force  map[string]any            `yaml:"force"`
	// Rank is how important the task's requests are, from 0 to 9, whatever they say
	// themselves. nil leaves that to them.
	Rank *int `yaml:"rank"`
	// AtLeast is the model to load, and the worst that may answer unless Degrade is set.
	AtLeast string `yaml:"at_least"`
	// Prefer is nearest (the default) or best.
	Prefer string `yaml:"prefer"`
	// PreferHosts lists endpoints to use before others that have a suitable model loaded and
	// a free place as well.
	PreferHosts []string `yaml:"prefer_hosts"`
	// Order replaces the ranking for this task. It lists models, best first.
	Order []string `yaml:"order"`
	// Exclude lists models that never answer.
	Exclude []string `yaml:"exclude"`
	// Requires lists what every model that answers must be able to do.
	Requires []string `yaml:"requires"`
	// Aliases are other names for the task. One that ends in * stands for all names that
	// begin like it and mean nothing else.
	Aliases []string `yaml:"aliases"`
	// Context is how many tokens a host must have room for in one request; 0 is any.
	Context int64 `yaml:"context"`
	// LoadBetter allows loading a better model where the host lacks this one. Otherwise a
	// better one only answers while it is loaded.
	LoadBetter bool `yaml:"load_better"`
	// Degrade lets worse models answer, marked as such, when no host has a good enough one.
	Degrade bool `yaml:"degrade"`
}

var modelTaskKeys = []string{"swap_protect", "at_least", "prefer", "order", "exclude", "requires", "load_better", "degrade", "context", "aliases", "prefer_hosts", "set", "set_for", "force", "rank"}

// UnmarshalYAML also takes the model alone.
func (t *ModelTask) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return node.Decode(&t.AtLeast)
	}
	if node.Kind == yaml.MappingNode {
		// The decoder's own check for unknown keys does not reach in here.
		for i := 0; i < len(node.Content); i += 2 {
			if key := node.Content[i]; !slices.Contains(modelTaskKeys, key.Value) {
				return fmt.Errorf("line %d: unknown setting %q, expected one of %s", key.Line, key.Value, strings.Join(modelTaskKeys, ", "))
			}
		}
	}
	type plain ModelTask
	return node.Decode((*plain)(t))
}

// rankingLevel is one model, or a list of equals.
type rankingLevel []string

func (l *rankingLevel) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*l = rankingLevel{node.Value}
		return nil
	}
	return node.Decode((*[]string)(l))
}

type rankingDocument struct {
	Tasks   map[string]ModelTask `yaml:"tasks"`
	Lacks   map[string][]string  `yaml:"lacks"`
	Ranking []rankingLevel       `yaml:"ranking"`
}

// ParseModelRanking reads the content of a model_ranking_file. It is strict, because a
// mistake here silently sends work to the wrong model.
func ParseModelRanking(data []byte) (*ModelRanking, error) {
	var doc rankingDocument
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	r := &ModelRanking{Tasks: doc.Tasks, Lacks: doc.Lacks, Source: string(data)}
	for i, models := range doc.Ranking {
		if len(models) == 0 {
			return nil, fmt.Errorf("ranking: entry %d is empty", i+1)
		}
		r.Tiers = append(r.Tiers, QualityTier{Name: models[0], Models: models})
	}
	if len(r.Tiers) == 0 {
		return nil, errors.New("ranking: list at least one model")
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *ModelRanking) validate() error {
	seen := make(map[string]struct{})
	for _, tier := range r.Tiers {
		for _, model := range tier.Models {
			if strings.TrimSpace(model) != model || model == "" {
				return fmt.Errorf("ranking: model name %q must not be empty or have surrounding whitespace", model)
			}
			if _, dup := seen[QualityModelKey(model)]; dup {
				return fmt.Errorf("ranking: model %q is listed twice", model)
			}
			seen[QualityModelKey(model)] = struct{}{}
		}
	}
	for need, models := range r.Lacks {
		if err := errors.Join(knownNeeds("lacks", []string{need}), r.allRanked("lacks."+need, models)); err != nil {
			return err
		}
	}
	names := make(map[string]string, len(r.Tasks))
	for _, task := range slices.Sorted(maps.Keys(r.Tasks)) {
		for _, name := range append([]string{task}, r.Tasks[task].Aliases...) {
			other, dup := names[strings.ToLower(name)]
			switch {
			case dup && other == name:
				return fmt.Errorf("tasks: %q is used twice", name)
			case dup:
				return fmt.Errorf("tasks: %q and %q differ only in case", other, name)
			}
			names[strings.ToLower(name)] = name
			if err := r.validateTaskName(name, name != task); err != nil {
				return err
			}
		}
		if err := r.validateTask(task); err != nil {
			return err
		}
	}
	return nil
}

func (r *ModelRanking) validateTaskName(name string, alias bool) error {
	if strings.TrimSpace(name) != name || name == "" {
		return fmt.Errorf("tasks: name %q must not be empty or have surrounding whitespace", name)
	}
	if _, isClass := CutQualityClass(name); isClass {
		return fmt.Errorf("tasks: %q must not start with %q, which asks for a level of the ranking", name, QualityClassPrefix)
	}
	if r.isRanked(name) {
		return fmt.Errorf("tasks: %q is the name of a model", name)
	}
	prefix, pattern := AliasPrefix(name)
	switch {
	case !pattern && !strings.Contains(name, "*"):
	case !alias:
		return fmt.Errorf("tasks: %q must not contain *, which only aliases may end in", name)
	case prefix == "":
		return errors.New("tasks: the alias \"*\" would answer every misspelt name of every client; set any_model for the clients that need it")
	case !pattern || strings.Contains(prefix, "*"):
		return fmt.Errorf("tasks: alias %q may only have one *, at its end", name)
	}
	return nil
}

// AliasPrefix returns what names must begin with if alias is a pattern.
func AliasPrefix(alias string) (string, bool) {
	return strings.CutSuffix(alias, "*")
}

func (r *ModelRanking) validateTask(name string) error {
	task, setting := r.Tasks[name], "tasks."+name
	if task.AtLeast == "" {
		return fmt.Errorf("%s: name a model (at_least)", setting)
	}
	if err := errors.Join(
		r.allRanked(setting, []string{task.AtLeast}), r.allRanked(setting+".order", task.Order),
		r.allRanked(setting+".exclude", task.Exclude), r.allRanked(setting+".set_for", slices.Sorted(maps.Keys(task.SetFor))),
		knownNeeds(setting+".requires", task.Requires),
	); err != nil {
		return err
	}
	switch {
	case len(task.Order) > 0 && !containsModel(task.Order, task.AtLeast):
		return fmt.Errorf("%s: order must contain at_least (%q)", setting, task.AtLeast)
	case containsModel(task.Exclude, task.AtLeast):
		return fmt.Errorf("%s: at_least (%q) is excluded", setting, task.AtLeast)
	case !slices.Contains([]string{"", TaskPreferNearest, TaskPreferBest}, task.Prefer):
		return fmt.Errorf("%s: prefer must be %q or %q, got %q", setting, TaskPreferNearest, TaskPreferBest, task.Prefer)
	case task.Context < 0:
		return fmt.Errorf("%s: context must be >= 0, got %d", setting, task.Context)
	case task.Rank != nil && (*task.Rank < 0 || *task.Rank > domain.MaxRank):
		return fmt.Errorf("%s: rank must be between 0 and %d, got %d", setting, domain.MaxRank, *task.Rank)
	case task.SwapProtect != nil && *task.SwapProtect < 0:
		return fmt.Errorf("%s: swap_protect must be >= 0, got %v", setting, *task.SwapProtect)
	}
	if !slices.ContainsFunc(r.Rule(task).Models, func(m string) bool { return !r.Lacking(m, task.Requires) }) {
		return fmt.Errorf("%s: no model is good enough and has what it requires", setting)
	}
	for i, host := range task.PreferHosts {
		if strings.TrimSpace(host) != host || host == "" || containsFold(task.PreferHosts[:i], host) {
			return fmt.Errorf("%s: prefer_hosts has an empty or repeated name (%q)", setting, host)
		}
	}
	if _, err := task.fields(); err != nil {
		return fmt.Errorf("%s: %w", setting, err)
	}
	return nil
}

// fields turns what the task sets into JSON, or returns nil if it sets nothing.
func (t *ModelTask) fields() (*domain.RequestFields, error) {
	size := 0
	encode := func(setting string, values map[string]any) (map[string]json.RawMessage, error) {
		encoded := make(map[string]json.RawMessage, len(values))
		for name, value := range values {
			if err := checkFieldName(name, ownFields); err != nil {
				return nil, fmt.Errorf("%s: %w", setting, err)
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("%s.%s has no form in JSON: %w", setting, name, err)
			}
			if value == nil {
				return nil, fmt.Errorf("%s.%s has no value", setting, name)
			}
			encoded[name] = raw
			size += len(name) + len(raw)
		}
		return encoded, nil
	}

	fields := &domain.RequestFields{SetFor: make(map[string]map[string]json.RawMessage, len(t.SetFor))}
	var err error
	if fields.Set, err = encode("set", t.Set); err != nil {
		return nil, err
	}
	if fields.Force, err = encode("force", t.Force); err != nil {
		return nil, err
	}
	for model, values := range t.SetFor {
		if fields.SetFor[model], err = encode("set_for."+model, values); err != nil {
			return nil, err
		}
	}
	switch {
	case size == 0:
		return nil, nil //nolint:nilnil // nil means that requests stay as they are
	case size > maxTaskFieldBytes:
		return nil, fmt.Errorf("set, set_for and force take %d bytes together, the limit is %d", size, maxTaskFieldBytes)
	}
	return fields, nil
}

// checkFieldName refuses reserved names in any capitalisation, since some servers read them
// all.
func checkFieldName(name string, reserved []string) error {
	if name == "" {
		return errors.New("a field needs a name")
	}
	for _, own := range reserved {
		if own != "" && strings.EqualFold(name, own) {
			return fmt.Errorf("%q cannot be set by a task", name)
		}
	}
	return nil
}

func (r *ModelRanking) allRanked(setting string, models []string) error {
	for i, model := range models {
		if !r.isRanked(model) {
			return fmt.Errorf("%s: model %q is not in the ranking", setting, model)
		}
		if containsModel(models[:i], model) {
			return fmt.Errorf("%s: model %q is listed twice", setting, model)
		}
	}
	return nil
}

func knownNeeds(setting string, needs []string) error {
	for _, need := range needs {
		if need != NeedVision && need != NeedTools {
			return fmt.Errorf("%s: %q must be %q or %q", setting, need, NeedVision, NeedTools)
		}
	}
	return nil
}

func (r *ModelRanking) isRanked(model string) bool {
	return slices.ContainsFunc(r.Tiers, func(tier QualityTier) bool { return containsModel(tier.Models, model) })
}

// Ranks returns the level of each model by QualityModelKey, 0 for the best.
func (r *ModelRanking) Ranks() map[string]int {
	if r == nil {
		return nil
	}
	ranks := make(map[string]int)
	for rank, tier := range r.Tiers {
		for _, model := range tier.Models {
			ranks[QualityModelKey(model)] = rank
		}
	}
	return ranks
}

// TaskModels lists the models that are good enough for each task.
func (r *ModelRanking) TaskModels() [][]string {
	if r == nil {
		return nil
	}
	models := make([][]string, 0, len(r.Tasks))
	for _, task := range r.Tasks {
		models = append(models, r.Rule(task).Models)
	}
	return models
}

// TaskNames lists the names of all tasks, aliases included, in a fixed order.
func (r *ModelRanking) TaskNames() []string {
	names := slices.Collect(maps.Keys(r.Tasks))
	for _, task := range r.Tasks {
		names = append(names, task.Aliases...)
	}
	slices.Sort(names)
	return names
}

// SizesBesideTask lists the names that are written with a size although the task without it is there
// too. Each goes by its own line, so the two can drift apart.
func (r *ModelRanking) SizesBesideTask() []string {
	names := r.TaskNames()
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		task, _, ok := CutContextSize(name)
		return !ok || !containsFold(names, task)
	})
}

// Lacking reports whether model is listed as unable to do any of needs.
func (r *ModelRanking) Lacking(model string, needs []string) bool {
	return slices.ContainsFunc(needs, func(need string) bool { return containsModel(r.Lacks[need], model) })
}

// LevelRule is a ModelTask worked out against the ranking.
type LevelRule struct {
	SwapProtect *time.Duration
	// Task is what the requests take along. Its name is empty for a rule that is not a task.
	Task *domain.RequestTask
	// Level says how many levels a model is above the named one.
	Level map[string]int
	// Models are good enough: the named one, its equals, then better ones, nearest first.
	Models []string
	// Below holds the worse levels, best first. It is empty unless they may answer.
	Below      [][]string
	Requires   []string
	Context    int64
	LoadBetter bool
	PreferBest bool
}

// Rule works out a task whose models are all ranked.
func (r *ModelRanking) Rule(task ModelTask) *LevelRule {
	levels := make([][]string, 0, len(r.Tiers))
	for _, model := range task.Order {
		levels = append(levels, []string{model})
	}
	if len(levels) == 0 {
		for _, tier := range r.Tiers {
			levels = append(levels, tier.Models)
		}
	}
	named := slices.IndexFunc(levels, func(models []string) bool { return containsModel(models, task.AtLeast) })
	allowed := func(models []string) []string {
		return slices.DeleteFunc(slices.Clone(models), func(m string) bool { return containsModel(task.Exclude, m) })
	}

	fields, _ := task.fields() // checked when the file was read
	rule := &LevelRule{
		Task:  &domain.RequestTask{Fields: fields, PreferHosts: task.PreferHosts, Rank: task.Rank, Context: task.Context},
		Level: make(map[string]int), Requires: task.Requires, SwapProtect: task.SwapProtect, Context: task.Context,
		LoadBetter: task.LoadBetter, PreferBest: task.Prefer == TaskPreferBest,
	}
	for i := named; i >= 0; i-- {
		for _, model := range namedFirst(allowed(levels[i]), task.AtLeast) {
			rule.Models = append(rule.Models, model)
			rule.Level[model] = named - i
		}
	}
	if task.Degrade {
		for _, models := range levels[named+1:] {
			if models = allowed(models); len(models) > 0 {
				rule.Below = append(rule.Below, models)
			}
		}
	}
	return rule
}

// ContextEndings are those sizes after the name of a task that are listed. CutContextSize takes
// any other as well.
var ContextEndings = []struct {
	Ending string
	Tokens int64
}{{"-256", 256 << 10}, {"-512", 512 << 10}, {"-1024", 1024 << 10}}

// HasContextEnding reports whether name ends like that already.
func HasContextEnding(name string) bool {
	for _, size := range ContextEndings {
		if strings.HasSuffix(name, size.Ending) {
			return true
		}
	}
	return false
}

// maxContextDigits keeps dates such as -20270101 from passing for a size, and the tokens far from
// an overflow.
const maxContextDigits = 5

// CutContextSize splits a name such as coding-384 into the task and the context that it is to have,
// which the number gives in units of 1024 tokens. It does not know whether there is such a task.
func CutContextSize(name string) (task string, tokens int64, ok bool) {
	at := strings.LastIndexByte(name, '-')
	if at <= 0 {
		return name, 0, false
	}
	digits := name[at+1:]
	if digits == "" || len(digits) > maxContextDigits || digits[0] == '0' || strings.Trim(digits, "0123456789") != "" {
		return name, 0, false
	}
	size, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return name, 0, false
	}
	return name[:at], size << 10, true
}

// WithContext returns the rule for the same task where a request may have tokens. The task keeps
// its name, so that it is one in the statistics and for linked gateways, whatever the size.
func (l *LevelRule) WithContext(tokens int64) *LevelRule {
	rule, task := *l, *l.Task
	task.Context = tokens
	rule.Task, rule.Context = &task, tokens
	return &rule
}

func containsFold(names []string, name string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, name) })
}

func containsModel(models []string, name string) bool {
	return slices.ContainsFunc(models, func(m string) bool { return QualityModelKey(m) == QualityModelKey(name) })
}

func namedFirst(models []string, name string) []string {
	at := slices.IndexFunc(models, func(m string) bool { return QualityModelKey(m) == QualityModelKey(name) })
	if at <= 0 {
		return models
	}
	first := models[at]
	return slices.Insert(slices.Delete(models, at, at+1), 0, first)
}

// Ranking returns the ranking in force at startup, or nil when there is none.
func (c *Config) Ranking() *ModelRanking {
	if c.ranking == nil && len(c.QualityTiers) > 0 {
		return &ModelRanking{Tiers: c.QualityTiers}
	}
	return c.ranking
}

// RankingPath is where model_ranking_file is: a relative one is next to the configuration.
func (c *Config) RankingPath() string {
	if c.ModelRankingFile == "" || filepath.IsAbs(c.ModelRankingFile) || c.Filename == "" {
		return c.ModelRankingFile
	}
	return filepath.Join(filepath.Dir(c.Filename), c.ModelRankingFile)
}

// CheckRanking parses a new version of model_ranking_file and checks it against the rest of
// the configuration.
func (c *Config) CheckRanking(data []byte) (*ModelRanking, error) {
	ranking, err := ParseModelRanking(data)
	if err != nil {
		return nil, err
	}
	for _, name := range ranking.TaskNames() {
		for alias := range c.ModelAliases {
			if strings.EqualFold(alias, name) {
				return nil, fmt.Errorf("tasks: %q is also in model_aliases", name)
			}
		}
	}
	for i := range c.Clients {
		if task := c.Clients[i].AnyModel; task != "" {
			if _, ok := ranking.Tasks[task]; !ok {
				return nil, fmt.Errorf("tasks: there is no %q, which any_model of client %q names", task, c.Clients[i].Name)
			}
		}
	}
	// A client's cap on its rank must hold whatever a task says.
	reserved := c.RankFields()
	for name, task := range ranking.Tasks {
		for _, values := range append(slices.Collect(maps.Values(task.SetFor)), task.Set, task.Force) {
			for field := range values {
				if err := checkFieldName(field, reserved); err != nil {
					return nil, fmt.Errorf("tasks.%s: %w", name, err)
				}
			}
		}
	}
	return ranking, c.checkDefaultModel(ranking)
}

func (c *Config) readRanking() error {
	data, err := os.ReadFile(c.RankingPath())
	if err != nil {
		return fmt.Errorf("model_ranking_file: %w", err)
	}
	ranking, err := c.CheckRanking(data)
	if err != nil {
		return fmt.Errorf("model_ranking_file %s: %w", c.RankingPath(), err)
	}
	c.ranking = ranking
	return nil
}

func (c *Config) loadRanking() error {
	needsPriority := c.ModelRankingFile != "" || c.Quality.DowngradeAfter > 0
	needsRanking := c.Quality.DowngradeAfter > 0 || c.Quality.RecentNeed > 0
	for i := range c.Clients {
		if c.Clients[i].AnyModel != "" && c.ModelRankingFile == "" {
			return fmt.Errorf("client %q: any_model names a task, which needs a model_ranking_file", c.Clients[i].Name)
		}
		asked := c.Clients[i].TakesBetter()
		needsPriority, needsRanking = needsPriority || asked, needsRanking || asked
	}
	switch {
	case c.Quality.DowngradeAfter < 0:
		return fmt.Errorf("quality.downgrade_after must be >= 0, got %v", c.Quality.DowngradeAfter)
	case c.ModelRankingFile != "" && len(c.QualityTiers) > 0:
		return errors.New("model_ranking_file and quality_tiers are both set; use exactly one")
	case needsRanking && c.ModelRankingFile == "" && len(c.QualityTiers) == 0:
		return errors.New("quality.downgrade_after, quality.recent_need and clients[].or_better need a model_ranking_file")
	case needsPriority && c.Proxy.LoadBalancer != queueLoadBalancer:
		return fmt.Errorf("model_ranking_file, quality.downgrade_after and clients[].or_better need proxy.load_balancer %q, got %q",
			queueLoadBalancer, c.Proxy.LoadBalancer)
	case c.ModelRankingFile == "":
		return c.checkDefaultModel(nil)
	}
	if c.leaveRankingFile {
		return nil
	}
	err := c.readRanking()
	if err != nil && c.lastRanking != nil {
		ranking, lastErr := c.CheckRanking([]byte(c.lastRanking.Source))
		if lastErr != nil {
			return fmt.Errorf("the model ranking in force: %w (its file cannot be used either: %w)", lastErr, err)
		}
		c.ranking, err = ranking, nil
	}
	if err != nil {
		return err
	}
	for _, tier := range c.ranking.Tiers {
		for _, model := range tier.Models {
			if c.onlyAlias(model) {
				slog.Warn("Model ranking lists a model alias; list the model names the backends report instead", "alias", model)
			}
		}
	}
	return nil
}
