package stats

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// turnRecord is a finished turn: a prompt of which half was cached, read in read seconds,
// and output tokens written in write seconds.
func turnRecord(model, host string, uncached, output int64, read, write float64) domain.RequestRecord {
	return domain.RequestRecord{
		Model: model, Host: host, End: domain.EndAnswer, TotalS: read + write, WaitS: domain.Known(0.0),
		PromptTokens: domain.Known(2 * uncached), CachedTokens: domain.Known(uncached), OutputTokens: domain.Known(output),
		ReadS: domain.Known(read), WriteS: domain.Known(write), WriteTPS: domain.Known(float64(output) / write),
	}
}

func logOf(records ...domain.RequestRecord) *RequestLog {
	log := NewRequestLog()
	for i := range records {
		log.file(endedRequest{record: &records[i]})
	}
	return log
}

func TestSummaries(t *testing.T) {
	t.Parallel()
	first := turnRecord("Big", "a", 1000, 100, 1, 10)
	first.Chat, first.Task = "c1", "coding"
	second := turnRecord("big", "a", 3000, 300, 1, 20)
	second.Chat, second.Task, second.End = "c1", "coding", domain.EndToolCall
	long := turnRecord("Big", "a", 70_000, 200, 50, 10)
	long.Chat = "c2"
	silent := domain.RequestRecord{Model: "Big", Host: "a", End: domain.EndAnswer, TotalS: 9}
	failed := turnRecord("Big", "a", 1000, 1, 500, 500)
	failed.End, failed.Chat = domain.EndError, "c1"
	gone := turnRecord("Big", "a", 1000, 1, 500, 500)
	gone.End = domain.EndClientGone
	waited := domain.RequestRecord{Model: "Big", Task: "coding", End: domain.EndClientGone, TotalS: 30}

	got := logOf(first, second, long, silent, failed, gone, waited, turnRecord("Big", "b", 10, 10, 1, 1)).Summaries(nil)
	require.Len(t, got.Models, 2)
	a := got.Models[0]
	assert.Equal(t, [2]string{"Big", "a"}, [2]string{a.Model, a.Host})
	assert.Equal(t, 6, a.Count)
	assert.Equal(t, map[domain.RequestEnd]int{domain.EndAnswer: 3, domain.EndToolCall: 1, domain.EndError: 1, domain.EndClientGone: 1}, a.Ends)
	assert.Equal(t, 4, a.TurnS.Samples, "failed and aborted turns say nothing about speed")
	assert.InDelta(t, (11+21+60+9)/4.0, a.TurnS.Mean, 1e-9)
	assert.InDelta(t, 16, a.TurnS.Median, 1e-9)
	assert.InDelta(t, 21+0.7*39, a.TurnS.P90, 1e-9)
	assert.Equal(t, 3, a.OutputTokens.Samples, "the answer without usage is left out, not counted as 0")
	assert.InDelta(t, 200, a.OutputTokens.Mean, 1e-9)
	assert.InDelta(t, 74_000/52.0, a.ReadTPS.Value, 1e-9)
	assert.InDelta(t, 600/40.0, a.WriteTPS.Value, 1e-9)
	assert.InDelta(t, 1.5, a.TurnsPerChat.Mean, 1e-9)
	assert.InDelta(t, (32+60)/2.0, a.ChatS.Mean, 1e-9)

	classes := map[string]int{}
	for _, class := range a.Classes {
		classes[class.Class] = class.Count
	}
	assert.Equal(t, map[string]int{classSmall: 4, classLarge: 1, classUnknown: 1}, classes)
	assert.InDelta(t, 2000, a.Classes[0].ReadTPS.Value, 1e-9)

	require.Len(t, got.Tasks, 1)
	assert.Equal(t, "coding", got.Tasks[0].Task)
	assert.Equal(t, 3, got.Tasks[0].Count, "with the one that never got to a host")
	assert.Equal(t, 2, got.Tasks[0].TurnS.Samples)
}

func TestSummaries_OfOneClient(t *testing.T) {
	t.Parallel()
	mine, other := turnRecord("m", "a", 10, 10, 1, 1), turnRecord("m", "a", 10, 90, 1, 1)
	mine.Client, other.Client = "alice", "bob"
	alice := "alice"
	got := logOf(mine, other).Summaries(&alice)
	require.Len(t, got.Models, 1)
	assert.Equal(t, 1, got.Models[0].Count)
	assert.InDelta(t, 10, got.Models[0].OutputTokens.Mean, 1e-9)
}

func TestKeptSummaries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		add := func(log *RequestLog, client string) {
			record := turnRecord("m", "a", 10, 10, 1, 1)
			record.Client = client
			log.file(endedRequest{record: &record})
		}
		log, alice, empty := NewRequestLog(), "alice", ""
		add(log, alice)
		assert.Equal(t, 1, log.KeptSummaries(nil).Kept)
		add(log, alice)
		add(log, "bob")
		assert.Equal(t, 1, log.KeptSummaries(nil).Kept, "worked out a moment ago")
		assert.Equal(t, 2, log.KeptSummaries(&alice).Kept, "nobody gets the result of another")
		assert.Zero(t, log.KeptSummaries(&empty).Kept, "a client without a name is not everybody")
		time.Sleep(summaryAge)
		assert.Equal(t, 3, log.KeptSummaries(nil).Kept)
		assert.Len(t, log.summaries, 1, "old results are dropped")
	})
}

func TestClassOf(t *testing.T) {
	t.Parallel()
	for uncached, want := range map[int64]string{0: classSmall, 7999: classSmall, 8000: classMedium, 64_000: classMedium, 64_001: classLarge} {
		record := turnRecord("m", "a", uncached, 1, 1, 1)
		assert.Equal(t, want, classOf(&record), uncached)
	}
}

func BenchmarkSummaries(b *testing.B) {
	log := NewRequestLog()
	for i := range maxRequestRecords {
		record := turnRecord(string(rune('a'+i%10)), "h", int64(i), 100, 1, 2)
		record.Started = time.Now()
		log.file(endedRequest{record: &record})
	}
	for b.Loop() {
		log.Summaries(nil)
	}
}

// Some versions of Saguaro say of a request that stepped aside while its prompt was read that
// all of it was cached and nothing was read. That must not look like a very fast host.
func TestSummaries_ReadingThatWasLost(t *testing.T) {
	t.Parallel()
	lost := turnRecord("m", "a", 60_000, 10, 0.001, 1)
	lost.CachedTokens, lost.PausedS, lost.TotalS = lost.PromptTokens, domain.Known(8.0), 40
	log := logOf(append(repeated(lost, 10), repeated(turnRecord("m", "a", 1000, 10, 2, 1), 5)...)...)
	assert.InDelta(t, 500, log.Summaries(nil).Models[0].ReadTPS.Value, 1e-9)
	assert.False(t, logOf(repeated(lost, 10)...).Summaries(nil).Models[0].ReadTPS.Known)
}
