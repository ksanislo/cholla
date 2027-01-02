package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// Other stands for names that are not known here, and for the groups of an hour that has too
// many.
const Other = "(other)"

// group is what the requests of an entry have in common.
type group struct {
	Task   string `json:"task,omitempty"`
	Client string `json:"client,omitempty"`
	Host   string `json:"host,omitempty"`
	// Behind names the endpoint that answered, when the host is a linked gateway that says
	// which of its own endpoints it was. Files of the format before it have no such field, and
	// then it is unknown rather than none.
	Behind string `json:"behind,omitempty"`
	Model  string `json:"model,omitempty"`
	Rank   int    `json:"rank"` // noRank without one
}

const noRank = -1

var otherGroup = group{Task: Other, Client: Other, Host: Other, Model: Other, Rank: noRank}

// rate adds up tokens and the time they took.
type rate struct {
	Tokens  float64 `json:"tokens"`
	Seconds float64 `json:"s"`
	N       int64   `json:"n"`
}

func (r *rate) add(tokens, seconds float64) {
	r.Tokens += tokens
	r.Seconds += seconds
	r.N++
}

func (r *rate) merge(other rate) {
	r.Tokens += other.Tokens
	r.Seconds += other.Seconds
	r.N += other.N
}

func (r rate) perSecond() domain.Maybe[float64] {
	if r.Seconds <= 0 {
		return domain.Maybe[float64]{}
	}
	return domain.Known(r.Tokens / r.Seconds)
}

// perTurn is the mean number of tokens.
func (r rate) perTurn() domain.Maybe[float64] {
	if r.N == 0 {
		return domain.Maybe[float64]{}
	}
	return domain.Known(r.Tokens / float64(r.N))
}

// tally adds up requests. The times are of those that came to an end of their own only.
type tally struct {
	Ends    map[domain.RequestEnd]int64 `json:"ends"`
	Refused map[string]int64            `json:"refused,omitempty"` // by reason
	Turn    histogram                   `json:"turn,omitzero"`
	// Line is the time until a request was sent to the host that answered it, Queue the wait
	// there.
	Line  histogram `json:"line,omitzero"`
	Queue histogram `json:"queue,omitzero"`
	Read  histogram `json:"read,omitzero"`
	Write histogram `json:"write,omitzero"`
	Pause histogram `json:"pause,omitzero"`
	// Reading and Writing are for the speeds. Unread and Output count all turns whose tokens
	// are known, whether their times are or not.
	Reading rate  `json:"reading,omitzero"`
	Writing rate  `json:"writing,omitzero"`
	Unread  rate  `json:"unread,omitzero"`
	Output  rate  `json:"output,omitzero"`
	Retried int64 `json:"retried,omitempty"`
	Ahead   int64 `json:"went_ahead,omitempty"`
	Paused  int64 `json:"paused,omitempty"`
	// ReadMayWait counts the turns whose host did not tell waiting from reading.
	ReadMayWait int64 `json:"read_may_wait,omitempty"`
}

// maxReasons bounds the different reasons of an entry.
const maxReasons = 20

var notInReason = regexp.MustCompile(`[^a-z0-9_]+`)

func (t *tally) add(record *domain.RequestRecord) {
	if t.Ends == nil {
		t.Ends = make(map[domain.RequestEnd]int64)
	}
	end := record.End
	if record.Refusal != "" && !end.Completed() && end != domain.EndClientGone {
		end = domain.EndRefused
		t.refuse(notInReason.ReplaceAllString(strings.ToLower(record.Refusal), "_"), 1)
	}
	t.Ends[end]++
	if record.Attempts > 1 {
		t.Retried++
	}
	if record.WentAhead {
		t.Ahead++
	}
	if record.PausedS.Value > 0 {
		t.Paused++
	}
	if !end.Completed() {
		return
	}
	t.Turn.add(record.TotalS)
	if record.WaitS.Known {
		line := min(record.LineS.Value, record.WaitS.Value)
		t.Line.add(line)
		if record.ReadS.Known && !record.ReadMayWait {
			t.Queue.add(record.WaitS.Value - line)
		}
	}
	if record.ReadS.Known {
		t.Read.add(record.ReadS.Value)
	}
	if record.ReadMayWait {
		t.ReadMayWait++
	}
	if record.WriteS.Known {
		t.Write.add(record.WriteS.Value)
	}
	if record.PausedS.Value > 0 {
		t.Pause.add(record.PausedS.Value)
	}
	if unread := record.UncachedTokens(); unread.Known {
		t.Unread.add(float64(unread.Value), 0)
		if unread.Value > 0 && record.ReadS.Value > 0 && !record.ReadMayWait {
			t.Reading.add(float64(unread.Value), record.ReadS.Value)
		}
	}
	if record.OutputTokens.Known {
		written := float64(max(0, record.OutputTokens.Value))
		t.Output.add(written, 0)
		if record.WriteTPS.Value > 0 {
			t.Writing.add(written, written/record.WriteTPS.Value)
		}
	}
}

