package history

import (
	"context"
	"math/rand/v2"
	"strconv"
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
			"twice":  {By: []string{"task", "host", "task"}},
			"filter": {Where: map[string]string{"colour": "red"}},
			"step":   {Step: 90 * time.Minute},
			"short":  {From: now.AddDate(0, 0, -30)},
			"future": {From: now.Add(2 * time.Hour)},
		} {
			_, err := b.Ask(t.Context(), q)
			assert.Error(t, err, name)
		}
		first, err := b.Ask(t.Context(), Query{})
		require.NoError(t, err)
		second, err := b.Ask(t.Context(), Query{})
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

// A change that only a part of the requests shows is traced back as far as one of all.
func TestChanges_SinceOfASmallChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		random := rand.New(rand.NewPCG(3, 4))
		off, looks := 0, 0
		for range 30 {
			b := newBook(Place{})
			for hour := range 7 * 24 {
				slow := 0.05
				if hour <= 12 {
					slow = 0.25
				}
				for range 60 {
					seconds := 2 + random.Float64()
					if random.Float64() < slow {
						seconds = 5 + random.Float64()
					}
					b.note(turn(now.Add(-time.Duration(hour)*time.Hour), "voice", "a", seconds))
				}
			}
			for _, change := range ask(t, b.History, Query{}).Changes {
				looks++
				if away := change.Since.Sub(now.UTC().Truncate(time.Hour).Add(-12 * time.Hour)).Abs(); away > 3*time.Hour {
					off++
				}
			}
		}
		require.Greater(t, looks, 20)
		assert.LessOrEqual(t, off, looks/4, "of %d", looks)
	})
}

// A busy time that comes every day is no change, unless it is worse than on the other days.
func TestChanges_TheSameEveryDay(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		busyDays int // before today
		today    float64
		want     bool
	}{
		"every day":             {busyDays: 6, today: 8},
		"on most days":          {busyDays: 4, today: 8},
		"only yesterday":        {busyDays: 1, today: 8, want: true},
		"worse than every day":  {busyDays: 6, today: 20, want: true},
		"for the first time":    {today: 8, want: true},
		"no longer as it was":   {busyDays: 6, today: 2},
		"not yet on three days": {busyDays: -2, today: 8, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				now, b := time.Now(), newBook(Place{})
				days := 6
				if tt.busyDays < 0 { // it has only run for so long
					tt.busyDays = -tt.busyDays
					days = tt.busyDays
				}
				for hour := range days*24 + 1 {
					seconds := 2.0
					switch day := hour / 24; {
					case hour == 0:
						seconds = tt.today
					case hour%24 == 0 && day <= tt.busyDays:
						seconds = 8
					}
					for range 30 {
						b.note(turn(now.Add(-time.Duration(hour)*time.Hour), "voice", "a", seconds))
					}
				}
				assert.Equal(t, tt.want, len(ask(t, b.History, Query{}).Changes) > 0)
			})
		})
	}
}

func TestChanges_ASteadyShareOfFailuresIsNone(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(1, 2))
	for _, tt := range []struct {
		share          float64
		recent, before int
	}{{0.01, 20, 500}, {0.01, 20, 5000}, {0.01, 100, 5000}, {0.01, 60, 100}, {0.03, 30, 60}, {0.05, 100, 1000}, {0.2, 50, 300}} {
		draw := func(n int) *tally {
			of := &tally{Ends: map[domain.RequestEnd]int64{domain.EndAnswer: 0}}
			for range n {
				if random.Float64() < tt.share {
					of.Ends[domain.EndError]++
				} else {
					of.Ends[domain.EndAnswer]++
				}
			}
			return of
		}
		const looks = 2000
		named := 0
		for range looks {
			if compareLost(draw(tt.recent), draw(tt.before)) != nil {
				named++
			}
		}
		assert.LessOrEqual(t, named, looks*3/1000, "%+v", tt)
	}
	bad := &tally{Ends: map[domain.RequestEnd]int64{domain.EndAnswer: 26, domain.EndError: 4}}
	good := &tally{Ends: map[domain.RequestEnd]int64{domain.EndAnswer: 500, domain.EndError: 5}}
	assert.NotNil(t, compareLost(bad, good))
}

