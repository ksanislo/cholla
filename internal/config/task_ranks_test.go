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
