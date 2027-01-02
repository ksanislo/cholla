package history

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util/statefolder"
)

// source has the records that a test gives it.
type source struct {
	records []*domain.RequestRecord
	mu      sync.Mutex
}

func (s *source) KeepSettled() {}

func (s *source) Settled(bool) []*domain.RequestRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := s.records
	s.records = nil
	return records
}

type book struct {
	*History
	source *source
	log    *bytes.Buffer
}

func newBook(place Place) *book {
	b := &book{source: &source{}, log: &bytes.Buffer{}}
	log := logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(b.log, nil)))
	b.History = New(b.source, place, func(model string) bool { return strings.HasPrefix(strings.ToLower(model), "real") }, log)
	return b
}

func (b *book) note(records ...domain.RequestRecord) {
	for i := range records {
		b.source.records = append(b.source.records, &records[i])
	}
	b.collect(false)
}

// turn is a request that ended at a time. Its seconds are all reading, but for one of writing.
func turn(at time.Time, task, host string, seconds float64) domain.RequestRecord {
	known := domain.Known[float64]
	return domain.RequestRecord{
		Ended: at, ID: "secret-id", Chat: "secret-chat", Task: task, Client: "someone", Host: host, Model: "real-model", Rank: domain.Known[int64](5),
		End: domain.EndAnswer, TotalS: seconds, WaitS: known(0), LineS: known(0), ReadS: known(seconds - 1), WriteS: known(1), WriteTPS: known(50), Attempts: 1,
		PromptTokens: domain.Known(int64(1000 * (seconds - 1))), CachedTokens: domain.Known[int64](0), OutputTokens: domain.Known[int64](50),
	}
}

func ask(t *testing.T, h *History, q Query) *Answer {
	t.Helper()
	clear(h.answers)
	answer, err := h.Ask(t.Context(), q)
	require.NoError(t, err)
	return answer
}

func TestHistogram_RightAfterMerging(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(1, 2))
	var all histogram
	var exact []float64
	for hour := range 24 {
		var h histogram
		for range 50 + 10*hour {
			value := 0.02 * (1 + random.ExpFloat64()*float64(1+hour)*20)
			h.add(value)
			exact = append(exact, value)
		}
		text, err := h.MarshalJSON()
		require.NoError(t, err)
		var read histogram
		require.NoError(t, read.UnmarshalJSON(text))
		all.merge(&read)
	}
	slices.Sort(exact)
	for _, share := range []float64{0.1, 0.5, 0.9, 0.99} {
		want := exact[int(share*float64(len(exact)-1))]
		assert.InEpsilon(t, want, all.quantile(share), 0.06, "%v", share)
	}
	assert.EqualValues(t, len(exact), all.n)
	assert.InDelta(t, float64(all.n)/10, all.above(exact[len(exact)*9/10]), float64(all.n)/20)
}

func TestHistogram_Ends(t *testing.T) {
	t.Parallel()
	var h histogram
	assert.Nil(t, h.spread())
	for _, value := range []float64{-1, 0, 0.01, 1e9} {
		h.add(value)
	}
	assert.LessOrEqual(t, h.quantile(0), 0.01)
	assert.Equal(t, []bucket{{0, 3}, {lastBucket, 1}}, h.buckets)
	for i := range int64(lastBucket) {
		low, high := bounds(i + 1)
		assert.Equal(t, i+1, bucketOf((low+high)/2))
	}
	for _, text := range []string{`{"b":[1],"s":1}`, `{"b":[999,1],"s":1}`, `{"b":[1,-1],"s":1}`, `{"b":[-1,1],"s":1}`, `{"b":[1,1],"s":-1}`, `7`} {
		assert.Error(t, h.UnmarshalJSON([]byte(text)), text)
	}
}

func TestHistogram_APercentileOfTwo(t *testing.T) {
	t.Parallel()
	// A group of two showed a median turn of 0.6 s beside 2.2 s of writing. The writing is a
	// share of the mean turn, so no turn of that group can have been the whole of it: the
	// percentile of two turns lies between them, however far apart the buckets are.
	var h histogram
	h.add(0.6)
	h.add(3.8)
	assert.InDelta(t, 2.2, h.quantile(0.5), 0.3)
	assert.InDelta(t, 3.48, h.quantile(0.9), 0.3)
	spread := h.spread()
	require.NotNil(t, spread)
	assert.Greater(t, spread.Median, spread.Mean*0.5)
}

