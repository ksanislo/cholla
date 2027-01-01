package history

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// maxAnswerGroups is how many groups an answer lists, those with the most requests, and
	// maxPoints how many points in time each has at most.
	maxAnswerGroups = 40
	maxPoints       = 200

	// answerAge is how long an answer is good for. It takes a while to read many days.
	answerAge     = 30 * time.Second
	maxKeptAnswer = 20
)

// Names that a question can group by.
const (
	byTask   = "task"
	byClient = "client"
	byRank   = "rank"
	byHost   = "host"
	byModel  = "model"
)

// Names lists what a question can group by.
var Names = []string{byTask, byClient, byRank, byHost, byModel}

// Query is a question.
type Query struct {
	From time.Time
	// Where keeps only the requests with these values, by name. An empty one stands for none.
	Where map[string]string
	By    []string
	Step  time.Duration
}

// check fills in what was left out and refuses what has no answer.
func (q *Query) check(now time.Time) error {
	if q.From.IsZero() {
		q.From = now.Add(-24 * time.Hour)
	}
	q.From = q.From.UTC().Truncate(time.Hour)
	if q.From.After(now) {
		return errors.New("from is in the future")
	}
	if earliest := dayOf(now).AddDate(0, 0, -keptDays); q.From.Before(earliest) {
		q.From = earliest
	}
	if q.Step == 0 {
		q.Step = time.Hour
	}
	if q.Step < time.Hour || q.Step%time.Hour != 0 {
		return errors.New("step must be a number of full hours")
	}
	if now.Sub(q.From)/q.Step >= maxPoints {
		return fmt.Errorf("step is too short for that time, at most %d points are listed", maxPoints)
	}
	if len(q.By) == 0 {
		q.By = []string{byTask, byHost}
	}
	for _, name := range slices.Concat(q.By, slices.Collect(maps.Keys(q.Where))) {
		if !slices.Contains(Names, name) {
			return errors.New("groups are made of: " + strings.Join(Names, ", "))
		}
	}
	return nil
}

// key names the answer to q.
func (q *Query) key() string {
	return fmt.Sprintf("%d %d %q %q", q.From.Unix(), q.Step, q.By, q.Where)
}

func (g *group) value(name string) string {
	switch name {
	case byTask:
		return g.Task
	case byClient:
		return g.Client
	case byHost:
		return g.Host
	case byModel:
		return g.Model
	}
	if g.Rank == noRank {
		return ""
	}
	return strconv.Itoa(g.Rank)
}

// project leaves only what names say.
func (g *group) project(names []string) group {
	to := group{Rank: noRank}
	for _, name := range names {
		switch name {
		case byTask:
			to.Task = g.Task
		case byClient:
			to.Client = g.Client
		case byRank:
			to.Rank = g.Rank
		case byHost:
			to.Host = g.Host
		case byModel:
			to.Model = g.Model
		}
	}
	return to
}

func (q *Query) matches(g *group) bool {
	for name, want := range q.Where {
		if !strings.EqualFold(g.value(name), want) {
			return false
		}
	}
	return true
}

// Split is where the time of a mean turn went, in seconds.
type Split struct {
	Line  float64 `json:"line"`  // until it was sent to its host
	Queue float64 `json:"queue"` // at the host
	Read  float64 `json:"read"`
	Write float64 `json:"write"`
	Pause float64 `json:"pause"`
	// Unknown is the time of turns that say nothing about it.
	Unknown float64 `json:"unknown"`
}

func (t *tally) split() *Split {
	if t.Turn.n == 0 {
		return nil
	}
	n := float64(t.Turn.n)
	s := &Split{Line: t.Line.sum / n, Queue: t.Queue.sum / n, Read: t.Read.sum / n, Write: t.Write.sum / n, Pause: t.Pause.sum / n}
	s.Unknown = max(0, t.Turn.sum/n-s.Line-s.Queue-s.Read-s.Write-s.Pause)
	return s
}

// Names of a group in an answer. Only those that were asked for are there; an empty one means
// that its requests have none.
type GroupNames struct {
	Task   *string `json:"task,omitempty"`
	Client *string `json:"client,omitempty"`
	Rank   *string `json:"rank,omitempty"`
	Host   *string `json:"host,omitempty"`
	Model  *string `json:"model,omitempty"`
}

func namesOf(g *group, by []string) (names GroupNames) {
	for _, name := range by {
		value := g.value(name)
		switch name {
		case byTask:
			names.Task = &value
		case byClient:
			names.Client = &value
		case byRank:
			names.Rank = &value
		case byHost:
			names.Host = &value
		case byModel:
			names.Model = &value
		}
	}
	return names
}

