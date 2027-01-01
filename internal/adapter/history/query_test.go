package history

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func TestAsk_Groups(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		now := time.Now()
		hour := now.UTC().Truncate(time.Hour)
		waited := turn(now, "voice", "b", 4)
		waited.TotalS, waited.WaitS, waited.LineS = 10, domain.Known(6.0), domain.Known(2.0)
		waited.Attempts, waited.WentAhead = 2, true
		paused := turn(now, "voice", "b", 4)
		paused.TotalS, paused.PausedS, paused.Model = 9, domain.Known(5.0), "REAL-model"
		refused := domain.RequestRecord{Ended: now, Task: "voice", Client: "someone", Model: "voice", End: domain.EndRefused, Refusal: "Queue full!", LineS: domain.Known(3.0)}
		declined := turn(now, "voice", "b", 4)
		declined.End, declined.Refusal, declined.Rank = domain.EndError, "busy", domain.Maybe[int64]{}
		b.note(turn(hour.Add(-2*time.Hour), "voice", "a", 2), turn(now, "voice", "a", 3), waited, paused, refused, declined, turn(now, "other", "a", 1))

		answer := ask(t, b.History, Query{By: []string{"task", "host"}, Where: map[string]string{"task": "VOICE"}})
		require.Len(t, answer.Groups, 3)
		groups := map[string]Group{}
		for _, g := range answer.Groups {
			assert.Equal(t, "voice", *g.Task)
			assert.Nil(t, g.Model)
			groups[*g.Host] = g
		}
		a, on, none := groups["a"], groups["b"], groups[""]
		require.Len(t, a.Points, 2)
		assert.Equal(t, hour.Add(-2*time.Hour), a.Points[0].T)
		assert.InDelta(t, 2, a.Points[0].P90, 0.15)
		assert.InDelta(t, 1000, a.ReadTPS.Value, 1)
		assert.InDelta(t, 50, a.WriteTPS.Value, 1)
		assert.InDelta(t, 1500, a.UncachedTokens.Value, 1)

		assert.Equal(t, map[domain.RequestEnd]int64{domain.EndAnswer: 2, domain.EndRefused: 1}, on.Ends)
		assert.EqualValues(t, 1, on.Refused["busy"])
		assert.EqualValues(t, 1, on.Retried)
		assert.EqualValues(t, 1, on.WentAhead)
		assert.EqualValues(t, 1, on.Paused)
		assert.InDeltaMapValues(t,
			map[string]float64{"line": 1, "queue": 2, "read": 3, "write": 1, "pause": 2.5, "unknown": 0},
			map[string]float64{"line": on.Split.Line, "queue": on.Split.Queue, "read": on.Split.Read, "write": on.Split.Write, "pause": on.Split.Pause, "unknown": on.Split.Unknown}, 1e-9)
		assert.EqualValues(t, 1, none.Refused["queue_full_"])
		assert.Nil(t, none.TurnS)

		answer = ask(t, b.History, Query{By: []string{"rank"}, Where: map[string]string{"host": "b"}})
		require.Len(t, answer.Groups, 2)
		assert.Equal(t, "5", *answer.Groups[0].Rank)
		assert.Empty(t, *answer.Groups[1].Rank)
		answer = ask(t, b.History, Query{By: []string{"model"}, Where: map[string]string{"host": "b"}})
		assert.Len(t, answer.Groups, 1, "case does not count")
		assert.Len(t, ask(t, b.History, Query{By: []string{"model"}, Where: map[string]string{"host": ""}}).Groups, 1, "those that no host got")

		for name, q := range map[string]Query{
			"group":  {By: []string{"colour"}},
			"filter": {Where: map[string]string{"colour": "red"}},
			"step":   {Step: 90 * time.Minute},
			"short":  {From: now.AddDate(0, 0, -30)},
			"future": {From: now.Add(2 * time.Hour)},
		} {
			_, err := b.Ask(q)
			assert.Error(t, err, name)
		}
		first, err := b.Ask(Query{})
		require.NoError(t, err)
		second, err := b.Ask(Query{})
		require.NoError(t, err)
		assert.Same(t, first, second)
	})
}

