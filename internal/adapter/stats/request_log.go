package stats

import (
	"cmp"
	"hash/maphash"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	// maxRequestRecords bounds the memory that ended requests take, to some 10 MB.
	maxRequestRecords = 20_000

	// maxRecordedName bounds the names that a record keeps, some of which clients choose.
	maxRecordedName = 200

	// hostRowWait is how long after its end a request may still be reported by its host, and
	// maxAwaited how many may wait for that at once.
	hostRowWait = 30 * time.Second
	maxAwaited  = 1000

	// maxSettled is how many finished records wait to be collected. More than that only come
	// together while whoever collects them hangs.
	maxSettled = 50_000

	// minWriteTime is the shortest writing time that says something about speed.
	minWriteTime = 50 * time.Millisecond
)

// RequestLog remembers what the last requests took, and what runs now. It is kept in memory
// only. A nil one follows nothing.
type RequestLog struct {
	since time.Time
	// summaries are the last results, under a lock of their own, so that working one out
	// does not hold up requests.
	summaries map[summaryKey]keptSummaries
	live      map[*domain.RequestProgress]liveRequest
	// chats finds the chat that a request continues, by the hashed keys of earlier turns.
	chats map[uint64]chatTurn
	// speeds is what each model took on each host, for choosing among hosts.
	speeds map[speedKey]*hostSpeed
	// awaited are ended requests that their host has not reported as ended yet, by the name
	// that the host knows them by.
	awaited map[string]awaitedReport
	// recent holds the running sums of what each endpoint did over the last few minutes,
	// by 10 second buckets, so that the overview never walks the records.
	recent map[recentKey]*recentHost
	// ended is a ring once it is full, with the oldest at next.
	ended []endedRequest
	// settled are the records that nothing will change any more, for whoever calls Settled.
	settled   []*domain.RequestRecord
	next      int
	seed      maphash.Seed
	limit     int
	summaryMu sync.Mutex
	mu        sync.Mutex
	settles   bool
}

// liveRequest is what the log knows of a request beyond its progress.
type liveRequest struct {
	reportAt time.Time
	report   *domain.HostRequest // the host's last word, or nil
	chat     string
	keys     chatKeys
}

// awaitedReport is where the record of an ended request is.
type awaitedReport struct {
	record *domain.RequestRecord
	rank   *domain.SentRank
	place  int
}

// endedRequest holds a record, which is replaced and never changed, so that readers need no
// copy of it.
type endedRequest struct {
	record *domain.RequestRecord
	keys   chatKeys
}

// chatKeys are the names under which the next turn may look for this one; 0 is none.
type chatKeys [2]uint64

// chatTurn is what a key stands for, and how many requests here have it.
type chatTurn struct {
	chat  uint64
	users int
}

// NewRequestLog returns an empty log.
func NewRequestLog() *RequestLog { return newRequestLog(maxRequestRecords) }

func newRequestLog(limit int) *RequestLog {
	return &RequestLog{
		awaited: make(map[string]awaitedReport),
		live:    make(map[*domain.RequestProgress]liveRequest),
		chats:   make(map[uint64]chatTurn),
		speeds:  make(map[speedKey]*hostSpeed),
		// With a new seed after each start, a chat's name tells nothing about its key.
		seed:      maphash.MakeSeed(),
		since:     time.Now(),
		summaries: make(map[summaryKey]keptSummaries),
		limit:     limit,
	}
}

// Since returns when the log began, and how many requests it remembers at most.
func (l *RequestLog) Since() (began time.Time, limit int) { return l.since, l.limit }

// Begin follows a request until Finish. chat is how the balancer recognises its chat.
func (l *RequestLog) Begin(about domain.RequestAbout, chat domain.StickyAffinity) *domain.RequestProgress {
	if l == nil {
		return nil
	}
	about.ID, about.Client = recordedName(about.ID), recordedName(about.Client)
	about.Task, about.Model = recordedName(about.Task), recordedName(about.Model)
	progress := domain.NewRequestProgress(about)

	l.mu.Lock()
	defer l.mu.Unlock()
	var entry liveRequest
	if len(chat.Tags) > 0 { // otherwise the keys stand for a client rather than for a chat
		entry.chat, entry.keys = l.fileChat(about.Client, chat)
	}
	l.live[progress] = entry
	return progress
}

// recordedName returns a copy, because a name cut out of a request would keep all of it.
func recordedName(name string) string {
	return strings.Clone(strings.ToValidUTF8(name[:min(len(name), maxRecordedName)], ""))
}