func TestHistory_SurvivesRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "h")
		now := time.Now()
		first := newBook(Place{Folder: folder})
		first.note(turn(now, "voice", "a", 2), turn(now, "voice", "a", 2), turn(now.AddDate(0, 0, -3), "voice", "a", 3))
		first.save(now)
		require.Empty(t, first.log.String())
		assert.Len(t, first.days, 1, "a day that is over is on disk only")
		first.folder.close() // as a kill would do

		text, err := os.ReadFile(first.folder.fileOf(dayOf(now)))
		require.NoError(t, err)
		assert.NotContains(t, string(text), "secret")
		info, err := os.Stat(first.folder.fileOf(dayOf(now)))
		require.NoError(t, err)
		if runtime.GOOS != "windows" {
			assert.Equal(t, os.FileMode(filePermissions), info.Mode().Perm())
		}

		second := newBook(Place{Folder: folder})
		second.note(turn(now, "voice", "a", 2)) // before the file was read
		second.save(now)
		second.save(now)
		second.note(turn(now.AddDate(0, 0, -3), "voice", "a", 3)) // late, for a day that is over
		second.save(now)
		answer := ask(t, second.History, Query{From: now.AddDate(0, 0, -5), Step: 24 * time.Hour, By: []string{"task"}})
		require.Len(t, answer.Groups, 1)
		assert.EqualValues(t, 5, answer.Groups[0].Count)
		assert.Len(t, answer.Groups[0].Points, 2)
		long := dayOf(now).AddDate(0, 0, -40)
		require.NoError(t, os.WriteFile(second.folder.fileOf(long), []byte("{}"), 0o600))
		assert.Equal(t, long, *ask(t, second.History, Query{}).Since)
		assert.True(t, answer.OnDisk)
	})
}

func TestHistory_DamagedAndForeignLines(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		b := newBook(Place{Folder: folder})
		b.note(turn(now, "voice", "a", 2))
		b.save(now)
		b.folder.close()
		file := b.folder.fileOf(dayOf(now))
		good, err := os.ReadFile(file)
		require.NoError(t, err)
		line := strings.TrimSpace(string(good))
		newer := strings.Replace(line, `"ends"`, `"invented":{"x":1},"ends"`, 1)
		otherDay := strings.Replace(line, strconv.Itoa(now.UTC().Year())+"-", "1999-", 1)
		negative := strings.Replace(line, `"answer":1`, `"answer":-1`, 1)
		damaged := strings.Join([]string{"{", "\x00\x01", otherDay, negative, strings.Repeat("y", 3*maxLineSize), newer, line[:len(line)/2]}, "\n")
		require.NoError(t, os.WriteFile(file, []byte(string(good)+damaged), 0o600))
		future := filepath.Join(folder, "history-v3-2020-01-01.jsonl")
		require.NoError(t, os.WriteFile(future, []byte("not for us"), 0o600))

		again := newBook(Place{Folder: folder})
		again.note(turn(now, "voice", "a", 2))
		again.save(now)
		again.save(now)
		assert.Equal(t, 1, strings.Count(again.log.String(), "level=WARN"), again.log.String())
		assert.Contains(t, again.log.String(), "lines=6")
		answer := ask(t, again.History, Query{})
		require.Len(t, answer.Groups, 1)
		assert.EqualValues(t, 3, answer.Groups[0].Count, "the old one, that of a newer version, and the new one")

		text, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Contains(t, string(text), newer+"\n", "a newer version finds all that it wrote")
		assert.Equal(t, 2, strings.Count(string(text), "\n"))
		kept, err := os.ReadFile(future)
		require.NoError(t, err)
		assert.Equal(t, "not for us", string(kept))
	})
}