func TestTally_UnknownTimesAreNotZero(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		record := turn(time.Now(), "", "a", 4)
		record.ReadMayWait = true
		var measured tally
		measured.add(&record)
		assert.Zero(t, measured.Queue.n, "it may have waited there")
		assert.EqualValues(t, 1, measured.ReadMayWait)
		record.ReadMayWait, record.ReadS, record.WriteS = false, domain.Maybe[float64]{}, domain.Maybe[float64]{}
		var silent tally
		silent.add(&record)
		assert.Zero(t, silent.Queue.n)
		assert.InDelta(t, 4, silent.split().Unknown, 1e-9)
	})
}

// week is a week of 20 turns an hour that take two seconds, one in ten of them three.
func week(b *book, now time.Time) {
	for hour := 2; hour < 7*24; hour++ {
		for i := range 20 {
			seconds := 2.0
			if i%9 == 0 {
				seconds = 3
			}
			b.note(turn(now.Add(-time.Duration(hour)*time.Hour), "voice", "a", seconds))
		}
	}
}

func TestChanges(t *testing.T) {
	t.Parallel()
	// In a bubble, so that no hour ends meanwhile.
	now := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Minute)
	slower := func(seconds float64) func() domain.RequestRecord {
		return func() domain.RequestRecord { return turn(recent, "voice", "a", seconds) }
	}
	for name, tt := range map[string]struct {
		next func() domain.RequestRecord
		n    int
		want string
	}{
		"as before":     {next: slower(2), n: 40},
		"slower":        {next: slower(8), n: 40, want: ", mostly reading (7000 tokens a turn to read, before 1150)"},
		"too few":       {next: slower(8), n: minRecent - 1},
		"a little more": {next: slower(3.5), n: 40},
		"at a lower speed": {next: func() domain.RequestRecord {
			r := turn(recent, "voice", "a", 8)
			r.PromptTokens = domain.Known[int64](1400)
			return r
		}, n: 40, want: "mostly reading (200 tokens/s, before 1000)"},
		"waits here": {next: func() domain.RequestRecord {
			r := turn(recent, "voice", "a", 2)
			r.TotalS, r.WaitS, r.LineS = 9, domain.Known(7.0), domain.Known(7.0)
			return r
		}, n: 40, want: "mostly waiting here"},
		"refused": {next: func() domain.RequestRecord {
			return domain.RequestRecord{Ended: recent, Task: "voice", Host: "a", End: domain.EndRefused, Refusal: "busy"}
		}, n: 40, want: "100% failed or refused, before 0%"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBook(Place{})
				week(b, now)
				for range tt.n {
					b.note(tt.next())
				}
				changes := ask(t, b.History, Query{}).Changes
				if tt.want == "" {
					assert.Empty(t, changes)
					return
				}
				require.Len(t, changes, 1)
				assert.Contains(t, changes[0].Text, tt.want)
				assert.Equal(t, "voice", *changes[0].Task)
				assert.Equal(t, recent.Truncate(time.Hour), changes[0].Since)
			})
		})
	}
}

func TestChanges_Since(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		now := time.Now()
		week(b, now)
		// More than a tenth of the week, so its own 90th percentile is a slow turn.
		begin := now.UTC().Truncate(time.Hour).Add(-10 * time.Hour)
		for hour := range 11 {
			if hour == 4 { // nobody was there
				at := begin.Add(4 * time.Hour)
				delete(b.days[dayOf(at)].entries, at)
				continue
			}
			for range 60 {
				b.note(turn(begin.Add(time.Duration(hour)*time.Hour), "voice", "a", 9))
			}
		}
		changes := ask(t, b.History, Query{}).Changes
		require.Len(t, changes, 1)
		assert.Equal(t, begin, changes[0].Since)
	})
}
