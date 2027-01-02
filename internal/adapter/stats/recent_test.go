package stats

import (
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// A turn that began at the start of the bubble and ends after readS of reading and writeS of
// writing, with the given answer facts.
func recentTurn(log *RequestLog, id, endpoint string, answer domain.AnswerFacts, readS, writeS time.Duration) *domain.RequestProgress {
	p := log.Begin(domain.RequestAbout{Started: time.Now(), ID: id, Model: "m"}, domain.StickyAffinity{})
	p.Attempt(host(endpoint), "m")
	if readS > 0 {
		time.Sleep(readS)
		p.Answering(200, true)
		p.NoteFirstToken(time.Now())
	}
	p.NoteAnswer(answer)
	if writeS > 0 {
		time.Sleep(writeS)
	}
	log.Finish(p, answered)
	return p
}

// The window slides, the cached part of a prompt does not count, the rates are sums over the
// window and not means of means, and a turn without numbers still counts.
func TestRecentPerf(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := NewRequestLog()
		assert.Nil(t, log.RecentPerf("box-1", ""), "nothing is known of an endpoint no request has reached")

		recentTurn(log, "one", "box-1", domain.AnswerFacts{
			End: domain.EndAnswer, Prompt: domain.Known[int64](1000), Cached: domain.Known[int64](900),
			Output: domain.Known[int64](300), ReadS: domain.Known(1.0),
		}, 2*time.Second, 3*time.Second)

		perf := log.RecentPerf("box-1", "")
		require.NotNil(t, perf)
		assert.Equal(t, 5, perf.WindowS, "since the start, where that is less than the window")
		assert.Equal(t, 1, perf.Turns)
		assert.InDelta(t, 12, perf.TurnsPerMin, 0.01, "one turn in five seconds")
		require.NotNil(t, perf.ReadTPS)
		assert.InDelta(t, 100, *perf.ReadTPS, 0.01, "1000 read minus 900 cached, over the second of reading")
		require.NotNil(t, perf.WriteTPS)
		assert.InDelta(t, 100, *perf.WriteTPS, 0.01)
		require.NotNil(t, perf.TotalWriteTPS)
		assert.InDelta(t, 60, *perf.TotalWriteTPS, 0.01, "300 tokens over the five seconds since the start")
		require.NotNil(t, perf.Last)
		assert.InDelta(t, 100, perf.Last.ReadTPS.Value, 0.01)
		assert.InDelta(t, 100, perf.Last.WriteTPS.Value, 0.01)

		// Two more answers, the second slow: the rates are the sums over the window, not
		// the mean of the three, and the total says what the endpoint wrote in all.
		recentTurn(log, "two", "box-1", domain.AnswerFacts{
			End: domain.EndAnswer, Prompt: domain.Known[int64](1000), Cached: domain.Known[int64](900),
			Output: domain.Known[int64](100), ReadS: domain.Known(1.0),
		}, time.Second, time.Second)
		recentTurn(log, "three", "box-1", domain.AnswerFacts{
			End: domain.EndAnswer, Prompt: domain.Known[int64](1000), Cached: domain.Known[int64](900),
			Output: domain.Known[int64](100), ReadS: domain.Known(4.0),
		}, 4*time.Second, 4*time.Second)
		perf = log.RecentPerf("box-1", "")
		require.NotNil(t, perf)
		assert.Equal(t, 3, perf.Turns)
		assert.InDelta(t, 50, *perf.ReadTPS, 0.01, "300 tokens over 6s of reading, not (100+100+25)/3")
		require.NotNil(t, perf.WriteTPS)
		assert.InDelta(t, 62.5, *perf.WriteTPS, 0.01)
		require.NotNil(t, perf.TotalWriteTPS)
		assert.InDelta(t, 500/15.0, *perf.TotalWriteTPS, 0.01, "500 tokens over the 15s since the start")
		assert.InDelta(t, 12, perf.TurnsPerMin, 0.01)
		require.NotNil(t, perf.Last)
		assert.InDelta(t, 25, perf.Last.ReadTPS.Value, 0.01, "the last speed is the newest one")
		assert.InDelta(t, 25, perf.Last.WriteTPS.Value, 0.01)

		// A turn that ended with an answer but no numbers counts as a turn and measures
		// nothing: no rate, and no last speed.
		fresh := NewRequestLog()
		recentTurn(fresh, "four", "box-2", domain.AnswerFacts{End: domain.EndAnswer}, 0, 0)
		perf = fresh.RecentPerf("box-2", "")
		require.NotNil(t, perf)
		assert.Equal(t, 1, perf.Turns)
		assert.Nil(t, perf.ReadTPS, "never 0 tok/s for not measured")
		assert.Nil(t, perf.WriteTPS)
		assert.Nil(t, perf.Last)

		// The window slides: the turn is gone from it, the last speed stays with its age.
		time.Sleep(RecentWindow + time.Minute)
		perf = log.RecentPerf("box-1", "")
		require.NotNil(t, perf)
		assert.Equal(t, 0, perf.Turns)
		assert.Nil(t, perf.ReadTPS)
		require.NotNil(t, perf.Last)
		assert.True(t, time.Since(perf.Last.At) > RecentWindow, "the last speed says how old it is")

		// A start after a restart knows nothing, until a request ends.
		assert.Nil(t, NewRequestLog().RecentPerf("box-1", ""))
	})
}

