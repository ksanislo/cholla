package stats

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

var answered = domain.RequestOutcome{Status: 200}

// turnOf is the affinity of a chat's n-th turn, as recognised by its history.
func turnOf(chat string, n int) domain.StickyAffinity {
	key := func(n int) string { return fmt.Sprintf("conv:%s:%d", chat, n) }
	lookup := []string{}
	for i := n - 1; i > 0; i-- {
		lookup = append(lookup, key(i))
	}
	return domain.StickyAffinity{Key: key(n), Tags: []string{"t"}, Lookup: lookup}
}

func host(name string) *domain.Endpoint { return &domain.Endpoint{Name: name} }

func TestRequestLog_BoundedMemory(t *testing.T) {
	const requests = 100_000
	log := NewRequestLog()
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	long := strings.Repeat("name", 1000)
	for i := range requests {
		id := strconv.Itoa(i)
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: id, Model: long + id, Client: "a"}, turnOf(id, 1))
		progress.Attempt(host("h"), long+id)
		log.Finish(progress, answered)
	}
	grown := int64(heap()) - int64(before)
	assert.Empty(t, log.live)
	assert.Len(t, log.ended, maxRequestRecords)
	assert.LessOrEqual(t, len(log.chats), maxRequestRecords)
	assert.Less(t, grown, int64(40<<20), "with names of the greatest length")
	records := log.records(nil)
	assert.Equal(t, strconv.Itoa(requests-1), records[len(records)-1].ID)
	assert.Equal(t, strconv.Itoa(requests-maxRequestRecords), records[0].ID, "the oldest go first")
	assert.Equal(t, strconv.Itoa(requests-1), log.Recent(nil, 3)[0].ID)
	runtime.KeepAlive(log)
}

func TestRequestLog_Parallel(t *testing.T) {
	t.Parallel()
	log := newRequestLog(100)
	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Go(func() {
			for i := range 200 {
				progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "x", Client: strconv.Itoa(worker)}, turnOf("same", i%5+1))
				progress.Attempt(host("h"), "m")
				var inner sync.WaitGroup
				inner.Go(func() { // the engines read the answer on another goroutine
					progress.NoteFirstToken(time.Now())
					progress.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Output: domain.Known[int64](3)})
				})
				log.Recent(nil, 10)
				inner.Wait()
				log.Finish(progress, answered)
				log.Finish(progress, answered)
			}
		})
	}
	wg.Wait()
	assert.Len(t, log.records(nil), 100)
	assert.Empty(t, log.live)
}

func TestRequestLog_Chats(t *testing.T) {
	t.Parallel()
	log := NewRequestLog()
	chat := func(client string, affinity domain.StickyAffinity) string {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), Client: client}, affinity)
		progress.Attempt(host("h"), "m")
		log.Finish(progress, answered)
		return log.Recent(nil, 1)[0].Chat
	}
	first := chat("a", turnOf("x", 1))
	assert.NotEmpty(t, first)
	assert.NotContains(t, first, "conv:")
	assert.Equal(t, first, chat("a", turnOf("x", 2)))
	assert.Equal(t, first, chat("a", turnOf("x", 3)))
	assert.NotEqual(t, first, chat("a", turnOf("y", 1)))
	assert.NotEqual(t, first, chat("b", turnOf("x", 1)), "the same words of another client")

	session := domain.StickyAffinity{Key: "session", Tags: []string{"t"}}
	assert.Equal(t, chat("a", session), chat("a", session))
	assert.Empty(t, chat("a", domain.StickyAffinity{Key: "ip"}), "an address is no chat")
}

func TestRequestLog_RefusedBeforeAnyHost(t *testing.T) {
	t.Parallel()
	log := newRequestLog(3)
	turn := func(n int, sent bool) {
		progress := log.Begin(domain.RequestAbout{Started: time.Now()}, turnOf("x", n))
		if sent {
			progress.Attempt(host("h"), "m")
		}
		log.Finish(progress, domain.RequestOutcome{Status: 503})
	}
	turn(1, true)
	for range 10 {
		turn(1, false)
		turn(2, false)
	}
	assert.Empty(t, log.live)
	assert.Len(t, log.records(nil), 1)
	assert.Len(t, log.chats, 1, "a refused turn leaves no key")
	turn(2, true)
	records := log.records(nil)
	assert.Equal(t, records[0].Chat, records[1].Chat, "the chat goes on after the refusals")
	for n := range 5 {
		turn(n+3, true)
	}
	assert.Len(t, log.chats, 3, "those of the records that are left")
}