func (t *tally) refuse(reason string, n int64) {
	if t.Refused == nil {
		t.Refused = make(map[string]int64)
	}
	if _, known := t.Refused[reason]; !known && len(t.Refused) >= maxReasons {
		reason = domain.RefusedOther
	}
	t.Refused[reason] += n
}

func (t *tally) merge(other *tally) {
	if t.Ends == nil {
		t.Ends = make(map[domain.RequestEnd]int64)
	}
	for end, n := range other.Ends {
		t.Ends[end] += n
	}
	for reason, n := range other.Refused {
		t.refuse(reason, n)
	}
	mine, others := t.times(), other.times()
	for i := range mine {
		mine[i].merge(others[i])
	}
	t.Reading.merge(other.Reading)
	t.Writing.merge(other.Writing)
	t.Unread.merge(other.Unread)
	t.Output.merge(other.Output)
	t.Retried += other.Retried
	t.Ahead += other.Ahead
	t.Paused += other.Paused
	t.ReadMayWait += other.ReadMayWait
}

func (t *tally) times() [6]*histogram {
	return [6]*histogram{&t.Turn, &t.Line, &t.Queue, &t.Read, &t.Write, &t.Pause}
}

// count returns how many requests there were, however they ended.
func (t *tally) count() (n int64) {
	for _, of := range t.Ends {
		n += of
	}
	return n
}

// valid reports whether the numbers may come from adding up. A damaged line may still be JSON.
func (t *tally) valid() bool {
	if len(t.Ends) == 0 || len(t.Ends) > maxReasons || len(t.Refused) > maxReasons+1 {
		return false
	}
	for _, n := range t.Ends {
		if n < 0 || n > maxCount {
			return false
		}
	}
	for _, n := range t.Refused {
		if n < 0 || n > maxCount {
			return false
		}
	}
	for _, n := range []int64{t.Retried, t.Ahead, t.Paused, t.ReadMayWait, t.Reading.N, t.Writing.N, t.Unread.N, t.Output.N} {
		if n < 0 || n > maxCount {
			return false
		}
	}
	for _, r := range []rate{t.Reading, t.Writing, t.Unread, t.Output} {
		if !isAmount(r.Tokens) || !isAmount(r.Seconds) {
			return false
		}
	}
	return true
}

// entry is one line of a file: the requests of one group that ended in one hour.
type entry struct {
	Hour time.Time `json:"hour"`
	group
	tally
}

var errNoEntry = errors.New("not an entry of this file")

// maxNameLength is more than any name that the log of requests keeps.
const maxNameLength = 400

// parseEntry reads a line of day's file. pure is false if it has something in it that this
// version does not know and would lose by writing it again.
func parseEntry(line []byte, day time.Time) (e *entry, pure bool, err error) {
	e = &entry{}
	strict := json.NewDecoder(bytes.NewReader(line))
	strict.DisallowUnknownFields()
	if pure = strict.Decode(e) == nil && !strict.More(); !pure {
		*e = entry{}
		if err = json.Unmarshal(line, e); err != nil {
			return nil, false, err
		}
	}
	e.Hour = e.Hour.UTC()
	if !e.Hour.Truncate(time.Hour).Equal(e.Hour) || !dayOf(e.Hour).Equal(day) || e.Rank < noRank || e.Rank > domain.MaxRank || !e.valid() {
		return nil, false, errNoEntry
	}
	for _, name := range []string{e.Task, e.Client, e.Host, e.Behind, e.Model} {
		if len(name) > maxNameLength {
			return nil, false, errNoEntry
		}
	}
	return e, pure, nil
}

func dayOf(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