// writeOld puts a day's file as the format before behind was a field of its own did: the same
// lines, and no such field in them.
func writeOld(t *testing.T, b *book, day time.Time, records ...domain.RequestRecord) {
	t.Helper()
	var out bytes.Buffer
	for i := range records {
		record := records[i]
		record.Behind = ""
		var tall tally
		tall.add(&record)
		rank := noRank
		if record.Rank.Known {
			rank = int(record.Rank.Value)
		}
		var line entry
		line.Hour = record.Ended.UTC().Truncate(time.Hour)
		line.Task, line.Client, line.Host, line.Model, line.Rank = record.Task, record.Client, record.Host, record.Model, rank
		line.tally = tall
		text, err := json.Marshal(line)
		require.NoError(t, err)
		out.Write(text)
		out.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(b.folder.olderFileOf(day), out.Bytes(), 0o600))
}

// The format before this one is read, and its files are left as they are: the day that has both
// is added up once, from the newer.
func TestHistory_ReadsTheOldFormat(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		earlier := newBook(Place{Folder: folder})
		linked := turn(now, "voice", "north", 2)
		linked.Behind = "box-a"
		writeOld(t, earlier, dayOf(now), linked, turn(now, "voice", "north", 3))
		earlier.folder.close()
		old, err := os.ReadFile(earlier.folder.olderFileOf(dayOf(now)))
		require.NoError(t, err)
		require.NotContains(t, string(old), "behind")

		again := newBook(Place{Folder: folder})
		after := turn(now, "voice", "north", 4)
		after.Behind = "box-b"
		again.note(after)
		again.save(now)
		again.save(now)
		assert.Empty(t, again.log.String(), again.log.String())

		answer := ask(t, again.History, Query{By: []string{"host"}})
		require.Len(t, answer.Groups, 2, "the endpoint behind the link is told apart from what was kept before it was known")
		assert.EqualValues(t, 2, answer.Groups[0].Count, "the two of the older file, and nothing twice")
		assert.Nil(t, answer.Groups[0].Behind, "what was kept before behind was known says nothing about it")
		require.NotNil(t, answer.Groups[1].Behind)
		assert.Equal(t, "box-b", *answer.Groups[1].Behind)
		assert.EqualValues(t, 1, answer.Groups[1].Count)

		kept, err := os.ReadFile(earlier.folder.olderFileOf(dayOf(now)))
		require.NoError(t, err)
		assert.Equal(t, string(old), string(kept), "the older file is not changed")
		written, err := os.ReadFile(again.folder.fileOf(dayOf(now)))
		require.NoError(t, err)
		assert.Contains(t, string(written), `"behind":"box-b"`, "the day is written again in the new format, with the endpoint behind the link")
		assert.Equal(t, 2, strings.Count(string(written), "\n"), "one hour, and the two of the older format are one group where behind is unknown")
	})
}

// A day that has only the older file keeps it until the retention takes it, and a line of it that
// cannot be read is left out as one of the newer is.
func TestHistory_OlderFileAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		earlier := newBook(Place{Folder: folder})
		writeOld(t, earlier, dayOf(now), turn(now, "voice", "north", 2))
		earlier.folder.close()

		again := newBook(Place{Folder: folder})
		again.save(now) // nothing of today has changed, so nothing is written
		assert.EqualValues(t, 1, ask(t, again.History, Query{}).Groups[0].Count)
		assert.NoFileExists(t, again.folder.fileOf(dayOf(now)))
		again.folder.close()

		old, err := os.ReadFile(earlier.folder.olderFileOf(dayOf(now)))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(earlier.folder.olderFileOf(dayOf(now)), append(append([]byte{}, old...), []byte("{not an entry\n")...), 0o600))
		third := newBook(Place{Folder: folder})
		third.note(turn(now, "other", "south", 2))
		third.save(now)
		assert.Contains(t, third.log.String(), "lines=1")
		answer := ask(t, third.History, Query{By: []string{"host"}})
		require.Len(t, answer.Groups, 2)
		assert.EqualValues(t, 1, answer.Groups[0].Count, "the one that can be read of the older file, and the new one")
		assert.EqualValues(t, 1, answer.Groups[1].Count)
	})
}

