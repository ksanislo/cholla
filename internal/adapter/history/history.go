// Package history keeps what groups of requests took, hour by hour and for months: numbers and
// names only. It answers which group got slower, since when, and where the time went.
//
// Requests never wait for it. They leave their record with the log of requests, and one
// goroutine here collects, adds up and writes.
package history

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util/statefolder"
)

const (
	collectEvery = 5 * time.Second
	// saveEvery is about how much a crash can lose.
	saveEvery = 2 * time.Minute

	// stopWait is for a disk that hangs. It counts from after the last request, when the time
	// to shut down may be used up already.
	stopWait = 3 * time.Second

	// maxQuestions are answered at once, since each may read all files. Others wait for
	// turnWait, and are then told to come back after RetryAfter.
	maxQuestions = 2
	turnWait     = 3 * time.Second
	RetryAfter   = 5 * time.Second

	// maxGroups is how many groups an hour has before the rest is put together.
	maxGroups = 200
	// maxInMemory bounds the entries that no file has, some 1 to 5 KB each.
	maxInMemory = 10_000
	// maxKnownModels bounds the names that are remembered as known.
	maxKnownModels = 5_000
)

// Source is where finished requests come from.
type Source interface {
	KeepSettled()
	Settled(all bool) []*domain.RequestRecord
}

// Place is where the files go.
type Place struct {
	// Lock is that of Folder, if other parts of this Olla write there too.
	Lock *statefolder.Lock
	// Folder is empty for none.
	Folder string
	// Chosen is set if somebody asked for that folder. Otherwise it is a guess, which is
	// dropped if Olla may not write there.
	Chosen bool
	// Off is set if nobody wants files.
	Off bool
}

// History keeps the entries. Those of files that are complete stay on disk.
type History struct {
	source  Source
	knows   func(model string) bool
	logger  logger.StyledLogger
	folder  *folder // nil to keep everything in memory
	days    map[time.Time]*day
	models  map[string]string // known names by their lower case
	done    chan struct{}
	stop    chan struct{}
	answers map[string]keptAnswer
	// asked are the questions that somebody works out, by key. Whoever asks the same waits.
	asked map[string]*asked
	// turns has a place for each question that is being answered, and closing is closed once
	// none will be any more.
	turns   chan struct{}
	closing chan struct{}
	problem string
	place   Place
	stopped sync.Once
	closed  sync.Once
	// mu is never held while a request waits for it, nor while a question reads files.
	mu sync.Mutex
	// owned is set while the folder is ours and nobody else's.
	owned bool
}

// day is what is in memory of one day.
type day struct {
	entries map[time.Time]map[group]*tally
	// foreign are lines of the file that have something in it that this version does not
	// know. They are written again as they are.
	foreign [][]byte
	// loaded is set once the file is part of entries and foreign, and changed when they are
	// not the same as the file.
	loaded  bool
	changed bool
}

// New returns a history that nothing is in yet. knows says whether a host lists a model.
func New(source Source, place Place, knows func(model string) bool, logger logger.StyledLogger) *History {
	h := &History{
		source: source, place: place, knows: knows, logger: logger,
		days: make(map[time.Time]*day), models: make(map[string]string), answers: make(map[string]keptAnswer), asked: make(map[string]*asked),
		done: make(chan struct{}), stop: make(chan struct{}), turns: make(chan struct{}, maxQuestions), closing: make(chan struct{}),
	}
	if place.Folder != "" && !place.Off {
		if place.Lock == nil {
			place.Lock = statefolder.New(place.Folder)
		}
		h.folder = &folder{path: place.Folder, lock: place.Lock}
	}
	return h
}

// Start begins to collect, in the background: not even the start waits for the disk.
func (h *History) Start() {
	h.source.KeepSettled()
	go h.run()
}

// EndQuestions ends those that are being answered, and refuses new ones. A server that stops
// would wait for them.
func (h *History) EndQuestions() { h.closed.Do(func() { close(h.closing) }) }

// Stop writes what there is, or gives up after a moment.
func (h *History) Stop() {
	h.EndQuestions()
	h.stopped.Do(func() { close(h.stop) })
	select {
	case <-h.done:
	case <-time.After(stopWait):
		h.logger.Warn("The history of requests is not written completely, the disk takes too long")
	}
}

