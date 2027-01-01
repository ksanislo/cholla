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

// The host's times are without its pauses, but those measured here are not.
func TestWithHostReport_Paused(t *testing.T) {
	t.Parallel()
	seconds, unknown := domain.Known[float64], domain.Maybe[float64]{}
	record := turnRecord("m", "s", 100, 10, 2, 5)
	record.TotalS, record.ReadMayWait, record.WriteTPS = 10, true, seconds(2)
	record.OutputTokens = domain.Known[int64](10)
	times := func(row domain.HostRequest) [5]domain.Maybe[float64] {
		got := withHostReport(&record, &row)
		assert.False(t, got.ReadMayWait)
		return [5]domain.Maybe[float64]{got.WaitS, got.ReadS, got.WriteS, got.PausedS, got.WriteTPS}
	}
	assert.Equal(t, [5]domain.Maybe[float64]{seconds(3), seconds(1), seconds(2), seconds(4), seconds(5)},
		times(domain.HostRequest{ReadS: seconds(1), WriteS: seconds(2), PausedS: seconds(4)}))
	assert.Equal(t, [5]domain.Maybe[float64]{record.WaitS, unknown, unknown, seconds(4), unknown},
		times(domain.HostRequest{ReadS: seconds(1), PausedS: seconds(4)}), "the pause would count twice")
	assert.Equal(t, [5]domain.Maybe[float64]{record.WaitS, unknown, unknown, seconds(4), seconds(25)},
		times(domain.HostRequest{TPS: seconds(25), PausedS: seconds(4)}), "the host's speed is without them")
}

func TestWithHostReport_WriteSpeed(t *testing.T) {
	t.Parallel()
	seconds, unknown := domain.Known[float64], domain.Maybe[float64]{}
	// 100 tokens, 30 s after the first one, 20 s of them paused.
	log := NewRequestLog()
	progress := beginAt(log, 40*time.Second, "a")
	host := saguaro("s")
	host.Availability = domain.NewAvailability(nil, false, 0)
	host.Availability.SetBackend(domain.BackendState{PriorityRange: []int{0, 9}, At: time.Now()})
	progress.Attempt(host, "m")
	progress.NoteFirstToken(time.Now().Add(-30 * time.Second))
	progress.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Output: domain.Known[int64](100)})
	log.Finish(progress, answered)
	record := log.Recent(nil, 1)[0]
	assert.True(t, record.WriteMayPause)
	assert.InDelta(t, 30, record.WriteS.Value, 1)
	assert.Equal(t, unknown, record.WriteTPS)
	record.TotalS = 40

	unmarked := record
	unmarked.WriteMayPause, unmarked.WriteTPS = false, seconds(3.3)
	for name, tt := range map[string]struct {
		record  domain.RequestRecord
		row     domain.HostRequest
		tps     float64
		may     bool
		unknown bool
	}{
		"its own time":             {record: record, row: domain.HostRequest{WriteS: seconds(10), PausedS: seconds(20)}, tps: 10},
		"its time without a pause": {record: unmarked, row: domain.HostRequest{WriteS: seconds(10)}, tps: 10},
		"no pause":                 {record: record, row: domain.HostRequest{PausedS: seconds(0)}, tps: 100 / record.WriteS.Value},
		"only its speed":           {record: record, row: domain.HostRequest{TPS: seconds(7)}, tps: 7, may: true},
		"nothing about it":         {record: record, may: true, unknown: true},
	} {
		got := withHostReport(&tt.record, &tt.row)
		assert.Equal(t, tt.may, got.WriteMayPause, name)
		assert.Equal(t, tt.unknown, !got.WriteTPS.Known, name)
		assert.InDelta(t, tt.tps, got.WriteTPS.Value, 1e-6, name)
	}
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

func TestOwnRequests(t *testing.T) {
	t.Parallel()
	assert.Empty(t, (*RequestLog)(nil).OwnRequests("s"))
	log := NewRequestLog()
	running, ended, elsewhere := beginAt(log, time.Second, "a"), beginAt(log, time.Second, "b"), beginAt(log, time.Second, "c")
	beginAt(log, time.Second, "waits here")
	running.Attempt(saguaro("s"), "m")
	ended.Attempt(saguaro("s"), "m")
	elsewhere.Attempt(saguaro("t"), "m")
	log.Finish(ended, answered)
	want := map[string]struct{}{running.HostID(): {}, ended.HostID(): {}}
	assert.Equal(t, want, log.OwnRequests("s"), "the host may list one that has just ended")
}

// All of the prompt reused and hardly any time for it, while half a minute is missing.
func TestWithHostReport_ReadingContradictsTime(t *testing.T) {
	t.Parallel()
	seconds, count := domain.Known[float64], domain.Known[int64]
	record := turnRecord("m", "s", 40_000, 40_000, 40, 10)
	row := domain.HostRequest{
		Prompt: count(40_000), Reused: count(40_000), ReadS: seconds(0.1), WriteS: seconds(10),
		WaitS: seconds(5), FirstTokenS: seconds(35), PausedS: seconds(0),
	}
	record.TotalS, record.PromptTokens = 50, count(40_000)
	got := withHostReport(&record, &row)
	assert.False(t, got.UncachedTokens().Known)
	assert.Equal(t, classUnknown, classOf(got))
	assert.Equal(t, seconds(30), got.ReadS)
	assert.Equal(t, seconds(10), got.WaitS)
	assert.True(t, got.ReadMayWait, "others ran in that time as well")

	row.FirstTokenS = seconds(6)
	got = withHostReport(&record, &row)
	assert.Equal(t, count(0), got.UncachedTokens(), "it really had all of it")
	assert.Equal(t, seconds(0.1), got.ReadS)
}

func TestLiveView_WaitsFor(t *testing.T) {
	t.Parallel()
	log := NewRequestLog()
	progress := beginAt(log, time.Second, "a")
	shown := func() *domain.WaitFor {
		live := log.Live(nil)
		require.Len(t, live, 1)
		return live[0].WaitsFor
	}
	assert.Nil(t, shown())
	until := time.Now().Add(time.Minute)
	progress.WaitFor(&domain.WaitFor{Host: "a", Model: "small", Until: until})
	assert.Equal(t, &domain.WaitFor{Host: "a", Model: "small", Until: until}, shown())
	progress.WaitFor(nil)
	assert.Nil(t, shown())
	progress.WaitFor(&domain.WaitFor{Host: "a"})
	progress.Attempt(saguaro("a"), "big")
	assert.Nil(t, shown(), "it has its place")
	(*domain.RequestProgress)(nil).WaitFor(nil)
}
