package stats

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func saguaro(name string) *domain.Endpoint {
	return &domain.Endpoint{Name: name, Type: domain.ProfileSaguaro}
}

func beginAt(log *RequestLog, ago time.Duration, client string) *domain.RequestProgress {
	return log.Begin(domain.RequestAbout{Started: time.Now().Add(-ago), ID: client + "-1", Client: client}, domain.StickyAffinity{})
}

func TestNoteHostRequests_Live(t *testing.T) {
	t.Parallel()
	log := NewRequestLog()
	state := func() LiveRequest {
		live := log.Live(nil)
		require.Len(t, live, 1)
		return live[0]
	}
	progress := beginAt(log, time.Second, "a")
	assert.Equal(t, stateWaiting, state().State)
	assert.Empty(t, state().Host)
	assert.False(t, log.ExpectsNews("s"))

	progress.Attempt(saguaro("s"), "m")
	assert.Equal(t, stateRunning, state().State)
	assert.True(t, log.ExpectsNews("s"))
	assert.False(t, log.ExpectsNews("other"))
	for _, pair := range [][2]string{{"queued", stateWaiting}, {"reading", stateReading}, {"writing", stateWriting}, {"paused", statePaused}} {
		said, want := pair[0], pair[1]
		log.NoteHostRequests("s", domain.HostRequests{Live: []domain.HostRequest{
			{ID: "somebody", State: "paused"}, {ID: progress.HostID(), State: said, Prompt: domain.Known[int64](9), TPS: domain.Known(3.5)},
		}})
		assert.Equal(t, want, state().State)
		assert.Equal(t, domain.Known[int64](9), state().PromptTokens)
		assert.Equal(t, domain.Known(3.5), state().WriteTPS)
	}
	log.NoteHostRequests("other", domain.HostRequests{Live: []domain.HostRequest{{ID: progress.HostID(), State: "queued"}}})
	assert.Equal(t, statePaused, state().State, "only the host that has it may tell")

	// Another attempt makes the first host's word worthless.
	progress.Attempt(saguaro("t"), "m")
	assert.Equal(t, stateRunning, state().State)
	assert.False(t, state().PromptTokens.Known)
	log.Finish(progress, answered)
	assert.Empty(t, log.Live(nil))
}

func TestNoteHostRequests_Ended(t *testing.T) {
	t.Parallel()
	number, seconds := domain.Known[int64], domain.Known[float64]
	row := domain.HostRequest{
		Prompt: number(100), Reused: number(40), Output: number(50), Finish: "length", ReusedFrom: "ram",
		TPS: seconds(25), ReadS: seconds(3), WriteS: seconds(2), PausedS: seconds(1), Others: seconds(1.5),
	}
	for _, before := range []bool{true, false} { // the client may take the last bytes later than the host's report
		log := NewRequestLog()
		progress := beginAt(log, 10*time.Second, "a")
		progress.Attempt(saguaro("s"), "m")
		said := row
		said.ID = progress.HostID()
		report := domain.HostRequests{Ended: []domain.HostRequest{said, {ID: "somebody"}}}
		if before {
			log.NoteHostRequests("s", report)
			log.Finish(progress, answered)
		} else {
			log.Finish(progress, answered)
			assert.True(t, log.ExpectsNews("s"))
			log.NoteHostRequests("elsewhere", report)
			assert.True(t, log.ExpectsNews("s"))
			log.NoteHostRequests("s", report)
		}
		assert.False(t, log.ExpectsNews("s"))
		got := log.Recent(nil, 1)[0]
		assert.Equal(t, domain.EndTokenLimit, got.End)
		assert.Equal(t, [3]domain.Maybe[int64]{number(100), number(40), number(50)}, [3]domain.Maybe[int64]{got.PromptTokens, got.CachedTokens, got.OutputTokens})
		assert.Equal(t, [4]domain.Maybe[float64]{seconds(3), seconds(2), seconds(1), seconds(25)}, [4]domain.Maybe[float64]{got.ReadS, got.WriteS, got.PausedS, got.WriteTPS})
		assert.InDelta(t, got.TotalS-6, got.WaitS.Value, 1e-9, "what is left was spent waiting")
		assert.Equal(t, "ram", got.CachedFrom)
		assert.Equal(t, seconds(1.5), got.OthersRunning)
	}
}

func TestNoteHostRequests_AnswerComesFirst(t *testing.T) {
	t.Parallel()
	record := turnRecord("m", "s", 100, 10, 2, 2)
	record.ReadMayWait = true
	got := withHostReport(&record, &domain.HostRequest{Prompt: domain.Known[int64](1), Output: domain.Known[int64](1), ReadS: domain.Known(50.0), Finish: "error"})
	assert.Equal(t, record.PromptTokens, got.PromptTokens)
	assert.Equal(t, record.OutputTokens, got.OutputTokens)
	assert.Equal(t, record.ReadS, got.ReadS, "longer than the whole request")
	assert.True(t, got.ReadMayWait)
	assert.True(t, withHostReport(&record, &domain.HostRequest{WriteS: domain.Known(1.0)}).ReadMayWait, "only the writing was measured")
	assert.False(t, withHostReport(&record, &domain.HostRequest{ReadS: domain.Known(1.0)}).ReadMayWait)
	assert.Equal(t, domain.EndAnswer, got.End)
}

func TestAwaited_IsBounded(t *testing.T) {
	t.Parallel()
	log := newRequestLog(10)
	for i := range 3 * maxAwaited {
		progress := beginAt(log, 0, strconv.Itoa(i))
		progress.Attempt(saguaro("s"), "m")
		log.Finish(progress, answered)
	}
	assert.LessOrEqual(t, len(log.awaited), maxAwaited)
	for id, awaited := range log.awaited {
		log.NoteHostRequests("s", domain.HostRequests{Ended: []domain.HostRequest{{ID: id, Prompt: domain.Known[int64](77)}}})
		assert.NotEqual(t, domain.Known[int64](77), awaited.record.PromptTokens, "a record is replaced, not changed")
	}
	for _, record := range log.records(nil) {
		assert.False(t, record.PromptTokens.Known, "those reported had given up their place long before")
	}
}