// The endpoint behind a link is kept in the file and read back, beside the host of the link.
func TestHistory_KeepsTheEndpointBehindALink(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		first := newBook(Place{Folder: folder})
		for _, behind := range []string{"box-a", "box-b", ""} {
			record := turn(now, "voice", "north", 2)
			record.Behind = behind
			first.note(record)
		}
		first.save(now)
		first.folder.close()
		text, err := os.ReadFile(first.folder.fileOf(dayOf(now)))
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(string(text), `"behind":`), "the one that answered is named, and the link on its own is not")

		again := newBook(Place{Folder: folder})
		again.save(now)
		groups := again.days[dayOf(now)].entries[now.UTC().Truncate(time.Hour)]
		require.Len(t, groups, 3)
		var counted int64
		for _, tall := range groups {
			counted += tall.count()
		}
		assert.EqualValues(t, 3, counted, "each endpoint of its own, and nothing twice")
	})
}

// Two endpoints of one machine behind one link are two groups, each saying which one it was.
func TestHistory_EndpointsBehindOneLink(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		now := time.Now()
		for range 2 {
			record := turn(now, "voice", "north", 2)
			record.Behind = "box-a"
			b.note(record)
		}
		other := turn(now, "voice", "north", 3)
		other.Behind = "box-b"
		b.note(other)
		own := turn(now, "voice", "south", 2)
		b.note(own)

		answer := ask(t, b.History, Query{By: []string{"host"}})
		require.Len(t, answer.Groups, 3)
		var named []string
		var counted int64
		for _, g := range answer.Groups {
			counted += g.Count
			if g.Behind != nil {
				named = append(named, *g.Behind)
			}
		}
		assert.ElementsMatch(t, []string{"box-a", "box-b"}, named, "the endpoints behind the link, and the link on its own says nothing")
		assert.EqualValues(t, 4, counted, "an endpoint is counted where it answered, and never the link")

		byModel := ask(t, b.History, Query{By: []string{"model"}})
		require.Len(t, byModel.Groups, 1)
		assert.EqualValues(t, 4, byModel.Groups[0].Count, "a question that does not name the host says nothing of it")
	})
}

// An hour still has its bound on the groups, each endpoint behind a link being one of them.
func TestHistory_TooManyEndpointsBehindOneLink(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		now := time.Now()
		for i := range 2 * maxGroups {
			record := turn(now, "voice", "north", 2)
			record.Behind = "box-" + strconv.Itoa(i)
			b.note(record)
		}
		groups := b.days[dayOf(now)].entries[now.UTC().Truncate(time.Hour)]
		assert.Len(t, groups, maxGroups+1, "the bound is on the groups, and the rest are together")
		var counted int64
		for _, tall := range groups {
			counted += tall.count()
		}
		assert.EqualValues(t, 2*maxGroups, counted, "none is lost")
	})
}

func TestHistory_TwoInOneFolder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		first, second := newBook(Place{Folder: folder}), newBook(Place{Folder: folder})
		first.note(turn(now, "voice", "a", 2))
		first.save(now)
		for range 3 {
			second.note(turn(now, "voice", "b", 2))
			second.save(now)
		}
		assert.Equal(t, 1, strings.Count(second.log.String(), statefolder.ErrInUse.Error()), "said once")
		answer := ask(t, second.History, Query{})
		assert.False(t, answer.OnDisk)
		assert.Equal(t, statefolder.ErrInUse.Error(), answer.Problem)
		require.Len(t, answer.Groups, 1, "nothing of the other one")
		assert.EqualValues(t, 3, answer.Groups[0].Count)

		first.folder.close()
		second.save(now)
		assert.Contains(t, second.log.String(), "can be written again")
		assert.Len(t, ask(t, second.History, Query{}).Groups, 2)
	})
}