// A write shorter than minWriteTime says nothing about speed, so it measures nothing here either.
func TestRecentPerf_FastWriteMeasuresNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := NewRequestLog()
		recentTurn(log, "one", "box-1", domain.AnswerFacts{
			End: domain.EndAnswer, Output: domain.Known[int64](3),
		}, 0, 20*time.Millisecond)

		perf := log.RecentPerf("box-1", "")
		require.NotNil(t, perf)
		assert.Equal(t, 1, perf.Turns)
		assert.Nil(t, perf.WriteTPS, "3 tokens in 20ms would read as 150 tok/s")
		assert.Nil(t, perf.TotalWriteTPS)
		assert.Nil(t, perf.Last)
	})
}

// The buckets are bounded by the number of hosts and the window, even where nobody ever reads
// the numbers, so a node that serves traffic with the dashboard shut lets them slide out.
func TestRecentPerf_BucketsArePruned(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := NewRequestLog()
		for i := range 600 {
			recentTurn(log, "t"+strconv.Itoa(i), "box-1", domain.AnswerFacts{End: domain.EndAnswer}, 0, 0)
			time.Sleep(time.Second)
		}

		log.mu.Lock()
		buckets := len(log.recent[recentKey{host: "box-1"}].buckets)
		log.mu.Unlock()
		assert.LessOrEqual(t, buckets, int(RecentWindow.Seconds())/recentBucketS+1,
			"six buckets a minute for ten minutes would be 600")
	})
}

// A request that went through a link has its own line, under the machine that answered.
func TestRecentPerf_Behind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := NewRequestLog()
		p := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "one", Model: "m"}, domain.StickyAffinity{})
		p.Attempt(&domain.Endpoint{Name: "north", Peer: true}, "m")
		p.NotePeerAnswer("box-a", "real")
		p.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Prompt: domain.Known[int64](10), Output: domain.Known[int64](5)})
		log.Finish(p, answered)

		assert.Nil(t, log.RecentPerf("north", ""), "the link itself gets no line")
		assert.NotNil(t, log.RecentPerf("north", "box-a"))
		assert.Nil(t, log.RecentPerf("north", "box-b"))
	})
}

// What others send to a Saguaro directly counts where its list of requests tells of it, each
// request once: the ones this process sent carry its mark and are left to where they end.
func TestRecentPerf_ForeignRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := NewRequestLog()
		ours := domain.NewRequestProgress(domain.RequestAbout{ID: "r"})
		ours.Attempt(&domain.Endpoint{Name: "box-1", Type: domain.ProfileSaguaro}, "m")
		own := ours.HostID()
		require.NotEmpty(t, own)
		require.True(t, domain.IsOwnAttempt(own))

		log.NoteForeignRequests("box-1", []domain.HostRequest{
			{ID: own, Finish: "stop", Prompt: domain.Known[int64](999), Output: domain.Known[int64](999)},
			{ID: "theirs", Finish: "stop", Prompt: domain.Known[int64](500), Reused: domain.Known[int64](100), ReadS: domain.Known(2.0), Output: domain.Known[int64](80), TPS: domain.Known(20.0)},
		})

		perf := log.RecentPerf("box-1", "")
		require.NotNil(t, perf)
		assert.Equal(t, 1, perf.Turns, "our own request is not counted here")
		require.NotNil(t, perf.ReadTPS)
		assert.InDelta(t, 200, *perf.ReadTPS, 0.01, "400 unread tokens over 2s")
		require.NotNil(t, perf.WriteTPS)
		assert.InDelta(t, 20, *perf.WriteTPS, 0.01)
		require.NotNil(t, perf.Last)

		// A row with nothing in it counts the turn and measures nothing.
		log.NoteForeignRequests("box-1", []domain.HostRequest{{ID: "another", Finish: "stop"}})
		perf = log.RecentPerf("box-1", "")
		assert.Equal(t, 2, perf.Turns)
	})
}