func TestMoreThanChance(t *testing.T) {
	t.Parallel()
	assert.False(t, moreThanChance(2, 20, 0.1), "what was to be expected")
	assert.False(t, moreThanChance(6, 20, 0.1), "1.1 %")
	assert.False(t, moreThanChance(7, 20, 0.1), "0.24 %")
	assert.True(t, moreThanChance(8, 20, 0.1), "0.04 %")
	assert.True(t, moreThanChance(20, 20, 0.1))
	assert.False(t, moreThanChance(20, 20, 1))
	assert.False(t, moreThanChance(100_900, 1_000_000, 0.1), "0.13 % is at 900")
	assert.True(t, moreThanChance(101_000, 1_000_000, 0.1))
	assert.True(t, moreThanChance(900_000, 1_000_000, 0.1))
}

// withFiles has a few days on disk and something in memory.
func withFiles(t *testing.T, now time.Time) *book {
	t.Helper()
	b := newBook(Place{Folder: t.TempDir()})
	for day := 5; day >= 0; day-- {
		b.note(turn(now.AddDate(0, 0, -day), "voice", "a", 2), turn(now.AddDate(0, 0, -day), "voice", "b", 2))
	}
	b.save(now)
	require.Len(t, b.days, 1)
	return b
}

func TestAsk_HoldsNothingUpWhileItReads(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := withFiles(t, now)
	q := Query{From: now.AddDate(0, 0, -6), Step: 24 * time.Hour}
	require.NoError(t, q.check(now))
	looks := 0
	answer, err := b.answer(&q, now, func() error {
		looks++
		b.note(turn(now, "voice", "a", 2))
		b.save(now)
		return nil
	})
	require.NoError(t, err)
	assert.Greater(t, looks, 5)
	assert.EqualValues(t, 7, answer.Groups[0].Count, "as it was when it began to read, after the first look")
}

// The first save takes a file into memory while a question reads it.
func TestAsk_CountsNothingTwice(t *testing.T) {
	t.Parallel()
	now := time.Now()
	first := withFiles(t, now)
	first.folder.close()
	b := newBook(Place{Folder: first.folder.path})
	require.NoError(t, b.folder.open())
	b.owned = true
	b.note(turn(now, "voice", "a", 2), turn(now.AddDate(0, 0, -2), "voice", "a", 2))
	q := Query{From: now.AddDate(0, 0, -6), Step: 24 * time.Hour}
	require.NoError(t, q.check(now))
	for _, at := range []int{1, 3, 6} {
		looks := 0
		answer, err := b.answer(&q, now, func() error {
			if looks++; looks == at {
				b.save(now)
			}
			return nil
		})
		require.NoError(t, err)
		require.Len(t, answer.Groups, 2)
		assert.EqualValues(t, 8, answer.Groups[0].Count, "saved at look %d", at)
		assert.EqualValues(t, 6, answer.Groups[1].Count)
	}
}

func TestAsk_EndsWithWhoeverAsked(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := withFiles(t, now)
	ctx, cancel := context.WithCancel(t.Context())
	q := Query{}
	require.NoError(t, q.check(now))
	looks := 0
	_, err := b.answer(&q, now, func() error {
		if looks++; looks == 3 {
			cancel()
		}
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 3, looks, "no further line is read")
}

func TestAsk_FewAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		b.note(turn(time.Now(), "voice", "a", 2))
		for range maxQuestions {
			b.turns <- struct{}{}
		}
		start := time.Now()
		_, err := b.Ask(t.Context(), Query{})
		require.ErrorIs(t, err, ErrBusy)
		assert.Equal(t, turnWait, time.Since(start))

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = b.Ask(ctx, Query{})
		require.ErrorIs(t, err, context.DeadlineExceeded, "nobody waits any more")

		time.AfterFunc(time.Second, func() { <-b.turns })
		answer, err := b.Ask(t.Context(), Query{})
		require.NoError(t, err)
		assert.Len(t, answer.Groups, 1)

		b.turns <- struct{}{}
		start = time.Now()
		_, err = b.Ask(t.Context(), Query{})
		require.NoError(t, err, "what is known needs no turn")
		time.AfterFunc(time.Second, b.EndQuestions)
		_, err = b.Ask(t.Context(), Query{By: []string{"rank"}})
		require.ErrorIs(t, err, ErrBusy)
		assert.Equal(t, time.Second, time.Since(start), "a stop does not wait")
	})
}