// fileChat finds the chat that a request goes on with, or begins one. The caller holds the lock.
func (l *RequestLog) fileChat(client string, chat domain.StickyAffinity) (name string, keys chatKeys) {
	keys[0] = l.chatKey(client, chat.Key)
	if chat.Also != "" {
		keys[1] = l.chatKey(client, chat.Also)
	}
	id := keys[0]
	earlier := chat.Lookup
	if earlier == nil {
		earlier = []string{chat.Key}
	}
	for _, key := range earlier {
		if turn, ok := l.chats[l.chatKey(client, key)]; ok {
			id = turn.chat
			break
		}
	}
	for _, key := range keys {
		if key != 0 {
			l.chats[key] = chatTurn{chat: id, users: l.chats[key].users + 1}
		}
	}
	return strconv.FormatUint(id, 36), keys
}

// forgetKeys takes back what fileChat did for one request. The caller holds the lock.
func (l *RequestLog) forgetKeys(keys chatKeys) {
	for _, key := range keys {
		if turn := l.chats[key]; turn.users > 1 {
			turn.users--
			l.chats[key] = turn
		} else {
			delete(l.chats, key)
		}
	}
}

func (l *RequestLog) chatKey(client, key string) uint64 {
	var h maphash.Hash
	h.SetSeed(l.seed)
	_, _ = h.WriteString(client)
	_ = h.WriteByte(0)
	_, _ = h.WriteString(key)
	return h.Sum64()
}

// Finish files a request that has ended. It counts once, however many hosts it went to, and
// not at all if it went to none: refusals of a full queue would push out all the others.
// Only the first call for a request does anything.
func (l *RequestLog) Finish(progress *domain.RequestProgress, outcome domain.RequestOutcome) {
	if l == nil || progress == nil {
		return
	}
	now, at := time.Now(), progress.Snapshot()

	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.live[progress]
	if !ok {
		return
	}
	delete(l.live, progress)
	if at.Attempts == 0 {
		l.forgetKeys(entry.keys)
		if !outcome.ViaOlla {
			l.settle(notStarted(&at, now, outcome))
		}
		return
	}
	record := newRecord(&at, now, outcome)
	record.Chat = entry.chat
	reported := entry.report != nil && entry.report.ID == at.HostID && entry.report.State == hostEnded
	if reported {
		record = withHostReport(record, entry.report)
	}
	if record.Host != "" {
		l.recentOf(record.Host, record.Behind).addRecord(record, now)
	}
	place := l.file(endedRequest{record: record, keys: entry.keys})
	if at.HostID == "" || reported || !l.await(at.HostID, awaitedReport{record: record, rank: at.Rank, place: place}) {
		l.settle(record)
	}
}

// Refuse notes a request that was turned away before Begin.
func (l *RequestLog) Refuse(about domain.RequestAbout, code string) {
	if l == nil {
		return
	}
	about.Client, about.Task, about.Model = recordedName(about.Client), recordedName(about.Task), recordedName(about.Model)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settle(notStarted(&domain.RequestSnapshot{RequestAbout: about}, time.Now(), domain.RequestOutcome{Refused: code}))
}

// notStarted is the record of a request that no host got. The log itself leaves it out.
func notStarted(at *domain.RequestSnapshot, now time.Time, outcome domain.RequestOutcome) *domain.RequestRecord {
	took := now.Sub(at.Started).Seconds()
	record := &domain.RequestRecord{
		Started: at.Started, Ended: now, Model: at.Model, Client: at.Client, Task: at.Task, Rank: at.RequestAbout.Rank,
		End: domain.EndRefused, Refusal: cmp.Or(outcome.Refused, domain.RefusedOther), TotalS: took, LineS: domain.Known(took),
	}
	if outcome.ClientGone {
		record.End, record.Refusal = domain.EndClientGone, ""
	}
	return record
}

// KeepSettled has the log collect finished records for Settled.
func (l *RequestLog) KeepSettled() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settles = true
}

// settle notes that record is final, and adds it to what the hosts have measured. The caller
// holds the lock.
func (l *RequestLog) settle(record *domain.RequestRecord) {
	if l.settles && len(l.settled) < maxSettled {
		l.settled = append(l.settled, record)
	}
	l.measure(record)
}