func TestRequestLog_Times(t *testing.T) {
	t.Parallel()
	start := time.Now()
	at := func(s float64) time.Time { return start.Add(time.Duration(s * float64(time.Second))) }
	known := domain.Known[float64]
	unknown := domain.Maybe[float64]{}
	facts := domain.AnswerFacts{End: domain.EndAnswer, Output: domain.Known[int64](40)}
	measured := facts
	measured.ReadS, measured.WriteS = known(1), known(2)
	for _, tt := range []struct {
		name                   string
		at                     domain.RequestSnapshot
		wait, read, write, tps domain.Maybe[float64]
		outcome                domain.RequestOutcome
		end                    domain.RequestEnd
		total                  float64
	}{
		{name: "streamed", at: domain.RequestSnapshot{Sent: at(1), FirstToken: at(4), Answer: facts}, wait: known(1), read: known(3), write: known(4), tps: known(10), end: domain.EndAnswer},
		{name: "streamed, and the host waited", at: domain.RequestSnapshot{Sent: at(1), FirstToken: at(4), Answer: measured}, wait: known(3), read: known(1), write: known(4), tps: known(20), end: domain.EndAnswer},
		{name: "streamed, and may have paused", at: domain.RequestSnapshot{Sent: at(1), FirstToken: at(4), Answer: measured, MayPause: true}, wait: known(3), read: known(1), write: known(4), tps: known(20), end: domain.EndAnswer},
		{name: "in one piece", at: domain.RequestSnapshot{Sent: at(1), Answer: facts}, wait: known(1), read: unknown, write: unknown, tps: unknown, end: domain.EndAnswer},
		{name: "in one piece, measured", at: domain.RequestSnapshot{Sent: at(1), Answer: measured}, wait: known(5), read: known(1), write: known(2), tps: known(20), end: domain.EndAnswer},
		{name: "gone after the end", at: domain.RequestSnapshot{Sent: at(1), Answer: facts}, outcome: domain.RequestOutcome{ClientGone: true, Failed: true}, wait: known(1), end: domain.EndAnswer},
		{name: "refused", at: domain.RequestSnapshot{Sent: at(1)}, outcome: domain.RequestOutcome{Status: 502}, wait: known(1), end: domain.EndError},
		{name: "says nothing", at: domain.RequestSnapshot{Sent: at(1)}, wait: known(1), end: domain.EndUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.at.Started = start
			if tt.outcome == (domain.RequestOutcome{}) {
				tt.outcome = answered
			}
			got := newRecord(&tt.at, at(8), tt.outcome)
			assert.Equal(t, tt.end, got.End)
			assert.InDelta(t, 8, got.TotalS, 1e-9)
			assert.Equal(t, tt.name == "streamed", got.ReadMayWait)
			assert.Equal(t, tt.at.MayPause, got.WriteMayPause)
			for name, pair := range map[string][2]domain.Maybe[float64]{
				"wait": {tt.wait, got.WaitS}, "read": {tt.read, got.ReadS}, "write": {tt.write, got.WriteS}, "tps": {tt.tps, got.WriteTPS},
			} {
				require.Equal(t, pair[0].Known, pair[1].Known, name)
				assert.InDelta(t, pair[0].Value, pair[1].Value, 1e-6, name)
			}
		})
	}
}

func TestRequestLog_Nil(t *testing.T) {
	t.Parallel()
	var log *RequestLog
	progress := log.Begin(domain.RequestAbout{}, domain.StickyAffinity{})
	progress.Attempt(host("h"), "m")
	progress.NoteFirstToken(time.Now())
	log.Finish(progress, answered)
	assert.Empty(t, log.Recent(nil, 5))
}

func TestRequestLog_Settled(t *testing.T) {
	t.Parallel()
	log := newRequestLog(1)
	end := func(name string, endpoint *domain.Endpoint, outcome domain.RequestOutcome) *domain.RequestProgress {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: name, Client: name, Rank: domain.Known[int64](7)}, domain.StickyAffinity{})
		if endpoint != nil {
			progress.GoAhead()
			progress.Attempt(endpoint, "m")
		}
		log.Finish(progress, outcome)
		return progress
	}
	end("before", host("h"), answered)
	assert.Empty(t, log.Settled(true), "nobody asked for them")
	log.KeepSettled()

	end("plain", host("h"), answered)
	reported := end("reported", saguaro("s"), answered)
	end("silent", saguaro("s"), answered)
	end("full", nil, domain.RequestOutcome{Status: 503, Refused: domain.RefusedBusy})
	end("left", nil, domain.RequestOutcome{ClientGone: true})
	end("elsewhere", nil, domain.RequestOutcome{Status: 503, Refused: domain.RefusedBusy, ViaOlla: true})
	log.Refuse(domain.RequestAbout{Started: time.Now(), Client: "unknown"}, "model_not_found")
	log.NoteHostRequests("s", domain.HostRequests{Ended: []domain.HostRequest{{ID: reported.HostID(), PausedS: domain.Known(3.0)}}})

	byClient := func(records []*domain.RequestRecord) map[string]domain.RequestRecord {
		got := make(map[string]domain.RequestRecord)
		for _, record := range records {
			got[record.Client] = *record
		}
		return got
	}
	got := byClient(log.Settled(false))
	assert.Len(t, got, 5, "all but the one that its host may still report, and the one that another Olla has")
	assert.Equal(t, domain.Known(3.0), got["reported"].PausedS, "although it has left the log")
	assert.True(t, got["plain"].WentAhead)
	assert.Equal(t, domain.Known[int64](7), got["plain"].Rank)
	assert.Equal(t, domain.EndRefused, got["full"].End)
	assert.Equal(t, domain.RefusedBusy, got["full"].Refusal)
	assert.Equal(t, domain.EndClientGone, got["left"].End)
	assert.Equal(t, "model_not_found", got["unknown"].Refusal)
	assert.Len(t, byClient(log.Settled(true)), 1)
	assert.Empty(t, log.Settled(true))
	assert.Len(t, log.Recent(nil, 9), 1, "refused ones are not in the log")
}