func TestHistory_CannotWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		if os.Geteuid() == 0 || runtime.GOOS == "windows" {
			t.Skip("everybody may write here")
		}
		parent, now := t.TempDir(), time.Now()
		require.NoError(t, os.Chmod(parent, 0o500))
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		guess := newBook(Place{Folder: filepath.Join(parent, "h")})
		guess.note(turn(now, "voice", "a", 2))
		guess.save(now)
		guess.announce()
		assert.NotContains(t, guess.log.String(), "level=WARN")
		assert.Equal(t, 1, strings.Count(guess.log.String(), "history_folder"))
		answer := ask(t, guess.History, Query{})
		assert.Len(t, answer.Groups, 1)
		assert.Empty(t, answer.Problem)
		assert.False(t, answer.OnDisk)

		chosen := newBook(Place{Folder: filepath.Join(parent, "h"), Chosen: true})
		chosen.note(turn(now, "voice", "a", 2))
		chosen.save(now)
		chosen.save(now)
		assert.Equal(t, 1, strings.Count(chosen.log.String(), "level=WARN"))
		assert.NotContains(t, ask(t, chosen.History, Query{}).Problem, parent, "the page shows it")
		require.NoError(t, os.Chmod(parent, 0o700))
		chosen.save(now)
		assert.True(t, ask(t, chosen.History, Query{}).OnDisk)
	})
}

// A disk that fills up while Olla runs.
func TestHistory_WriteFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		b := newBook(Place{Folder: folder})
		b.note(turn(now, "voice", "a", 2))
		b.save(now)
		before, err := os.ReadFile(b.folder.fileOf(dayOf(now)))
		require.NoError(t, err)

		obstacle := filepath.Join(folder, tempName, "x")
		require.NoError(t, os.MkdirAll(obstacle, 0o700))
		for range 3 {
			b.note(turn(now, "voice", "a", 2))
			b.save(now)
		}
		after, err := os.ReadFile(b.folder.fileOf(dayOf(now)))
		require.NoError(t, err)
		assert.Equal(t, before, after, "what was there stays")
		assert.Equal(t, 1, strings.Count(b.log.String(), "level=WARN"))
		require.NoError(t, os.RemoveAll(filepath.Join(folder, tempName)))
		b.save(now)
		assert.EqualValues(t, 4, ask(t, b.History, Query{}).Groups[0].Count)

		require.NoError(t, os.RemoveAll(folder))
		b.note(turn(now, "voice", "a", 2))
		b.save(now)
		b.save(now)
		_, err = os.Stat(b.folder.fileOf(dayOf(now)))
		assert.NoError(t, err, "somebody has deleted the folder")
		assert.EqualValues(t, 5, ask(t, b.History, Query{}).Groups[0].Count)
	})
}

func TestHistory_Limits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder, now := t.TempDir(), time.Now()
		b := newBook(Place{Folder: folder})
		for i := range 500 {
			record := turn(now, "", "a", 2)
			record.Model = "made-up-" + strconv.Itoa(i)
			b.note(record)
		}
		answer := ask(t, b.History, Query{By: []string{"model"}})
		require.Len(t, answer.Groups, 1, "names that no host has make no groups")
		assert.Equal(t, Other, *answer.Groups[0].Model)

		for i := range 2 * maxGroups {
			record := turn(now, "", "a", 2)
			record.Model = "real-" + strconv.Itoa(i)
			b.note(record)
		}
		answer = ask(t, b.History, Query{By: []string{"model"}})
		assert.Len(t, answer.Groups, maxAnswerGroups)
		assert.Equal(t, maxGroups-maxAnswerGroups, answer.MoreGroups)
		assert.EqualValues(t, 500+maxGroups+1, answer.Groups[0].Count, "none is lost")

		old, edge := dayOf(now).AddDate(0, 0, -keptDays), dayOf(now).AddDate(0, 0, -keptDays+1)
		yesterday := dayOf(now).AddDate(0, 0, -1)
		for _, day := range []time.Time{old, edge, yesterday} {
			require.NoError(t, os.WriteFile(b.folder.fileOf(day), []byte("{}"), 0o600))
		}
		b.save(now)
		assert.NoFileExists(t, b.folder.fileOf(old))
		assert.FileExists(t, b.folder.fileOf(edge))
		require.NoError(t, os.Truncate(b.folder.fileOf(edge), maxFolderSize))
		require.NoError(t, b.folder.prune(now))
		assert.NoFileExists(t, b.folder.fileOf(edge), "too large together")
		assert.FileExists(t, b.folder.fileOf(dayOf(now)))
	})
}

