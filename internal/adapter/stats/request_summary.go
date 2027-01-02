package stats

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// Requests are put into classes by how much of their prompt the host had to read, because
// that decides most of what a turn takes.
const (
	smallPrompt  = 8_000
	mediumPrompt = 64_000

	classSmall   = "<8k"
	classMedium  = "8-64k"
	classLarge   = ">64k"
	classUnknown = "unknown"
)

// Spread describes a set of values.
type Spread struct {
	Mean    float64 `json:"mean"`
	Median  float64 `json:"median"`
	P90     float64 `json:"p90"`
	Samples int     `json:"samples"`
}

// RequestMeasures is what a group of requests took. Requests that failed or were given up
// are in Count and Ends only. What is not known is nil.
type RequestMeasures struct {
	Ends map[domain.RequestEnd]int `json:"ends"`
	// TurnS is the time from a request's arrival to the end of its answer.
	TurnS        *Spread `json:"turn_s,omitempty"`
	WaitS        *Spread `json:"wait_s,omitempty"`
	OutputTokens *Spread `json:"output_tokens,omitempty"`
	// UncachedTokens is the part of the prompts that had to be read.
	UncachedTokens *Spread `json:"uncached_tokens,omitempty"`
	// ReadTPS and WriteTPS are all tokens by all the time they took, so that a very short
	// request does not count as much as a long one. Only reading times that a host has
	// measured itself count.
	ReadTPS  domain.Maybe[float64] `json:"read_tps,omitzero"`
	WriteTPS domain.Maybe[float64] `json:"write_tps,omitzero"`
	Count    int                   `json:"count"`
}

// ClassMeasures is RequestMeasures for one class of prompts.
type ClassMeasures struct {
	Class string `json:"class"`
	RequestMeasures
}

// RequestSummary is about one model on one host, or about one task.
type RequestSummary struct {
	Model string `json:"model,omitempty"`
	Host  string `json:"host,omitempty"`
	// Behind names the machine that answered, when a peer says which of its hosts it was.
	// Every machine behind a link has a line of its own.
	Behind string `json:"behind,omitempty"`
	Task   string `json:"task,omitempty"`
	// TurnsPerChat and ChatS count the turns of a chat that belong to this group.
	TurnsPerChat *Spread `json:"turns_per_chat,omitempty"`
	ChatS        *Spread `json:"chat_s,omitempty"`
	// Estimate is for the model's usual prompt; only for models, and nil if that is unknown.
	Estimate *TurnEstimate   `json:"estimate,omitempty"`
	Classes  []ClassMeasures `json:"classes"`
	RequestMeasures
}

// tally adds up a group of requests.
type tally struct {
	ends                         map[domain.RequestEnd]int
	turns, waits, output, unread []float64
	reading, writing             rate
}

// rate adds up tokens and the time they took.
type rate struct {
	tokens, seconds float64
	samples         int
}

func (r *rate) add(tokens, seconds float64) {
	r.tokens += tokens
	r.seconds += seconds
	r.samples++
}

func (r *rate) perSecond() domain.Maybe[float64] {
	if r.seconds <= 0 {
		return domain.Maybe[float64]{}
	}
	return domain.Known(r.tokens / r.seconds)
}

func (t *tally) add(record *domain.RequestRecord) {
	if t.ends == nil {
		t.ends = make(map[domain.RequestEnd]int)
	}
	t.ends[record.End]++
	if !record.End.Completed() {
		return
	}
	t.turns = append(t.turns, record.TotalS)
	if record.WaitS.Known {
		t.waits = append(t.waits, record.WaitS.Value)
	}
	if record.OutputTokens.Known {
		t.output = append(t.output, float64(record.OutputTokens.Value))
	}
	if unread := record.UncachedTokens(); unread.Known {
		t.unread = append(t.unread, float64(unread.Value))
		if unread.Value > 0 && record.ReadS.Known && record.ReadS.Value > 0 && !record.ReadMayWait {
			t.reading.add(float64(unread.Value), record.ReadS.Value)
		}
	}
	if speed := record.WriteTPS; speed.Known && speed.Value > 0 {
		written := float64(record.OutputTokens.Value)
		t.writing.add(written, written/speed.Value)
	}
}

func (t *tally) measures() RequestMeasures {
	count := 0
	for _, n := range t.ends {
		count += n
	}
	return RequestMeasures{
		Count: count, Ends: t.ends,
		TurnS: spreadOf(t.turns), WaitS: spreadOf(t.waits), OutputTokens: spreadOf(t.output), UncachedTokens: spreadOf(t.unread),
		ReadTPS: t.reading.perSecond(), WriteTPS: t.writing.perSecond(),
	}
}

// spreadOf sorts values, and returns nil if there are none.
func spreadOf(values []float64) *Spread {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	sum := 0.0
	for _, value := range values {
		sum += value
	}
	at := func(share float64) float64 {
		place := share * float64(len(values)-1)
		low := int(math.Floor(place))
		high := min(low+1, len(values)-1)
		return values[low] + (values[high]-values[low])*(place-float64(low))
	}
	return &Spread{Mean: sum / float64(len(values)), Median: at(0.5), P90: at(0.9), Samples: len(values)}
}