func (h *History) run() {
	defer close(h.done)
	h.save(time.Now())
	h.announce()
	ticker := time.NewTicker(collectEvery)
	defer ticker.Stop()
	saved := time.Now()
	for {
		select {
		case <-h.stop:
			h.collect(true)
			h.save(time.Now())
			h.release()
			return
		case <-ticker.C:
			h.collect(false)
			if time.Since(saved) >= saveEvery {
				h.save(time.Now())
				saved = time.Now()
			}
		}
	}
}

const howToKeep = "To keep it, set history_folder in the config, or StateDirectory= in the systemd unit"

func (h *History) announce() {
	h.mu.Lock()
	problem := h.problem
	h.mu.Unlock()
	switch {
	case h.place.Off:
		h.logger.Info("The history of requests is only kept in memory, history_folder is off")
	case h.folder == nil:
		h.logger.Info("The history of requests is only kept in memory, there is no folder for it. " + howToKeep)
	case problem == "":
		h.logger.Info("The history of requests is kept", "folder", h.place.Folder, "days", keptDays)
	}
}

// collect adds up the requests that have ended since the last time.
func (h *History) collect(all bool) {
	records := h.source.Settled(all)
	if len(records) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, record := range records {
		h.add(record)
	}
	h.trim()
}

// add puts a request into its hour. The caller holds the lock.
func (h *History) add(record *domain.RequestRecord) {
	hour := record.Ended.UTC().Truncate(time.Hour)
	day := h.day(dayOf(hour))
	day.changed = true
	day.of(hour, h.groupOf(record)).add(record)
}

// day returns what is in memory of a day. The caller holds the lock.
func (h *History) day(date time.Time) *day {
	if h.days[date] == nil {
		h.days[date] = &day{entries: make(map[time.Time]map[group]*tally)}
	}
	return h.days[date]
}

// of returns the tally of a group in an hour. Once the hour has too many, that of all others.
func (d *day) of(hour time.Time, g group) *tally {
	groups := d.entries[hour]
	if groups == nil {
		groups = make(map[group]*tally)
		d.entries[hour] = groups
	}
	if groups[g] == nil && len(groups) >= maxGroups {
		g = otherGroup
	}
	if groups[g] == nil {
		groups[g] = &tally{}
	}
	return groups[g]
}

// groupOf names what a request belongs to. Only the model can be a name that a client made up.
func (h *History) groupOf(record *domain.RequestRecord) group {
	g := group{Task: record.Task, Client: record.Client, Host: record.Host, Behind: record.Behind, Model: h.modelName(record.Model), Rank: noRank}
	if record.Host == "" && record.Task != "" {
		g.Model = "" // it was not decided yet
	}
	if record.Rank.Known {
		g.Rank = int(min(max(record.Rank.Value, 0), domain.MaxRank))
	}
	return g
}

// modelName returns the name as it was first written, since case does not count, and Other if
// no host has listed it.
func (h *History) modelName(name string) string {
	if name == "" {
		return ""
	}
	lower := strings.ToLower(name)
	if known, ok := h.models[lower]; ok {
		return known
	}
	if len(h.models) >= maxKnownModels || !h.knows(name) {
		return Other
	}
	h.models[lower] = name
	return name
}

// trim drops the oldest days while too much is in memory only. A day goes as a whole, or what
// is left of it would take the place of its file. The caller holds the lock.
func (h *History) trim() {
	count := 0
	for _, day := range h.days {
		count += day.size()
	}
	for _, date := range slices.SortedFunc(maps.Keys(h.days), time.Time.Compare) {
		if count <= maxInMemory {
			return
		}
		count -= h.days[date].size()
		delete(h.days, date)
	}
}

func (d *day) size() (entries int) {
	for _, groups := range d.entries {
		entries += len(groups)
	}
	return entries
}

// save writes the days that have changed. Whatever goes wrong is said once, and tried again
// the next time.
func (h *History) save(now time.Time) {
	if h.folder == nil {
		return
	}
	err := h.saveDays(now)
	if err != nil && !h.place.Chosen && !h.folder.held && notWritable(err) {
		h.mu.Lock()
		h.folder = nil
		h.mu.Unlock()
		return
	}
	h.report(err)
}

