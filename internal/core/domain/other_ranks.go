package domain

import (
	"slices"
	"time"
)

// otherRanksMaxAge is how long a backend's word about the ranks there counts. It is asked every
// two seconds, and may miss a turn.
const otherRanksMaxAge = 5 * time.Second

// RankCounts counts requests by rank.
type RankCounts [MaxRank + 1]int

// Lowest returns the lowest rank that is there, or one above MaxRank if none is.
func (r *RankCounts) Lowest() int {
	if i := slices.IndexFunc(r[:], func(count int) bool { return count > 0 }); i >= 0 {
		return i
	}
	return len(r)
}

// OtherRanks is which ranks a backend's requests have that did not come through this Olla.
type OtherRanks struct {
	At       time.Time
	Streamed RankCounts
	Whole    RankCounts // answered in one piece, or not known to be streamed
}

// OthersIn sorts the live requests of a host by rank, without those that are ours. One whose
// rank is not said is left out.
func OthersIn(live []HostRequest, ours func(id string) bool, at time.Time) *OtherRanks {
	others := &OtherRanks{At: at}
	for i := range live {
		row := &live[i]
		if !row.Rank.Known || row.Rank.Value < 0 || row.Rank.Value > MaxRank || ours(row.ID) {
			continue
		}
		of := &others.Whole
		if row.Stream {
			of = &others.Streamed
		}
		of[row.Rank.Value]++
	}
	return others
}

// SetOtherRanks records what a backend says about the ranks of others, or nil for nothing.
func (a *Availability) SetOtherRanks(ranks *OtherRanks) {
	if a != nil {
		a.otherRanks.Store(ranks)
	}
}

// OtherRanks returns the ranks of the requests that Others counts, as far as they are known.
// The two are not read at the same moment. If there are more ranks than requests, the lowest
// ones are left out, so that nobody counts on one to make way that has ended.
func (a *Availability) OtherRanks() (streamed, whole RankCounts) {
	if a == nil {
		return streamed, whole
	}
	known := a.otherRanks.Load()
	if known == nil || time.Since(known.At) > otherRanksMaxAge {
		return streamed, whole
	}
	streamed, whole = known.Streamed, known.Whole
	total := -int(a.Others())
	for rank := range streamed {
		total += streamed[rank] + whole[rank]
	}
	for rank := range streamed {
		fewer := min(max(0, total), streamed[rank])
		streamed[rank] -= fewer
		total -= fewer
	}
	return streamed, whole
}
