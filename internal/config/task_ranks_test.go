package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCutTaskRanks(t *testing.T) {
	t.Parallel()
	ranking, err := ParseModelRanking([]byte("ranking: [M]\ntasks: {voice: {at_least: M, rank: 9}, soon: {at_least: M, rank: 7}, any: M, normal: {at_least: M, rank: 5}}\n"))
	require.NoError(t, err)
	cfg := DefaultConfig()
	cut := func() ([]string, int) { return cfg.CutTaskRanks(ranking) }
	tasks, _ := cut()
	assert.Empty(t, tasks, "without clients there is no cap")

	two, seven, nine := 2, 7, 9
	cfg.Clients = []ClientConfig{{Name: "a"}, {Name: "b", MaxRank: &two}}
	tasks, most := cut()
	assert.Equal(t, []string{"soon", "voice"}, tasks)
	assert.Equal(t, 5, most)
	cfg.Clients[1].MaxRank = &seven
	tasks, most = cut()
	assert.Equal(t, []string{"voice"}, tasks)
	assert.Equal(t, 7, most)
	cfg.Clients[1].MaxRank = &nine
	tasks, _ = cut()
	assert.Empty(t, tasks)
	cfg.Clients = []ClientConfig{{Name: "b", MaxRank: &two}}
	_, most = cut()
	assert.Equal(t, 2, most)
	tasks, _ = cfg.CutTaskRanks(nil)
	assert.Empty(t, tasks)
}

// What another client may claim does not help one that gets a task by itself.
func TestClientRankCuts(t *testing.T) {
	t.Parallel()
	four, nine := 4, 9
	const voice = "voice: {at_least: M, rank: 9}"
	for name, tt := range map[string]struct {
		tasks, fallback string
		client          ClientConfig
		want            []ClientRankCut
	}{
		"any_model above the usual cap":      {tasks: voice + ", any: M", client: ClientConfig{AnyModel: "voice"}, want: []ClientRankCut{{"a", "voice", 9, 5}}},
		"any_model above its own":            {tasks: voice + ", any: {at_least: M, rank: 5}", client: ClientConfig{AnyModel: "any", MaxRank: &four}, want: []ClientRankCut{{"a", "any", 5, 4}}},
		"any_model within its own":           {tasks: voice + ", any: M", client: ClientConfig{AnyModel: "voice", MaxRank: &nine}},
		"another task that it need not name": {tasks: voice + ", any: M", client: ClientConfig{AnyModel: "any"}},
		"no task that it may have":           {tasks: voice + ", soon: {at_least: M, rank: 7}", want: []ClientRankCut{{"a", "soon", 7, 5}, {"a", "voice", 9, 5}}},
		"the default model stands in":        {tasks: voice + ", any: M", fallback: "voice", want: []ClientRankCut{{"a", "voice", 9, 5}}},
		"the task called default":            {tasks: "default: {at_least: M, rank: 9}, any: M", want: []ClientRankCut{{"a", "default", 9, 5}}},
		"one without a rank":                 {tasks: "any: M", client: ClientConfig{AnyModel: "any"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ranking, err := ParseModelRanking([]byte("ranking: [M]\ntasks: {" + tt.tasks + "}\n"))
			require.NoError(t, err)
			cfg := DefaultConfig()
			tt.client.Name, cfg.DefaultModel = "a", tt.fallback
			cfg.Clients = []ClientConfig{tt.client, {Name: "b", MaxRank: &nine, AnyModel: "voice"}}
			assert.Equal(t, tt.want, cfg.ClientRankCuts(ranking))
		})
	}
	assert.Empty(t, DefaultConfig().ClientRankCuts(nil))
}