// Several tabs show the same page. One of them has it worked out, and the others wait for that.
func TestAsk_TheSameFromMany(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		b.note(turn(time.Now(), "voice", "a", 2))
		q := Query{}
		require.NoError(t, q.check(time.Now()))
		first := &asked{done: make(chan struct{})}
		b.asked[q.key()] = first // one that takes long

		const tabs = 5
		gone, leave := context.WithCancel(t.Context())
		go func() {
			_, err := b.Ask(gone, Query{})
			assert.ErrorIs(t, err, context.Canceled)
		}()
		answers := make(chan *Answer, tabs)
		for range tabs {
			go func() {
				answer, err := b.Ask(t.Context(), Query{})
				assert.NoError(t, err)
				answers <- answer
			}()
		}
		time.Sleep(10 * turnWait)
		leave()
		synctest.Wait()
		assert.Empty(t, answers)
		assert.Empty(t, b.turns, "they take no turn")
		answer, err := b.Ask(t.Context(), Query{By: []string{"rank"}})
		require.NoError(t, err, "another question is not held up")
		require.NotNil(t, answer)

		// Whoever asked first has gone. One of the others takes over.
		first.err = context.Canceled
		b.mu.Lock()
		delete(b.asked, q.key())
		b.mu.Unlock()
		close(first.done)
		one := <-answers
		for range tabs - 1 {
			assert.Same(t, one, <-answers, "worked out once")
		}
		synctest.Wait()
		assert.Empty(t, b.asked)
	})
}

// While enough other questions are answered, equal ones are told so together.
func TestAsk_TheSameWhileBusy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		for range maxQuestions {
			b.turns <- struct{}{}
		}
		start := time.Now()
		ends := make(chan error, 5)
		for range cap(ends) {
			go func() {
				_, err := b.Ask(t.Context(), Query{})
				ends <- err
			}()
		}
		for range cap(ends) {
			require.ErrorIs(t, <-ends, ErrBusy)
		}
		assert.Equal(t, turnWait, time.Since(start))
	})
}

// Before and after a restart, clients may have begun with another spelling.
func TestAsk_OneModelInTwoSpellings(t *testing.T) {
	t.Parallel()
	now := time.Now()
	upper := turn(now, "voice", "a", 2)
	upper.Model = "Real-Model"
	first := withFiles(t, now)
	first.folder.close()
	b := newBook(Place{Folder: first.folder.path})
	require.NoError(t, b.folder.open())
	b.owned = true
	b.note(upper)
	for range 2 { // before and after today's file is taken into memory
		answer := ask(t, b.History, Query{By: []string{"model"}, From: now.AddDate(0, 0, -6), Step: 24 * time.Hour})
		require.Len(t, answer.Groups, 1)
		assert.EqualValues(t, 13, answer.Groups[0].Count)
		b.save(now)
	}
}

func TestAsk_ManyGroups(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		now := time.Now()
		for hour := range 20 {
			for i := range 100 {
				record := turn(now.Add(-time.Duration(hour)*time.Hour), "", "a", 2)
				record.Client = "client-" + strconv.Itoa(100*hour+i)
				b.note(record)
			}
		}
		for range 3 {
			b.note(turn(now, "", "a", 2))
		}
		answer := ask(t, b.History, Query{By: []string{"client"}})
		assert.Equal(t, Other, *answer.Groups[0].Client)
		assert.EqualValues(t, 2003-maxGathered-2, answer.Groups[0].Count)
		assert.Equal(t, "someone", *answer.Groups[1].Client, "those with the most requests now have a group of their own")
		assert.Equal(t, maxGathered+1-maxAnswerGroups, answer.MoreGroups)
	})
}
