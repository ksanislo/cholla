package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const rankingYAML = `
ranking:
  - big
  - [mid, mid-text]
  - small
tasks:
  default: mid-text
  coding:
    at_least: small
    exclude: [mid]
    load_better: true
    swap_protect: 45m
  own:
    at_least: mid
    order: [small, mid, big]
    degrade: true
lacks:
  vision: [mid-text]
`

func TestParseModelRanking(t *testing.T) {
	r, err := ParseModelRanking([]byte(rankingYAML))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.Ranks(), map[string]int{"big": 0, "mid": 1, "mid-text": 1, "small": 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("ranks = %v", got)
	}
	for task, want := range map[string]struct {
		models []string
		below  [][]string
	}{
		"default": {models: []string{"mid-text", "mid", "big"}},
		"coding":  {models: []string{"small", "mid-text", "big"}},
		"own":     {models: []string{"mid", "small"}, below: [][]string{{"big"}}},
	} {
		rule := r.Rule(r.Tasks[task])
		if !reflect.DeepEqual(rule.Models, want.models) || !reflect.DeepEqual(rule.Below, want.below) {
			t.Errorf("%s: models %v, below %v", task, rule.Models, rule.Below)
		}
	}
	coding := r.Rule(r.Tasks["coding"])
	if !coding.LoadBetter || *coding.SwapProtect != 45*time.Minute || coding.Level["big"] != 2 || coding.Level["mid-text"] != 1 || coding.Level["small"] != 0 {
		t.Errorf("coding = %+v", coding)
	}
	if !reflect.DeepEqual(r.Tiers[1].Models, []string{"mid", "mid-text"}) {
		t.Errorf("working out a task changed the ranking: %v", r.Tiers[1].Models)
	}
	if !r.Lacking("Mid-Text:latest", []string{NeedVision}) || r.Lacking("mid", []string{NeedVision, NeedTools}) {
		t.Error("lacks is misread")
	}
}

func TestParseModelRanking_Errors(t *testing.T) {
	const ranked = "ranking: [a, [b, c]]\n"
	for name, tt := range map[string]struct{ yaml, want string }{
		"empty file":           {"", "at least one model"},
		"no ranking":           {"tasks: {}", "at least one model"},
		"not YAML":             {"ranking: [a", "yaml"},
		"unknown key":          {ranked + "task: {x: a}", "field task not found"},
		"empty entry":          {"ranking: [a, []]", "entry 2 is empty"},
		"blank entry":          {"ranking:\n  - a\n  -\n", "entry 2 is empty"},
		"duplicate model":      {"ranking: [a, [b, A]]", `"A" is listed twice`},
		"duplicate tag":        {"ranking: [a, 'a:latest']", "listed twice"},
		"unranked task":        {ranked + "tasks: {x: d}", `tasks.x: model "d" is not in the ranking`},
		"task without model":   {ranked + "tasks:\n  x:\n", "tasks.x: name a model"},
		"duplicate task":       {ranked + "tasks:\n  x: a\n  x: b\n", "already defined"},
		"task in two cases":    {ranked + "tasks: {x: a, X: b}", "differ only in case"},
		"task named as model":  {ranked + "tasks: {B: a}", `"B" is the name of a model`},
		"task with min prefix": {ranked + "tasks: {'min:x': a}", "must not start with"},
		"unknown task setting": {ranked + "tasks: {x: {at_least: a, load: true}}", `unknown setting "load"`},
		"unranked exclusion":   {ranked + "tasks: {x: {at_least: a, exclude: [d]}}", "not in the ranking"},
		"excludes itself":      {ranked + "tasks: {x: {at_least: a, exclude: [a]}}", "is excluded"},
		"order without itself": {ranked + "tasks: {x: {at_least: a, order: [b]}}", "must contain at_least"},
		"bad preference":       {ranked + "tasks: {x: {at_least: a, prefer: fast}}", "prefer must be"},
		"bad need":             {ranked + "tasks: {x: {at_least: a, requires: [sound]}}", `"sound" must be`},
		"negative protection":  {ranked + "tasks: {x: {at_least: a, swap_protect: -1s}}", "swap_protect must be"},
		"impossible need":      {ranked + "tasks: {x: {at_least: a, requires: [vision]}}\nlacks: {vision: [a]}", "has what it requires"},
		"unranked lack":        {ranked + "lacks: {vision: [d]}", "not in the ranking"},
		"unknown lack":         {ranked + "lacks: {sound: [a]}", `"sound" must be`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseModelRanking([]byte(tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoad_ModelRankingFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("ranking.yaml", rankingYAML)
	const priority = "proxy: {load_balancer: priority}\n"

	cfg, err := Load(write("good.yaml", priority+"model_ranking_file: ranking.yaml\nquality: {downgrade_after: 20m}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.UnknownKeys) > 0 || len(cfg.Ranking().Tasks) != 3 {
		t.Errorf("unknown keys %v, ranking %+v", cfg.UnknownKeys, cfg.Ranking())
	}

	for name, tt := range map[string]struct{ yaml, want string }{
		"missing file":      {priority + "model_ranking_file: nowhere.yaml", "nowhere.yaml"},
		"both rankings":     {priority + "model_ranking_file: ranking.yaml\nquality_tiers: [{name: x, models: [a]}]", "both set"},
		"other balancer":    {"proxy: {load_balancer: round-robin}\nmodel_ranking_file: ranking.yaml", "load_balancer"},
		"name of an alias":  {priority + "model_ranking_file: ranking.yaml\nmodel_aliases: {Coding: [x]}", "also in model_aliases"},
		"nothing to go by":  {priority + "quality: {downgrade_after: 20m}", "need a model_ranking_file"},
		"negative duration": {priority + "model_ranking_file: ranking.yaml\nquality: {downgrade_after: -1m}", "must be >= 0"},
	} {
		if _, err := Load(write("bad.yaml", tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tt.want)
		}
	}
}