// Group is what the requests of one group took. What is not known is left out.
type Group struct {
	GroupNames
	Ends    map[domain.RequestEnd]int64 `json:"ends"`
	Refused map[string]int64            `json:"refused,omitempty"`
	TurnS   *stats.Spread               `json:"turn_s,omitempty"`
	LineS   *stats.Spread               `json:"line_s,omitempty"`
	QueueS  *stats.Spread               `json:"queue_s,omitempty"`
	ReadS   *stats.Spread               `json:"read_s,omitempty"`
	WriteS  *stats.Spread               `json:"write_s,omitempty"`
	PauseS  *stats.Spread               `json:"pause_s,omitempty"` // of those that were paused
	Split   *Split                      `json:"split,omitempty"`
	Points  []Point                     `json:"points"`
	// UncachedTokens and OutputTokens are means of a turn.
	UncachedTokens domain.Maybe[float64] `json:"uncached_tokens,omitzero"`
	OutputTokens   domain.Maybe[float64] `json:"output_tokens,omitzero"`
	ReadTPS        domain.Maybe[float64] `json:"read_tps,omitzero"`
	WriteTPS       domain.Maybe[float64] `json:"write_tps,omitzero"`
	Count          int64                 `json:"count"`
	Retried        int64                 `json:"retried"`
	WentAhead      int64                 `json:"went_ahead"`
	Paused         int64                 `json:"paused"`
	// ReadMayWait counts the turns whose reading may include waiting at the host.
	ReadMayWait int64 `json:"read_may_wait"`
}

// Point is one step of time.
type Point struct {
	T      time.Time `json:"t"`
	Split  *Split    `json:"split,omitempty"`
	Median float64   `json:"median,omitempty"`
	P90    float64   `json:"p90,omitempty"`
	Count  int64     `json:"count"`
	Turns  int64     `json:"turns"` // those that the times are of
	// Lost counts those that failed or were refused.
	Lost int64 `json:"lost"`
}

func (t *tally) lost() int64 { return t.Ends[domain.EndError] + t.Ends[domain.EndRefused] }

func (t *tally) view() Group {
	return Group{
		Ends: t.Ends, Refused: t.Refused, Count: t.count(), Retried: t.Retried, WentAhead: t.Ahead, Paused: t.Paused, ReadMayWait: t.ReadMayWait,
		TurnS: t.Turn.spread(), LineS: t.Line.spread(), QueueS: t.Queue.spread(), ReadS: t.Read.spread(), WriteS: t.Write.spread(), PauseS: t.Pause.spread(),
		Split: t.split(), UncachedTokens: t.Unread.perTurn(), OutputTokens: t.Output.perTurn(), ReadTPS: t.Reading.perSecond(), WriteTPS: t.Writing.perSecond(),
	}
}

// Answer is the answer to a Query.
type Answer struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Since is the oldest hour that anything is known of.
	Since   *time.Time `json:"since,omitempty"`
	By      []string   `json:"by"`
	Groups  []Group    `json:"groups"`
	Changes []Change   `json:"changes"`
	// Problem says why nothing can be written at the moment.
	Problem string `json:"problem,omitempty"`
	StepS   int64  `json:"step_s"`
	// MoreGroups is how many are not listed.
	MoreGroups int `json:"more_groups"`
	// OnDisk is false while everything is lost at the next restart.
	OnDisk bool `json:"on_disk"`
}

type keptAnswer struct {
	at     time.Time
	answer *Answer
}

// gathered is what an answer is made of, for one group.
type gathered struct {
	points map[time.Time]*tally
	// hours are the last days, for the changes.
	hours map[time.Time]*tally
	all   tally
}

// Ask answers q. The result is shared, at most half a minute old, and must not be changed.
// The error is about the question.
func (h *History) Ask(q Query) (*Answer, error) {
	now := time.Now()
	if err := q.check(now); err != nil {
		return nil, err
	}
	h.collect(false)
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.answers, func(_ string, kept keptAnswer) bool { return now.Sub(kept.at) >= answerAge })
	if kept, ok := h.answers[q.key()]; ok {
		return kept.answer, nil
	}
	answer := h.answer(&q, now)
	if len(h.answers) < maxKeptAnswer {
		h.answers[q.key()] = keptAnswer{at: now, answer: answer}
	}
	return answer, nil
}