// However long it was off and whatever the clock says, there are never many more than keptDays.
func TestHistory_KeepsNoMoreFilesThanDays(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		b := newBook(Place{Folder: t.TempDir()})
		require.NoError(t, b.folder.open())
		for day := 1; day <= keptDays+20; day++ {
			require.NoError(t, os.WriteFile(b.folder.fileOf(dayOf(now).AddDate(0, 0, -day)), []byte("{}"), 0o600))
		}
		for range 30 {
			require.NoError(t, b.folder.prune(now))
		}
		files, err := b.folder.days()
		require.NoError(t, err)
		assert.Len(t, files, keptDays)
	})
}

func TestHistory_MemoryIsBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBook(Place{})
		now := time.Now()
		for hour := range 24 * 6 {
			records := make([]domain.RequestRecord, maxGroups)
			for i := range records {
				records[i] = turn(now.Add(-time.Duration(24*6-hour)*time.Hour), "", "a", 2)
				records[i].Model = "real-" + strconv.Itoa(i)
			}
			b.note(records...)
		}
		size := 0
		for _, day := range b.days {
			size += day.size()
		}
		assert.LessOrEqual(t, size, maxInMemory)
		assert.Greater(t, size, maxInMemory/3)
		assert.NotEmpty(t, ask(t, b.History, Query{}).Groups, "the oldest go first")
	})
}

func TestHistory_RunsAndStops(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "h")
		b := newBook(Place{Folder: folder, Chosen: true})
		b.Start()
		b.source.mu.Lock()
		record := turn(time.Now(), "voice", "a", 2)
		b.source.records = append(b.source.records, &record)
		b.source.mu.Unlock()
		b.Stop()
		b.Stop()
		files, err := b.folder.days()
		require.NoError(t, err)
		assert.Len(t, files, 1)
		assert.Contains(t, b.log.String(), "history of requests is kept")

		off := newBook(Place{Folder: folder, Off: true})
		off.Start()
		off.Stop()
		assert.Contains(t, off.log.String(), "history_folder is off")
	})
}

// A clock that is a year ahead for a while must not cost what was kept.
func TestHistory_WrongClock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		b := newBook(Place{Folder: t.TempDir()})
		b.note(turn(now, "voice", "a", 2))
		b.save(now)
		for day := 1; day < 30; day++ {
			require.NoError(t, os.WriteFile(b.folder.fileOf(dayOf(now).AddDate(0, 0, -day)), []byte("{}"), 0o600))
		}
		for range 5 {
			b.note(turn(now.AddDate(1, 0, 0), "voice", "a", 2))
			b.save(now.AddDate(1, 0, 0))
		}
		files, err := b.folder.days()
		require.NoError(t, err)
		assert.Len(t, files, 31, "all, and one of next year")

		// On its second wrong day it cannot be told from a long break, but one file a day goes.
		for range 30 {
			b.note(turn(now.AddDate(1, 0, 1), "voice", "a", 2))
			b.save(now.AddDate(1, 0, 1))
			time.Sleep(saveEvery)
		}
		files, err = b.folder.days()
		require.NoError(t, err)
		assert.Len(t, files, 31, "one went, and one of the second wrong day came")
		time.Sleep(24 * time.Hour)
		b.save(now.AddDate(1, 0, 1))
		files, err = b.folder.days()
		require.NoError(t, err)
		assert.Len(t, files, 30, "what is too old does go in the end")

		answer := ask(t, b.History, Query{From: now})
		require.Len(t, answer.Groups, 1)
		assert.EqualValues(t, 1, answer.Groups[0].Count, "nothing from a time to come")
	})
}

func TestHistory_NeverWritesThroughALink(t *testing.T) {
	t.Parallel()
	folder, now := t.TempDir(), time.Now()
	elsewhere := filepath.Join(t.TempDir(), "precious")
	require.NoError(t, os.WriteFile(elsewhere, []byte("precious"), 0o600))
	if err := os.Symlink(elsewhere, filepath.Join(folder, tempName)); err != nil {
		t.Skip(err)
	}
	b := newBook(Place{Folder: folder})
	b.note(turn(now, "voice", "a", 2))
	b.save(now)
	text, err := os.ReadFile(elsewhere)
	require.NoError(t, err)
	assert.Equal(t, "precious", string(text))
	info, err := os.Lstat(b.folder.fileOf(dayOf(now)))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
}
