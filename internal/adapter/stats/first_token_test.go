package stats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// firstTokenRecord is a request that ended readS seconds after the host began with it, having
// read uncached tokens, with others running beside it.
func firstTokenRecord(model, host string, uncached, read, wait float64, others float64) domain.RequestRecord {
	record := turnRecord(model, host, int64(uncached), 10, read, 1)
	record.WaitS, record.OthersRunning = domain.Known(wait), domain.Known(others)
	record.PromptTokens = domain.Known(int64(uncached)) // nothing of it was cached
	record.CachedTokens = domain.Known(int64(0))
	record.Ended = time.Now()
	return record
}

// settled gives a log the records as if they had all just ended.
func settled(records ...domain.RequestRecord) *RequestLog {
	log := NewRequestLog()
	for i := range records {
		log.settle(&records[i])
	}
	return log
}

// soonest is what a log says a turn would take to its first token, and nothing when it does
// not know.
func soonest(log *RequestLog, model, host string, prompt, busy int64, held bool) float64 {
	seconds, _ := log.FirstToken(model, host, prompt, busy, held)
	return seconds
}

func TestFirstToken_TheQuickerHostWins(t *testing.T) {
	t.Parallel()
	// Both read the same prompt. One does it in a tenth of the time of the other.
	records := append(
		repeated(firstTokenRecord("m", "fast", 1000, 0.1, 0.05, 1), 6),
		repeated(firstTokenRecord("m", "slow", 1000, 1.0, 0.05, 1), 6)...)
	log := settled(records...)

	fast, samples := log.FirstToken("m", "fast", 1000, 1, false)
	slow, _ := log.FirstToken("m", "slow", 1000, 1, false)
	require.Equal(t, 6, samples)
	assert.Less(t, fast, slow)
	// 1000 tokens at 10 000 a second, and the wait of a host with one other running.
	assert.InDelta(t, 0.1+0.05, fast, 1e-9)
	assert.InDelta(t, 1+0.05, slow, 1e-9)
}

func TestFirstToken_TooLittleMeasured(t *testing.T) {
	t.Parallel()
	log := settled(repeated(firstTokenRecord("m", "a", 1000, 0.1, 0, 0), minEstimateSamples-1)...)
	seconds, samples := log.FirstToken("m", "a", 1000, 0, false)
	assert.Zero(t, seconds)
	assert.Zero(t, samples)
	assert.Zero(t, soonest(log, "m", "b", 1000, 0, false), "a host without any")
	assert.Zero(t, soonest(log, "x", "a", 1000, 0, false), "a model without any")
	assert.Zero(t, soonest(nil, "m", "a", 1, 0, false))

	log = settled(repeated(firstTokenRecord("m", "a", 1000, 0.1, 0, 0), minEstimateSamples)...)
	seconds, samples = log.FirstToken("m", "a", 1000, 0, false)
	assert.Greater(t, seconds, 0.0)
	assert.Equal(t, minEstimateSamples, samples)
}

// A host that never says how long it read cannot be judged, and is not.
func TestFirstToken_UnknownReadingSpeed(t *testing.T) {
	t.Parallel()
	quiet := firstTokenRecord("m", "a", 1000, 0.1, 0, 0)
	quiet.ReadS, quiet.ReadMayWait = domain.Maybe[float64]{}, true
	log := settled(repeated(quiet, 10)...)
	assert.Zero(t, soonest(log, "m", "a", 1000, 0, false), "a reading that may be waiting says nothing about speed")
}

// What a host took when it was as busy as now is what the next one should expect.
func TestFirstToken_BusyHostWaitsLonger(t *testing.T) {
	t.Parallel()
	records := append(
		repeated(firstTokenRecord("m", "free", 1000, 0.1, 0.01, 0), 6),
		repeated(firstTokenRecord("m", "busy", 1000, 0.1, 3, 4), 6)...)
	log := settled(records...)

	free, _ := log.FirstToken("m", "free", 1000, 0, false)
	busy, _ := log.FirstToken("m", "busy", 1000, 4, false)
	assert.InDelta(t, 0.11, free, 1e-9)
	assert.InDelta(t, 3.1, busy, 1e-9)

	// It has not been measured that busy, so the waits of all of them stand in.
	above, _ := log.FirstToken("m", "busy", 1000, 9, false)
	assert.InDelta(t, 3.1, above, 1e-9)

	unknown := firstTokenRecord("m", "some", 1000, 0.1, 2, 0)
	unknown.OthersRunning = domain.Maybe[float64]{}
	anywhere, _ := settled(repeated(unknown, 6)...).FirstToken("m", "some", 1000, 0, false)
	assert.InDelta(t, 2.1, anywhere, 1e-9)
}

// A chat that the host has seen costs only what it has not read yet.
func TestFirstToken_CachedPrompt(t *testing.T) {
	t.Parallel()
	cached := firstTokenRecord("m", "home", 100, 0.1, 0.01, 0)
	cached.PromptTokens, cached.CachedTokens = domain.Known(int64(2000)), domain.Known(int64(1900))
	fresh := firstTokenRecord("m", "other", 1900, 0.1, 0.01, 0)
	log := settled(append(repeated(cached, 6), repeated(fresh, 6)...)...)

	home, _ := log.FirstToken("m", "home", 2000, 0, true)
	other, _ := log.FirstToken("m", "other", 2000, 0, false)
	assert.InDelta(t, 0.1+0.01, home, 1e-9, "only the last 100 tokens are read there")
	assert.InDelta(t, 2000.0/19000.0+0.01, other, 1e-9)

	// A chat that the host has never seen is read in full, however much of the prompts of
	// other chats it has read there.
	stranger, _ := log.FirstToken("m", "home", 2000, 0, false)
	assert.InDelta(t, 2.0+0.01, stranger, 1e-9, "the host has not read this chat")

	// Without a prompt of its own the usual one of that host stands in.
	usual, _ := log.FirstToken("m", "home", 0, 0, false)
	assert.InDelta(t, 0.1+0.01, usual, 1e-9)
}

// The measurements are of the last ten minutes only.
func TestFirstToken_Stale(t *testing.T) {
	t.Parallel()
	gap := settled()
	gap.speeds[speedKey{"m", "a"}] = &hostSpeed{at: time.Now().Add(-2 * speedWindow), count: 6}
	assert.Zero(t, soonest(gap, "m", "a", 1000, 0, false), "nothing has run there for a long while")

	// Once it runs again the count begins anew, so five are needed before it is trusted.
	record := firstTokenRecord("m", "a", 1000, 0.1, 0, 0)
	again := settled()
	again.speeds[speedKey{"m", "a"}] = &hostSpeed{at: time.Now().Add(-2 * speedWindow), count: 6}
	for range minEstimateSamples - 1 {
		again.settle(&record)
	}
	assert.Zero(t, soonest(again, "m", "a", 1000, 0, false), "the count began again with the gap")
	again.settle(&record)
	assert.Greater(t, soonest(again, "m", "a", 1000, 0, false), 0.0)
}

func TestFirstToken_ThingsThatSayNothing(t *testing.T) {
	t.Parallel()
	refused := domain.RequestRecord{Model: "m", Host: "a", End: domain.EndRefused}
	failed := firstTokenRecord("m", "a", 1000, 0.1, 0, 0)
	failed.End = domain.EndError
	log := settled(refused, failed)
	assert.Zero(t, soonest(log, "m", "a", 1000, 0, false), "neither says how long a turn took")

	blank := domain.RequestRecord{Model: "m", End: domain.EndAnswer}
	assert.Zero(t, soonest(settled(blank), "m", "", 1000, 0, false), "a request that no host got")
}
