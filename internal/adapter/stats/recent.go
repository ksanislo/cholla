package stats

import (
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	// RecentWindow is the span the overview's numbers cover. It is the one constant for the
	// window; the page updates with the rhythm it has.
	RecentWindow = 5 * time.Minute

	// recentBucketS is the width of a bucket: running sums are kept per 10 seconds, so a
	// look over the window never walks the records.
	recentBucketS = 10
)

// recentKey names what a line of numbers is about: an endpoint, and the machine that answered
// behind a link where there is one.
type recentKey struct{ host, behind string }

// recentBucket is the running sum of one 10 second span.
type recentBucket struct {
	turns                     int
	readTokens, readSeconds   float64
	writeTokens, writeSeconds float64
}

// recentHost is one endpoint's buckets, by the second each began at, and the last speeds
// measured for it, which stand past the window.
type recentHost struct {
	buckets map[int64]*recentBucket
	last    *domain.RecentLast
}

// addRecord takes in a request that ended. The caller holds the lock.
func (h *recentHost) addRecord(record *domain.RequestRecord, now time.Time) {
	// Prune here and not only on a look: a node that serves traffic with the dashboard shut
	// would otherwise keep a bucket for every 10 second span in which a request ended.
	h.prune(now)
	b := h.bucket(now)
	if record.End.Completed() {
		b.turns++
	}
	if unread := record.UncachedTokens(); unread.Known && unread.Value > 0 && record.ReadS.Known && record.ReadS.Value > 0 && !record.ReadMayWait {
		b.readTokens += float64(unread.Value)
		b.readSeconds += record.ReadS.Value
		h.noteRead(float64(unread.Value)/record.ReadS.Value, now)
	}
	if record.OutputTokens.Known && record.OutputTokens.Value > 0 {
		b.writeTokens += float64(record.OutputTokens.Value)
		if seconds := recordWriteSeconds(record); seconds > 0 {
			b.writeSeconds += seconds
			h.noteWrite(float64(record.OutputTokens.Value)/seconds, now)
		}
	}
}

// recordWriteSeconds is the time the answer took to write, by the host's own speed where it
// has one, which a slow client does not lengthen.
func recordWriteSeconds(record *domain.RequestRecord) float64 {
	if !record.OutputTokens.Known || record.OutputTokens.Value <= 0 {
		return 0
	}
	written := float64(record.OutputTokens.Value)
	if speed := record.WriteTPS; speed.Known && speed.Value > 0 {
		return written / speed.Value
	}
	if seconds := record.WriteS; seconds.Known && !record.WriteMayPause && seconds.Value >= minWriteTime.Seconds() {
		// The same floor as everywhere else a write speed is worked out: a write shorter than
		// minWriteTime says nothing about speed, so it lands as not measured rather than as a
		// very fast rate.
		return seconds.Value
	}
	return 0
}

// addHostRow takes in a request of another client that a host says has ended. Its numbers are
// the host's own, and there is no time for when it ended, so it lands in the bucket of now.
func (h *recentHost) addHostRow(row *domain.HostRequest, now time.Time) {
	h.prune(now)
	b := h.bucket(now)
	if domain.EndOf(row.Finish).Completed() {
		b.turns++
	}
	// A reading that contradicts its own times says nothing about the speed.
	if !row.ReadingContradictsTime() && row.Prompt.Known && row.Reused.Known && row.Prompt.Value > row.Reused.Value &&
		row.ReadS.Known && row.ReadS.Value > 0 {
		unread := float64(row.Prompt.Value - row.Reused.Value)
		b.readTokens += unread
		b.readSeconds += row.ReadS.Value
		h.noteRead(unread/row.ReadS.Value, now)
	}
	if row.Output.Known && row.Output.Value > 0 {
		written := float64(row.Output.Value)
		b.writeTokens += written
		switch {
		case row.TPS.Known && row.TPS.Value > 0:
			b.writeSeconds += written / row.TPS.Value
			h.noteWrite(row.TPS.Value, now)
		case row.WriteS.Known && row.WriteS.Value > 0:
			b.writeSeconds += row.WriteS.Value
			h.noteWrite(written/row.WriteS.Value, now)
		}
	}
}