// Settled returns the requests that have ended since the last call, in no order, those that no
// host got included. One that its host may still report comes later, unless all is set. The
// records must not be changed.
func (l *RequestLog) Settled(all bool) []*domain.RequestRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dropOldAwaited()
	if all {
		for id, awaited := range l.awaited {
			delete(l.awaited, id)
			l.settle(awaited.record)
		}
	}
	settled := l.settled
	l.settled = nil
	return settled
}

// file adds an ended request in place of the oldest, and returns where it is. The caller holds the lock.
func (l *RequestLog) file(ended endedRequest) (place int) {
	if len(l.ended) < l.limit {
		l.ended = append(l.ended, ended)
		return len(l.ended) - 1
	}
	oldest := l.ended[l.next]
	l.forgetKeys(oldest.keys)
	place = l.next
	l.ended[place] = ended
	l.next = (l.next + 1) % l.limit
	return place
}

// newRecord works out the times of a request that ended at now.
func newRecord(at *domain.RequestSnapshot, now time.Time, outcome domain.RequestOutcome) *domain.RequestRecord {
	answer := at.Answer
	outcome.HostStatus = at.HostStatus
	record := &domain.RequestRecord{
		Started: at.Started, Ended: now, ID: at.ID, Model: recordedName(at.Model), Host: at.Host, Behind: at.Behind, Client: at.Client, Task: at.Task,
		End: outcome.End(answer.End), TotalS: now.Sub(at.Started).Seconds(), Attempts: at.Attempts, Stream: at.Stream,
		PromptTokens: answer.Prompt, CachedTokens: answer.Cached, OutputTokens: answer.Output, ThinkingTokens: answer.Thinking,
		Rank: at.RequestAbout.Rank, WentAhead: at.WentAhead, Refusal: outcome.Refused,
	}
	waited := at.Sent.Sub(at.Started).Seconds()
	record.WaitS, record.LineS = domain.Known(waited), domain.Known(waited)
	switch {
	case !at.FirstToken.IsZero():
		read := at.FirstToken.Sub(at.Sent).Seconds()
		if own := answer.ReadS; own.Known && own.Value <= read {
			// The rest of the time until the first token was spent in the host's own queue.
			record.WaitS, read = domain.Known(waited+read-own.Value), own.Value
		} else {
			record.ReadMayWait = true
		}
		record.ReadS, record.WriteS = domain.Known(read), domain.Known(now.Sub(at.FirstToken).Seconds())
		record.WriteMayPause = at.MayPause
	case answer.ReadS.Known && answer.WriteS.Known && waited+answer.ReadS.Value+answer.WriteS.Value <= record.TotalS:
		record.ReadS, record.WriteS = answer.ReadS, answer.WriteS
		record.WaitS = domain.Known(record.TotalS - answer.ReadS.Value - answer.WriteS.Value)
	}
	record.WriteTPS = writeSpeed(record, answer.WriteS)
	return record
}

// writeSpeed prefers the host's own measurement, which a slow client does not lengthen. A
// time that may include pauses says nothing about the speed.
func writeSpeed(record *domain.RequestRecord, own domain.Maybe[float64]) domain.Maybe[float64] {
	seconds := record.WriteS
	if own.Known && own.Value > 0 {
		seconds = own
	} else if record.WriteMayPause {
		return domain.Maybe[float64]{}
	}
	if !record.OutputTokens.Known || record.OutputTokens.Value <= 0 || !seconds.Known || seconds.Value < minWriteTime.Seconds() {
		return domain.Maybe[float64]{}
	}
	return domain.Known(float64(record.OutputTokens.Value) / seconds.Value)
}

// records returns the ended requests, oldest first, of one client or of all if nil. They
// must not be changed.
func (l *RequestLog) records(client *string) []*domain.RequestRecord {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	records := make([]*domain.RequestRecord, 0, len(l.ended))
	for i := range l.ended {
		record := l.ended[(l.next+i)%len(l.ended)].record
		if client == nil || record.Client == *client {
			records = append(records, record)
		}
	}
	return records
}

// Recent returns up to limit of the last requests that ended, newest first, of one client or
// of all if nil.
func (l *RequestLog) Recent(client *string, limit int) []domain.RequestRecord {
	records := l.records(client)
	recent := make([]domain.RequestRecord, 0, min(max(0, limit), len(records)))
	for i := len(records) - 1; i >= 0 && len(recent) < limit; i-- {
		recent = append(recent, *records[i])
	}
	return recent
}