func classOf(record *domain.RequestRecord) string {
	switch unread := record.UncachedTokens(); {
	case !unread.Known:
		return classUnknown
	case unread.Value < smallPrompt:
		return classSmall
	case unread.Value <= mediumPrompt:
		return classMedium
	}
	return classLarge
}

// requestGroup is a group with its classes and chats.
type requestGroup struct {
	classes map[string]*tally
	chats   map[string]*chatTotal
	summary RequestSummary // the names
	tally
}

type chatTotal struct{ turns, seconds float64 }

func (g *requestGroup) add(record *domain.RequestRecord) {
	g.tally.add(record)
	class := classOf(record)
	if g.classes[class] == nil {
		g.classes[class] = &tally{}
	}
	g.classes[class].add(record)
	if record.Chat == "" || !record.End.Completed() {
		return
	}
	if g.chats[record.Chat] == nil {
		g.chats[record.Chat] = &chatTotal{}
	}
	g.chats[record.Chat].turns++
	g.chats[record.Chat].seconds += record.TotalS
}

func (g *requestGroup) result() RequestSummary {
	summary := g.summary
	summary.RequestMeasures = g.measures()
	summary.Classes = make([]ClassMeasures, 0, len(g.classes))
	for _, class := range []string{classSmall, classMedium, classLarge, classUnknown} {
		if t := g.classes[class]; t != nil {
			summary.Classes = append(summary.Classes, ClassMeasures{Class: class, RequestMeasures: t.measures()})
		}
	}
	turns, seconds := make([]float64, 0, len(g.chats)), make([]float64, 0, len(g.chats))
	for _, chat := range g.chats {
		turns, seconds = append(turns, chat.turns), append(seconds, chat.seconds)
	}
	summary.TurnsPerChat, summary.ChatS = spreadOf(turns), spreadOf(seconds)
	return summary
}

// groupKey names a group. third is the machine behind a link, where there is one.
type groupKey struct{ first, second, third string }

// groupRecords sorts records into groups. nameOf returns false for one that belongs to none.
func groupRecords(records []*domain.RequestRecord, nameOf func(*domain.RequestRecord) (groupKey, RequestSummary, bool)) []RequestSummary {
	groups := make(map[groupKey]*requestGroup)
	for _, record := range records {
		key, names, ok := nameOf(record)
		if !ok {
			continue
		}
		if groups[key] == nil {
			groups[key] = &requestGroup{summary: names, classes: make(map[string]*tally), chats: make(map[string]*chatTotal)}
		}
		groups[key].add(record)
	}
	summaries := make([]RequestSummary, 0, len(groups))
	for _, group := range groups {
		summaries = append(summaries, group.result())
	}
	slices.SortFunc(summaries, func(x, y RequestSummary) int {
		return cmp.Or(cmp.Compare(strings.ToLower(x.Model), strings.ToLower(y.Model)), cmp.Compare(x.Host, y.Host), cmp.Compare(x.Behind, y.Behind), cmp.Compare(x.Task, y.Task))
	})
	return summaries
}

// byModel groups by model, host and the machine behind it. A model's name counts in any case.
func byModel(records []*domain.RequestRecord) []RequestSummary {
	return groupRecords(records, func(r *domain.RequestRecord) (groupKey, RequestSummary, bool) {
		return groupKey{strings.ToLower(r.Model), r.Host, r.Behind}, RequestSummary{Model: r.Model, Host: r.Host, Behind: r.Behind}, r.Host != ""
	})
}

func byTask(records []*domain.RequestRecord) []RequestSummary {
	return groupRecords(records, func(r *domain.RequestRecord) (groupKey, RequestSummary, bool) {
		return groupKey{first: r.Task}, RequestSummary{Task: r.Task}, r.Task != ""
	})
}

// RequestSummaries are the groups of the requests that are remembered.
type RequestSummaries struct {
	Models []RequestSummary `json:"models"`
	Tasks  []RequestSummary `json:"tasks"`
	// Kept is how many requests they are about.
	Kept int `json:"kept"`
}

// Summaries works out what requests took, for those of one client or of all if nil.
func (l *RequestLog) Summaries(client *string) RequestSummaries {
	records := l.records(client)
	models := byModel(records)
	addEstimates(models, records)
	return RequestSummaries{Models: models, Tasks: byTask(records), Kept: len(records)}
}

// summaryAge is how long a result is good for. Working one out goes through all records, and
// every open dashboard asks for it.
const summaryAge = 2 * time.Second

// summaryKey is whose requests a result is about.
type summaryKey struct {
	client string
	all    bool
}

type keptSummaries struct {
	at     time.Time
	result RequestSummaries
}

// KeptSummaries is Summaries, at most two seconds old. The result is shared and must not be
// changed.
func (l *RequestLog) KeptSummaries(client *string) RequestSummaries {
	key := summaryKey{all: client == nil}
	if client != nil {
		key.client = *client
	}
	// Held while working, so that many who ask at once wait for one result.
	l.summaryMu.Lock()
	defer l.summaryMu.Unlock()
	if kept, ok := l.summaries[key]; ok && time.Since(kept.at) < summaryAge {
		return kept.result
	}
	maps.DeleteFunc(l.summaries, func(_ summaryKey, kept keptSummaries) bool { return time.Since(kept.at) >= summaryAge })
	kept := keptSummaries{at: time.Now(), result: l.Summaries(client)}
	l.summaries[key] = kept
	return kept.result
}
