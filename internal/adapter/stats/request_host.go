package stats

import (
	"cmp"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// hostEnded is the state of a request that a host has finished with.
const hostEnded = "ended"

// maxReportAge is how long a host's word about a running request counts. It is asked every
// two seconds, and may miss a turn.
const maxReportAge = 7 * time.Second

// ExpectsNews reports whether endpoint may still have something to say about a request: one
// that runs there, or one that has just ended.
func (l *RequestLog) ExpectsNews(endpoint string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dropOldAwaited()
	for _, awaited := range l.awaited {
		if awaited.record.Host == endpoint {
			return true
		}
	}
	for progress := range l.live {
		if at := progress.Snapshot(); at.HostID != "" && at.Host == endpoint {
			return true
		}
	}
	return false
}

// OwnRequests returns the IDs under which endpoint may list requests of ours: those that run
// there, and those that ended while it has not said so yet.
func (l *RequestLog) OwnRequests(endpoint string) map[string]struct{} {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	own := make(map[string]struct{}, len(l.live))
	for id, awaited := range l.awaited {
		if awaited.record.Host == endpoint {
			own[id] = struct{}{}
		}
	}
	for progress := range l.live {
		if at := progress.Snapshot(); at.HostID != "" && at.Host == endpoint {
			own[at.HostID] = struct{}{}
		}
	}
	return own
}

// NoteHostRequests takes in what endpoint says about its requests. Those that are not ours,
// or were sent to another host in the meantime, are ignored. It returns those that show that
// their key has a limit for the rank there.
func (l *RequestLog) NoteHostRequests(endpoint string, report domain.HostRequests) (lowered []domain.LoweredRank) {
	if l == nil {
		return nil
	}
	noteRank := func(sent *domain.SentRank, row *domain.HostRequest) {
		if sent.Note(row.Rank) {
			lowered = append(lowered, domain.LoweredRank{Client: sent.Client, Sent: sent.Rank, Used: int(row.Rank.Value)})
		}
	}
	now := time.Now()
	rows := make(map[string]*domain.HostRequest, len(report.Live)+len(report.Ended))
	for i := range report.Live {
		rows[report.Live[i].ID] = &report.Live[i]
	}
	for i := range report.Ended {
		report.Ended[i].State = hostEnded
		rows[report.Ended[i].ID] = &report.Ended[i]
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	for progress, entry := range l.live {
		at := progress.Snapshot()
		if row := rows[at.HostID]; at.HostID != "" && at.Host == endpoint && row != nil {
			kept := *row
			entry.report, entry.reportAt = &kept, now
			noteRank(at.Rank, row)
			l.live[progress] = entry
		}
	}
	for id, awaited := range l.awaited {
		row := rows[id]
		if row == nil || row.State != hostEnded || awaited.record.Host != endpoint {
			continue
		}
		delete(l.awaited, id)
		noteRank(awaited.rank, row)
		record := withHostReport(awaited.record, row)
		if ended := &l.ended[awaited.place]; ended.record == awaited.record {
			ended.record = record
		}
		l.settle(record)
	}
	return lowered
}

// await keeps in mind that a host may still report an ended request, and returns false if too
// many do already. The caller holds the lock.
func (l *RequestLog) await(id string, awaited awaitedReport) bool {
	if len(l.awaited) >= maxAwaited {
		l.dropOldAwaited()
	}
	if len(l.awaited) >= maxAwaited {
		return false
	}
	l.awaited[id] = awaited
	return true
}

func (l *RequestLog) dropOldAwaited() {
	for id, awaited := range l.awaited {
		if time.Since(awaited.record.Ended) > hostRowWait {
			delete(l.awaited, id)
			l.settle(awaited.record)
		}
	}
}

// withHostReport returns a copy of record with what its host knows better: how long the
// request waited there, was read, written and paused, and the numbers that the answer left out.
func withHostReport(record *domain.RequestRecord, row *domain.HostRequest) *domain.RequestRecord {
	better := *record
	if better.Model == "" {
		better.Model = recordedName(row.Model)
	}
	if better.End == domain.EndUnknown {
		better.End = domain.EndOf(row.Finish)
	}
	fill := func(to *domain.Maybe[int64], from domain.Maybe[int64]) {
		if !to.Known && from.Known && from.Value >= 0 {
			*to = from
		}
	}
	fill(&better.PromptTokens, row.Prompt)
	fill(&better.CachedTokens, row.Reused)
	fill(&better.OutputTokens, row.Output)
	better.CachedFrom, better.OthersRunning = recordedName(row.ReusedFrom), row.Others

	read, write := row.ReadS, row.WriteS
	wrong := row.ReadingContradictsTime()
	if wrong {
		better.CachedTokens = domain.Maybe[int64]{}
		read = domain.Known(row.FirstTokenS.Value - row.WaitS.Value - max(0, row.PausedS.Value))
		better.ReadMayWait = true
	}

	paused := max(0, row.PausedS.Value)
	if paused > 0 {
		// The host's times are without its pauses. Those measured here are not, and nobody
		// says which of them was longer for it, so they cannot stand in for the host's.
		better.ReadS, better.WriteS, better.WriteTPS = domain.Maybe[float64]{}, domain.Maybe[float64]{}, domain.Maybe[float64]{}
		better.PausedS, better.ReadMayWait = row.PausedS, wrong
	}
	if row.PausedS.Known {
		better.WriteMayPause = false
	}
	if !read.Known {
		read = better.ReadS
	}
	if !write.Known {
		write = better.WriteS
	}
	if rest := better.TotalS - read.Value - write.Value - paused; read.Known && write.Known && read.Value >= 0 && write.Value >= 0 && rest >= 0 {
		// Whatever is left was spent waiting, here or there.
		better.WaitS, better.ReadS, better.WriteS, better.PausedS = domain.Known(rest), read, write, row.PausedS
		better.ReadMayWait = better.ReadMayWait && (wrong || !row.ReadS.Known)
		better.WriteMayPause = better.WriteMayPause && !row.WriteS.Known
	}
	if row.TPS.Known && row.TPS.Value > 0 {
		better.WriteTPS = row.TPS
	} else if row.WriteS.Known || !better.WriteTPS.Known {
		better.WriteTPS = writeSpeed(&better, row.WriteS)
	}
	return &better
}

// States of a live request.
const (
	stateWaiting = "waiting" // here or at its host, with nothing read yet
	stateReading = "reading"
	stateWriting = "writing"
	statePaused  = "paused"
	// stateRunning is for an answer in one piece from a host that does not say more.
	stateRunning = "running"
)

// LiveRequest is a request that has not ended.
type LiveRequest struct {
	Started time.Time `json:"started"`
	// WaitsFor is set while only recent chats on a host keep it waiting.
	WaitsFor *domain.WaitFor `json:"waits_for,omitempty"`
	ID       string          `json:"id"`
	State    string          `json:"state"`
	Model    string          `json:"model,omitempty"`
	Host     string          `json:"host,omitempty"` // empty while it waits for a place on any
	// Behind names the machine that answered, when a peer says which of its hosts it was.
	// Empty until its answer says so, and then Host stands for it.
	Behind string `json:"behind,omitempty"`
	Client string `json:"client,omitempty"`
	Task   string `json:"task,omitempty"`
	Chat   string `json:"chat,omitempty"`
	// WaitS is how long it waited until it was sent to its host.
	WaitS        domain.Maybe[float64] `json:"wait_s,omitzero"`
	WriteTPS     domain.Maybe[float64] `json:"write_tps,omitzero"` // over the last seconds
	PromptTokens domain.Maybe[int64]   `json:"prompt_tokens,omitzero"`
	CachedTokens domain.Maybe[int64]   `json:"cached_tokens,omitzero"`
	OutputTokens domain.Maybe[int64]   `json:"output_tokens,omitzero"`
	TotalS       float64               `json:"total_s"`
	Attempts     int                   `json:"attempts"`
}

// Live returns the requests that have not ended, oldest first, of one client or of all if nil.
func (l *RequestLog) Live(client *string) []LiveRequest {
	live := []LiveRequest{}
	if l == nil {
		return live
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for progress, entry := range l.live {
		at := progress.Snapshot()
		if client == nil || at.Client == *client {
			live = append(live, liveView(&at, &entry, now))
		}
	}
	slices.SortFunc(live, func(x, y LiveRequest) int { return cmp.Or(x.Started.Compare(y.Started), cmp.Compare(x.ID, y.ID)) })
	return live
}

func liveView(at *domain.RequestSnapshot, entry *liveRequest, now time.Time) LiveRequest {
	view := LiveRequest{
		Started: at.Started, ID: at.ID, Model: recordedName(at.Model), Host: at.Host, Behind: at.Behind, Client: at.Client, Task: at.Task, Chat: entry.chat,
		TotalS: now.Sub(at.Started).Seconds(), Attempts: at.Attempts,
		PromptTokens: at.Answer.Prompt, CachedTokens: at.Answer.Cached, OutputTokens: at.Answer.Output,
	}
	switch {
	case at.Sent.IsZero() || at.InLine:
		view.State = stateWaiting
		if at.Sent.IsZero() && at.WaitFor != nil {
			waits := *at.WaitFor
			waits.Model = recordedName(waits.Model)
			view.WaitsFor = &waits
		}
		return view
	case !at.FirstToken.IsZero():
		view.State = stateWriting
	case at.Stream:
		view.State = stateReading
	default:
		view.State = stateRunning
	}
	view.WaitS = domain.Known(at.Sent.Sub(at.Started).Seconds())

	row := entry.report
	if row == nil || row.ID != at.HostID || now.Sub(entry.reportAt) > maxReportAge {
		return view
	}
	switch row.State {
	case domain.HostQueued:
		view.State = stateWaiting
	case domain.HostReading:
		view.State = stateReading
	case domain.HostWriting:
		view.State = stateWriting
	case domain.HostPaused:
		view.State = statePaused
	}
	for to, from := range map[*domain.Maybe[int64]]domain.Maybe[int64]{&view.PromptTokens: row.Prompt, &view.CachedTokens: row.Reused, &view.OutputTokens: row.Output} {
		if from.Known {
			*to = from
		}
	}
	view.WriteTPS = row.TPS
	return view
}
