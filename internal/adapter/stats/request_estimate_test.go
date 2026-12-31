package stats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func repeated(record domain.RequestRecord, n int) []domain.RequestRecord {
	records := make([]domain.RequestRecord, n)
	for i := range records {
		records[i] = record
	}
	return records
}

func TestEstimateTurn_OneModelOnTwoHosts(t *testing.T) {
	t.Parallel()
	// The fast host reads 1000 tok/s and writes 100, the slow one 500 and 20. The model
	// happened to say 200 tokens on one and 400 on the other: 300 a turn, wherever it runs.
	records := append(repeated(turnRecord("M", "fast", 2000, 200, 2, 2), 6), repeated(turnRecord("m", "slow", 1000, 400, 2, 20), 6)...)
	log := logOf(records...)

	fast, slow := log.EstimateTurn("m", "fast", 5000, 4*time.Second), log.EstimateTurn("M", "slow", 5000, 0)
	assert.Equal(t, 6, fast.Samples)
	assert.InDelta(t, 4+5+3, fast.Seconds.Value, 1e-9)
	assert.InDelta(t, 0+10+15, slow.Seconds.Value, 1e-9)
	assert.InDelta(t, 3, log.EstimateTurn("m", "fast", 0, 0).Seconds.Value, 1e-9, "all of the prompt is cached")

	models := log.Summaries(nil).Models
	require.Len(t, models, 2)
	assert.InDelta(t, 1.5+3, models[0].Estimate.Seconds.Value, 1e-9, "for the model's usual prompt of 1500")
	assert.InDelta(t, 3+15, models[1].Estimate.Seconds.Value, 1e-9)
}

// Fewer tokens can beat more tokens per second.
func TestEstimateTurn_IsNotAboutTokensPerSecond(t *testing.T) {
	t.Parallel()
	log := logOf(append(repeated(turnRecord("wordy", "a", 1000, 3000, 1, 30), 5), repeated(turnRecord("brief", "a", 1000, 900, 1, 18), 5)...)...)
	wordy, brief := log.EstimateTurn("wordy", "a", 1000, 0), log.EstimateTurn("brief", "a", 1000, 0)
	assert.Greater(t, wordy.Seconds.Value, brief.Seconds.Value)
}

func TestEstimateTurn_Unknown(t *testing.T) {
	t.Parallel()
	failed := turnRecord("m", "a", 10, 10, 1, 1)
	failed.End = domain.EndError
	silent := turnRecord("m", "a", 10, 10, 1, 1)
	silent.CachedTokens = domain.Maybe[int64]{}
	records := append(repeated(turnRecord("m", "a", 10, 10, 1, 1), minEstimateSamples-1), repeated(failed, 10)...)
	log := logOf(append(records, repeated(turnRecord("m", "b", 10, 10, 1, 1), 10)...)...)

	assert.Equal(t, TurnEstimate{Samples: minEstimateSamples - 1}, log.EstimateTurn("m", "a", 100, 0), "few samples")
	assert.True(t, log.EstimateTurn("m", "b", 100, 0).Seconds.Known)
	assert.Equal(t, TurnEstimate{}, log.EstimateTurn("m", "c", 100, 0), "a host without any")
	assert.Equal(t, TurnEstimate{}, log.EstimateTurn("x", "a", 100, 0), "a model without any")

	log = logOf(repeated(silent, 10)...)
	assert.False(t, log.EstimateTurn("m", "a", 100, 0).Seconds.Known, "how fast it reads is not known")
	assert.True(t, log.EstimateTurn("m", "a", 0, 0).Seconds.Known, "nor needed")
	assert.Nil(t, log.Summaries(nil).Models[0].Estimate)
	assert.Equal(t, TurnEstimate{}, (*RequestLog)(nil).EstimateTurn("m", "a", 1, 0))
}

// A host that queues requests without saying so looks like one that reads slowly.
func TestEstimateTurn_ReadingThatMayBeWaiting(t *testing.T) {
	t.Parallel()
	queued := turnRecord("m", "a", 1000, 10, 60, 1)
	queued.ReadMayWait = true
	log := logOf(repeated(queued, 10)...)
	model := log.Summaries(nil).Models[0]
	assert.False(t, model.ReadTPS.Known)
	assert.False(t, model.Estimate.Seconds.Known)
	assert.True(t, model.WriteTPS.Known)
	assert.Equal(t, 10, model.TurnS.Samples, "the turn did take that long")

	log = logOf(append(repeated(queued, 10), repeated(turnRecord("m", "a", 1000, 10, 2, 1), 5)...)...)
	assert.InDelta(t, 500, log.Summaries(nil).Models[0].ReadTPS.Value, 1e-9)
}
