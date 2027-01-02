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
		"alias is a model":     {ranked + "tasks: {x: {at_least: a, aliases: [B]}}", `"B" is the name of a model`},
		"alias of two tasks":   {ranked + "tasks: {x: {at_least: a, aliases: [old]}, y: {at_least: a, aliases: [Old]}}", "differ only in case"},
		"alias is a task":      {ranked + "tasks: {x: {at_least: a, aliases: [y]}, y: a}", `"y" is used twice`},
		"empty alias":          {ranked + "tasks: {x: {at_least: a, aliases: ['']}}", "must not be empty"},
		"alias of everything":  {ranked + "tasks: {x: {at_least: a, aliases: ['*']}}", "set any_model"},
		"star in the middle":   {ranked + "tasks: {x: {at_least: a, aliases: ['old-*-7b']}}", "at its end"},
		"two stars":            {ranked + "tasks: {x: {at_least: a, aliases: ['old-**']}}", "at its end"},
		"task with a star":     {ranked + "tasks: {'x*': a}", "must not contain *"},
		"pattern of two tasks": {ranked + "tasks: {x: {at_least: a, aliases: ['old-*']}, y: {at_least: a, aliases: ['old-*']}}", "is used twice"},
		"sets the model":       {ranked + "tasks: {x: {at_least: a, set: {Model: b}}}", `"Model" cannot be set`},
		"forces the messages":  {ranked + "tasks: {x: {at_least: a, force: {messages: []}}}", `"messages" cannot be set`},
		"streams for a model":  {ranked + "tasks: {x: {at_least: a, set_for: {b: {stream: true}}}}", `"stream" cannot be set`},
		"sets for no model":    {ranked + "tasks: {x: {at_least: a, set_for: {d: {top_p: 1}}}}", "not in the ranking"},
		"sets nothing":         {ranked + "tasks: {x: {at_least: a, set: {top_p: }}}", "set.top_p has no value"},
		"not JSON":             {ranked + "tasks: {x: {at_least: a, set: {top_p: .nan}}}", "no form in JSON"},
		"sets too much":        {ranked + "tasks: {x: {at_least: a, set: {stop: " + strings.Repeat("x", 17<<10) + "}}}", "the limit is"},
		"repeated host":        {ranked + "tasks: {x: {at_least: a, prefer_hosts: [h, H]}}", "prefer_hosts"},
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
		"any_model without": {priority + "clients: [{name: c, any_model: x}]", "needs a model_ranking_file"},
		"any_model unknown": {priority + "model_ranking_file: ranking.yaml\nclients: [{name: c, any_model: nowhere}]", "which any_model of client"},
		"negative duration": {priority + "model_ranking_file: ranking.yaml\nquality: {downgrade_after: -1m}", "must be >= 0"},
		"recent without":    {priority + "quality: {recent_need: 5m}", "need a model_ranking_file"},
		"negative recent":   {priority + "model_ranking_file: ranking.yaml\nquality: {downgrade_after: 20m, recent_need: -1m}", "must be >= 0"},
		"recent too long": {priority + "model_ranking_file: ranking.yaml\nquality: {downgrade_after: 20m, recent_need: 30m}",
			"quality.recent_need 30m0s is longer than quality.downgrade_after 20m0s"},
	} {
		if _, err := Load(write("bad.yaml", tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tt.want)
		}
	}
}

func TestCheckRanking_TaskFieldsAndAliases(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Proxy.RankRouting.RankField, cfg.Proxy.RankRouting.BodyField = "rank", "priority"
	cfg.ModelAliases = map[string][]string{"taken": {"a"}}
	for _, bad := range []string{"set: {Rank: 9}", "force: {priority: high}", "set_for: {a: {rank: 1}}", "aliases: [Taken]"} {
		if _, err := cfg.CheckRanking([]byte("ranking: [a]\ntasks: {x: {at_least: a, " + bad + "}}")); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	r, err := cfg.CheckRanking([]byte("ranking: [a]\ntasks: {x: {at_least: a, aliases: ['some-model:7b-instruct-q4_0', org/name.v2], prefer_hosts: [h], set: {top_p: 1}}}"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.TaskNames(); !reflect.DeepEqual(got, []string{"org/name.v2", "some-model:7b-instruct-q4_0", "x"}) {
		t.Errorf("names = %v", got)
	}
	if task := r.Rule(r.Tasks["x"]).Task; string(task.Fields.Set["top_p"]) != "1" || task.PreferHosts[0] != "h" {
		t.Errorf("task = %+v", task)
	}
}

func TestLoad_RankedAliasIsAMistakeUnlessItListsItself(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"ranking.yaml": "ranking: [[long-name, short], other]\n",
		"config.yaml": "proxy: {load_balancer: priority}\nmodel_ranking_file: ranking.yaml\n" +
			"model_aliases: {long-name: [long-name, short], other: [short]}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	log, restore := captureSlog(t)
	defer restore()
	if _, err := Load(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); strings.Count(got, "lists a model alias") != 1 || !strings.Contains(got, "alias=other") {
		t.Errorf("want one warning, about other:\n%s", got)
	}
}