func (h *History) saveDays(now time.Time) error {
	if err := h.folder.open(); err != nil {
		return err
	}
	h.mu.Lock()
	h.owned = true
	h.day(dayOf(now)) // so that what is there of today is read, and its groups count
	dates := slices.SortedFunc(maps.Keys(h.days), time.Time.Compare)
	h.mu.Unlock()
	for _, date := range dates {
		if err := h.saveDay(date, now); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				h.release() // the folder is gone, and with it the lock
			}
			return err
		}
	}
	return h.folder.prune(now)
}

// release gives the folder up.
func (h *History) release() {
	if h.folder == nil {
		return
	}
	h.mu.Lock()
	h.owned = false
	h.mu.Unlock()
	h.folder.close()
}

// saveDay writes one day, and forgets it if nothing more will come.
func (h *History) saveDay(date, now time.Time) error {
	if err := h.load(date); err != nil {
		return err
	}
	h.mu.Lock()
	day := h.days[date]
	var text []byte
	if day != nil && day.changed {
		text = day.text()
		day.changed = false
	}
	h.mu.Unlock()
	if text != nil {
		if err := h.folder.write(date, text); err != nil {
			h.mu.Lock()
			day.changed = true
			h.mu.Unlock()
			return err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// Its last requests may take a minute until their hosts have reported them.
	if day != nil && !day.changed && now.Sub(date) > 25*time.Hour {
		delete(h.days, date)
	}
	return nil
}

// load adds the file of a day to what is in memory of it, the first time. Only the goroutine
// that saves calls it, so the day cannot be loaded meanwhile.
func (h *History) load(date time.Time) error {
	h.mu.Lock()
	needed := h.days[date] != nil && !h.days[date].loaded
	h.mu.Unlock()
	if !needed {
		return nil
	}
	var entries []*entry
	var foreign [][]byte
	damaged, err := h.folder.read(date, func(e *entry, line []byte, pure bool) error {
		if pure {
			entries = append(entries, e)
		} else {
			foreign = append(foreign, bytes.Clone(line))
		}
		return nil
	})
	if err != nil {
		return err // and the file stays as it is
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	day := h.days[date]
	if day == nil {
		return nil // too much was in memory
	}
	for _, e := range entries {
		day.of(e.Hour, e.group).merge(&e.tally)
		if e.Model != "" && e.Model != Other && len(h.models) < maxKnownModels {
			lower := strings.ToLower(e.Model)
			h.models[lower] = cmp.Or(h.models[lower], e.Model)
		}
	}
	day.foreign, day.loaded = foreign, true
	if damaged > 0 {
		h.logger.Warn("Some lines in the history of requests cannot be read and are left out", "day", date.Format(time.DateOnly), "lines", damaged)
		day.changed = true
	}
	return nil
}

// text returns the day's file. If that would be too large, the smallest groups are not in it.
func (d *day) text() []byte {
	type line struct {
		hour time.Time
		text []byte
		n    int64
	}
	var lines []line
	for hour, groups := range d.entries {
		for g, t := range groups {
			if text, err := json.Marshal(entry{Hour: hour, group: g, tally: *t}); err == nil {
				lines = append(lines, line{hour: hour, text: text, n: t.count()})
			}
		}
	}
	slices.SortFunc(lines, func(x, y line) int { return cmp.Or(cmp.Compare(y.n, x.n), bytes.Compare(x.text, y.text)) })
	size := 0
	for _, text := range d.foreign {
		size += len(text) + 1
	}
	for i := range lines {
		if size += len(lines[i].text) + 1; size > maxFileSize {
			lines = lines[:i]
			break
		}
	}
	slices.SortStableFunc(lines, func(x, y line) int { return x.hour.Compare(y.hour) })
	out := make([]byte, 0, size)
	for _, text := range d.foreign {
		out = append(append(out, text...), '\n')
	}
	for i := range lines {
		out = append(append(out, lines[i].text...), '\n')
	}
	return out
}

// report logs a problem when it begins and when it ends.
func (h *History) report(err error) {
	problem := ""
	if err != nil {
		problem = explain(err)
	}
	h.mu.Lock()
	before := h.problem
	h.problem = problem
	h.mu.Unlock()
	switch {
	case problem != "" && before == "":
		h.logger.Warn("The history of requests cannot be written and is only kept in memory until it can", "folder", h.place.Folder, "error", problem)
	case problem == "" && before != "":
		h.logger.Info("The history of requests can be written again", "folder", h.place.Folder)
	}
}
