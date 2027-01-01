package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultModel(t *testing.T) {
	t.Parallel()
	const own = "ranking: [big, small]\ntasks: {default: small, coding: big}\n"
	const without = "ranking: [big, small]\ntasks: {coding: big}\n"
	for _, tt := range []struct {
		name, config, ranking, err string
	}{
		{name: "a model without a ranking", config: "default_model: small"},
		{name: "a task", config: "default_model: coding", ranking: without},
		{name: "only the task", config: "", ranking: own},
		{name: "the task itself", config: "default_model: default", ranking: own},
		{name: "an alias called default", config: "default_model: default\nmodel_aliases: {default: [small]}"},
		{name: "both", config: "default_model: coding", ranking: own, err: `default_model is set, and the ranking has a task "default"`},
		{name: "both, as another name of a task", config: "default_model: coding", ranking: "ranking: [big]\ntasks: {coding: {at_least: big, aliases: [Default]}}", err: "the ranking has a task"},
		{name: "an alias that means something else", config: "default_model: coding\nmodel_aliases: {default: [small]}", ranking: without, err: "model_aliases has a"},
		{name: "nothing of that name", config: "default_model: default", ranking: without, err: `nothing is called "default"`},
		{name: "nothing of that name, no ranking", config: "default_model: default", err: `nothing is called "default"`},
		{name: "a pattern", config: "default_model: old-*", err: "must be the name of one"},
		{name: "a level", config: "default_model: min:big", err: "must be the name of one"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			folder := t.TempDir()
			text := tt.config + "\n"
			if tt.ranking != "" {
				require.NoError(t, os.WriteFile(filepath.Join(folder, "ranking.yaml"), []byte(tt.ranking), 0o600))
				text += "model_ranking_file: ranking.yaml\n"
			}
			file := filepath.Join(folder, "config.yaml")
			require.NoError(t, os.WriteFile(file, []byte(text), 0o600))
			cfg, err := Load(file)
			if err == nil {
				err = cfg.Validate()
			}
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			if tt.ranking == without && tt.config == "default_model: coding" {
				_, err = cfg.CheckRanking([]byte(own))
				require.ErrorContains(t, err, "keep one of the two", "a ranking that changes while running is checked as well")
			}
		})
	}
}

func TestDefaultModelChangesWhileRunning(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	next := DefaultConfig()
	next.DefaultModel = "small"
	pending, err := cfg.NeedsRestart(next)
	require.NoError(t, err)
	assert.Empty(t, pending)
	now, then := cfg.Members(), next.Members()
	assert.False(t, now.SameNames(&then))
	changed, err := cfg.WithMembers(then, nil)
	require.NoError(t, err)
	assert.Equal(t, "small", changed.DefaultModel)
}
