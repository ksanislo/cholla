package domain

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func ranksOf(others *OtherRanks, count int64) (streamed, whole RankCounts) {
	a := NewAvailability(nil, false, 0)
	a.SetBackend(BackendState{At: time.Now(), Others: count, PriorityRange: []int{0, 9}})
	a.SetOtherRanks(others)
	return a.OtherRanks()
}

func TestOtherRanks(t *testing.T) {
	t.Parallel()
	live := []HostRequest{
		{ID: "ours", Rank: Known[int64](1), Stream: true},
		{ID: "x", Rank: Known[int64](2), Stream: true},
		{Rank: Known[int64](2), Stream: true},
		{ID: "y", Rank: Known[int64](5), Stream: true},
		{ID: "z", Rank: Known[int64](5)},
		{ID: "no rank", Stream: true},
		{ID: "odd", Rank: Known[int64](10), Stream: true},
		{ID: "odd", Rank: Known[int64](-1), Stream: true},
	}
	others := OthersIn(live, func(id string) bool { return id == "ours" }, time.Now())
	assert.Equal(t, RankCounts{2: 2, 5: 1}, others.Streamed)
	assert.Equal(t, RankCounts{5: 1}, others.Whole)
	assert.Equal(t, 2, others.Streamed.Lowest())
	assert.Equal(t, MaxRank+1, new(RankCounts).Lowest())

	streamed, whole := ranksOf(others, 6)
	assert.Equal(t, others.Streamed, streamed, "two more are there, of unknown rank")
	assert.Equal(t, others.Whole, whole)
	for count, want := range map[int64]RankCounts{4: {2: 2, 5: 1}, 3: {2: 1, 5: 1}, 2: {5: 1}, 1: {}, 0: {}} {
		streamed, whole = ranksOf(others, count)
		assert.Equal(t, want, streamed, "%d are left", count)
		assert.Equal(t, others.Whole, whole, "these never make way, so they stay")
	}
	assert.Equal(t, RankCounts{2: 2, 5: 1}, others.Streamed, "the report itself stays as it was")

	streamed, whole = (*Availability)(nil).OtherRanks()
	assert.Zero(t, streamed)
	assert.Zero(t, whole)
}

func TestOtherRanks_Age(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := NewAvailability(nil, false, 0)
		a.SetBackend(BackendState{At: time.Now(), Others: 1})
		a.SetOtherRanks(&OtherRanks{At: time.Now(), Streamed: RankCounts{2: 1}})
		time.Sleep(otherRanksMaxAge)
		streamed, _ := a.OtherRanks()
		assert.Equal(t, 1, streamed[2])
		time.Sleep(time.Millisecond)
		a.SetBackend(BackendState{At: time.Now(), Others: 1})
		streamed, _ = a.OtherRanks()
		assert.Zero(t, streamed, "the host no longer says who is there")
	})
}