// noteRead and noteWrite keep the last measured speed of each kind, and when it was. The
// caller holds the lock.
func (h *recentHost) noteRead(rate float64, at time.Time) {
	if rate <= 0 {
		return
	}
	if h.last == nil {
		h.last = &domain.RecentLast{At: at}
	}
	h.last.ReadTPS = domain.Known(rate)
	h.last.At = at
}

func (h *recentHost) noteWrite(rate float64, at time.Time) {
	if rate <= 0 {
		return
	}
	if h.last == nil {
		h.last = &domain.RecentLast{At: at}
	}
	h.last.WriteTPS = domain.Known(rate)
	h.last.At = at
}

// bucket returns the bucket of the 10 seconds now falls in. The caller holds the lock.
func (h *recentHost) bucket(now time.Time) *recentBucket {
	start := now.Unix() / recentBucketS * recentBucketS
	if h.buckets == nil {
		h.buckets = make(map[int64]*recentBucket)
	}
	b := h.buckets[start]
	if b == nil {
		b = &recentBucket{}
		h.buckets[start] = b
	}
	return b
}

// prune drops the buckets that have slid out of the window. The caller holds the lock.
func (h *recentHost) prune(now time.Time) {
	// A bucket covers its ten seconds, so one that ended before the window began has gone.
	oldest := now.Add(-RecentWindow).Unix() - recentBucketS
	for start := range h.buckets {
		if start <= oldest {
			delete(h.buckets, start)
		}
	}
}

// RecentPerf is what host did over the last RecentWindow, or nil where nothing is known of
// it: no turn in the window and no speed ever measured. behind names the machine that
// answered, for a request that went through a linked gateway.
func (l *RequestLog) RecentPerf(host, behind string) *domain.RecentPerf {
	if l == nil || host == "" {
		return nil
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.recent[recentKey{host: host, behind: behind}]
	if h == nil {
		return nil
	}
	h.prune(now)
	var sum recentBucket
	for _, b := range h.buckets {
		sum.turns += b.turns
		sum.readTokens += b.readTokens
		sum.readSeconds += b.readSeconds
		sum.writeTokens += b.writeTokens
		sum.writeSeconds += b.writeSeconds
	}
	if sum.turns == 0 && h.last == nil {
		return nil
	}
	// Since the start where that is less than the window, so a fresh start does not read as
	// a slow host.
	seconds := RecentWindow.Seconds()
	if uptime := now.Sub(l.since).Seconds(); uptime < seconds {
		seconds = max(uptime, 1)
	}
	perf := &domain.RecentPerf{WindowS: int(seconds), Turns: sum.turns, TurnsPerMin: float64(sum.turns) / seconds * 60}
	if sum.readSeconds > 0 {
		perf.ReadTPS = new(sum.readTokens / sum.readSeconds)
	}
	if sum.writeSeconds > 0 {
		perf.WriteTPS = new(sum.writeTokens / sum.writeSeconds)
		perf.TotalWriteTPS = new(sum.writeTokens / seconds)
	}
	if h.last != nil {
		last := *h.last
		perf.Last = &last
	}
	return perf
}

// NoteForeignRequests counts the requests of others that endpoint says have ended, each once:
// the ones this process sent carry the mark of its attempts and are counted where they end.
func (l *RequestLog) NoteForeignRequests(endpoint string, rows []domain.HostRequest) {
	if l == nil || endpoint == "" || len(rows) == 0 {
		return
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range rows {
		row := &rows[i]
		if row.ID == "" || domain.IsOwnAttempt(row.ID) {
			continue
		}
		l.recentOf(endpoint, "").addHostRow(row, now)
	}
}

// recentOf returns the line of numbers of one endpoint, begun if need be. The caller holds
// the lock.
func (l *RequestLog) recentOf(host, behind string) *recentHost {
	if l.recent == nil {
		l.recent = make(map[recentKey]*recentHost)
	}
	key := recentKey{host: host, behind: behind}
	h := l.recent[key]
	if h == nil {
		h = &recentHost{}
		l.recent[key] = h
	}
	return h
}