func (h *History) answer(q *Query, now time.Time) *Answer {
	answer := &Answer{
		From: q.From, To: now, StepS: int64(q.Step / time.Second), By: q.By, Groups: []Group{}, Changes: []Change{},
		Problem: h.problem, OnDisk: h.folder != nil && h.problem == "",
	}
	groups := make(map[group]*gathered)
	compared := now.UTC().Truncate(time.Hour).Add(-recentHours - comparedHours)
	from := q.From
	if compared.Before(from) {
		from = compared
	}
	if h.folder != nil && h.folder.lock != nil {
		// Of older days it is enough to know that there is a file.
		if files, err := h.folder.days(); err == nil && len(files) > 0 && files[0].day.Before(dayOf(from)) {
			answer.Since = &files[0].day
		}
	}
	err := h.each(from, func(hour time.Time, g *group, t *tally) {
		if answer.Since == nil || hour.Before(*answer.Since) {
			answer.Since = &hour
		}
		if !q.matches(g) {
			return
		}
		key := g.project(q.By)
		of := groups[key]
		if of == nil {
			of = &gathered{points: make(map[time.Time]*tally), hours: make(map[time.Time]*tally)}
			groups[key] = of
		}
		if !hour.Before(q.From) {
			of.all.merge(t)
			mergeAt(of.points, q.From.Add(hour.Sub(q.From).Truncate(q.Step)), t)
		}
		if !hour.Before(compared) {
			mergeAt(of.hours, hour, t)
		}
	})
	if err != nil && answer.Problem == "" {
		answer.Problem = explain(err)
	}
	for g, of := range groups {
		for _, change := range compare(of.hours, now) {
			change.GroupNames = namesOf(&g, q.By)
			answer.Changes = append(answer.Changes, change)
		}
		if of.all.count() > 0 {
			view := of.all.view()
			view.GroupNames, view.Points = namesOf(&g, q.By), pointsOf(of.points)
			answer.Groups = append(answer.Groups, view)
		}
	}
	slices.SortFunc(answer.Groups, func(x, y Group) int {
		return cmp.Or(cmp.Compare(y.Count, x.Count), cmp.Compare(x.text(), y.text()))
	})
	slices.SortFunc(answer.Changes, func(x, y Change) int {
		return cmp.Or(cmp.Compare(y.Now/max(y.Before, 0.01), x.Now/max(x.Before, 0.01)), cmp.Compare(x.text()+x.Kind, y.text()+y.Kind))
	})
	answer.MoreGroups = max(0, len(answer.Groups)-maxAnswerGroups)
	answer.Groups = answer.Groups[:len(answer.Groups)-answer.MoreGroups]
	return answer
}

func mergeAt(tallies map[time.Time]*tally, at time.Time, t *tally) {
	if tallies[at] == nil {
		tallies[at] = &tally{}
	}
	tallies[at].merge(t)
}

func pointsOf(tallies map[time.Time]*tally) []Point {
	points := make([]Point, 0, len(tallies))
	for at, t := range tallies {
		points = append(points, Point{
			T: at, Count: t.count(), Turns: t.Turn.n, Median: t.Turn.quantile(0.5), P90: t.Turn.quantile(0.9), Split: t.split(), Lost: t.lost(),
		})
	}
	slices.SortFunc(points, func(x, y Point) int { return x.T.Compare(y.T) })
	return points
}

// each calls do with every entry from an hour on: those in memory, and those of the files of
// other days. The caller holds the lock.
func (h *History) each(from time.Time, do func(hour time.Time, g *group, t *tally)) error {
	use := func(e *entry) {
		if !e.Hour.Before(from) {
			do(e.Hour, &e.group, &e.tally)
		}
	}
	for date, day := range h.days {
		for hour, groups := range day.entries {
			for g, t := range groups {
				if !hour.Before(from) {
					do(hour, &g, t)
				}
			}
		}
		for _, line := range day.foreign {
			if e, _, err := parseEntry(line, date); err == nil {
				use(e)
			}
		}
	}
	if h.folder == nil || h.folder.lock == nil {
		return nil // never another Olla's numbers
	}
	files, err := h.folder.days()
	if err != nil {
		return err
	}
	for _, file := range files {
		if day := h.days[file.day]; file.day.Before(dayOf(from)) || day != nil && day.loaded {
			continue
		}
		if _, err = h.folder.read(file.day, func(e *entry, _ []byte, _ bool) { use(e) }); err != nil {
			return err
		}
	}
	return nil
}

// text is for people: the names in the order of the question.
func (n *GroupNames) text() string {
	var parts []string
	for _, part := range []struct {
		name  *string
		words string
		none  string
	}{
		{n.Task, "%s", "no task"}, {n.Client, "%s", "no client"}, {n.Rank, "rank %s", "no rank"}, {n.Model, "%s", "no model"}, {n.Host, "on %s", "on no host"},
	} {
		switch {
		case part.name == nil:
		case *part.name == "":
			parts = append(parts, part.none)
		default:
			parts = append(parts, fmt.Sprintf(part.words, *part.name))
		}
	}
	return strings.Join(parts, " ")
}
