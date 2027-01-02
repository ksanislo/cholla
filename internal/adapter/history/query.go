package history

import (
	"cmp"
	"context"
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

	// maxGathered is how many groups a question adds up. Each needs memory for its points and
	// for the hours of a week. Those of today come first, and the further ones are put together.
	maxGathered = 200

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
	for i, name := range q.By {
		if slices.Contains(q.By[:i], name) {
			return fmt.Errorf("%s is named twice", name)
		}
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
			// The host of a request through a link is the gateway, which answers nothing. Two
			// endpoints of one machine behind one link are two groups, so the machine is part of
			// the key wherever the host is.
			to.Behind = g.Behind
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

// brief is the part of a tally that is kept for a step of time.
type brief struct {
	turn  histogram
	parts Split // sums
	count int64
	lost  int64
}

func (b *brief) add(t *tally) {
	b.turn.merge(&t.Turn)
	b.parts.Line += t.Line.sum
	b.parts.Queue += t.Queue.sum
	b.parts.Read += t.Read.sum
	b.parts.Write += t.Write.sum
	b.parts.Pause += t.Pause.sum
	b.count += t.count()
	b.lost += t.lost()
}

func addAt(briefs map[time.Time]*brief, at time.Time, t *tally) {
	if briefs[at] == nil {
		briefs[at] = &brief{}
	}
	briefs[at].add(t)
}

func (b *brief) split() *Split {
	if b.turn.n == 0 {
		return nil
	}
	n := float64(b.turn.n)
	s := &Split{Line: b.parts.Line / n, Queue: b.parts.Queue / n, Read: b.parts.Read / n, Write: b.parts.Write / n, Pause: b.parts.Pause / n}
	s.Unknown = max(0, b.turn.mean()-s.Line-s.Queue-s.Read-s.Write-s.Pause)
	return s
}

func (t *tally) split() *Split {
	var b brief
	b.add(t)
	return b.split()
}

// Names of a group in an answer. Only those that were asked for are there; an empty one means
// that its requests have none.
type GroupNames struct {
	Task   *string `json:"task,omitempty"`
	Client *string `json:"client,omitempty"`
	Rank   *string `json:"rank,omitempty"`
	Host   *string `json:"host,omitempty"`
	Model  *string `json:"model,omitempty"`
	// Behind names the endpoint that answered when the host is a linked gateway. It is left out
	// while it is not known, which is the case for what was kept before it was told apart.
	Behind *string `json:"behind,omitempty"`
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
			if g.Behind != "" {
				behind := g.Behind
				names.Behind = &behind
			}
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
	Since *time.Time `json:"since,omitempty"`
	// Problem says why nothing can be written at the moment.
	Problem string   `json:"problem,omitempty"`
	By      []string `json:"by"`
	Groups  []Group  `json:"groups"`
	Changes []Change `json:"changes"`
	StepS   int64    `json:"step_s"`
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
	points map[time.Time]*brief
	compared
	all tally
}

// ErrBusy means that enough questions are being answered, or that Olla stops.
var ErrBusy = errors.New("the history is busy with other questions, try again in a moment")

// asked is a question that is being answered. What came out is set before done is closed.
type asked struct {
	done   chan struct{}
	answer *Answer
	err    error
}

// Ask answers q. The result is shared, at most half a minute old, and must not be changed.
// The error is ErrBusy, that of ctx, or about the question.
func (h *History) Ask(ctx context.Context, q Query) (*Answer, error) {
	now := time.Now()
	if err := q.check(now); err != nil {
		return nil, err
	}
	h.collect(false)
	for key := q.key(); ; {
		h.mu.Lock()
		same := h.asked[key]
		if same == nil {
			mine := &asked{done: make(chan struct{})}
			h.asked[key] = mine
			h.mu.Unlock()
			defer func() {
				h.mu.Lock()
				delete(h.asked, key)
				h.mu.Unlock()
				close(mine.done)
			}()
			mine.answer, mine.err = h.askAlone(ctx, &q, now)
			return mine.answer, mine.err
		}
		h.mu.Unlock()
		// It takes no turn, and may take as long as the other does.
		select {
		case <-same.done:
			if same.answer != nil || errors.Is(same.err, ErrBusy) {
				return same.answer, same.err
			}
			// Whoever asked has gone, so this one works it out.
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-h.closing:
			return nil, ErrBusy
		}
	}
}

// askAlone is Ask for a question that nobody else is being answered.
func (h *History) askAlone(ctx context.Context, q *Query, now time.Time) (*Answer, error) {
	if answer := h.answered(q, now); answer != nil {
		return answer, nil
	}
	select {
	case <-h.closing:
		return nil, ErrBusy // also if there is a turn
	default:
	}
	late := time.NewTimer(turnWait)
	defer late.Stop()
	select {
	case h.turns <- struct{}{}:
		defer func() { <-h.turns }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-h.closing:
		return nil, ErrBusy
	case <-late.C:
		return nil, ErrBusy
	}
	answer, err := h.answer(q, now, func() error {
		select {
		case <-h.closing:
			return ErrBusy
		default:
			return ctx.Err()
		}
	})
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.answers) < maxKeptAnswer {
		h.answers[q.key()] = keptAnswer{at: now, answer: answer}
	}
	return answer, nil
}

// answered returns the answer to q from less than half a minute ago, or nil.
func (h *History) answered(q *Query, now time.Time) *Answer {
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.answers, func(_ string, kept keptAnswer) bool { return now.Sub(kept.at) >= answerAge })
	return h.answers[q.key()].answer
}

// gathering adds up entries for the answer to a question.
type gathering struct {
	now      time.Time
	from     time.Time // the first hour that counts for anything
	recent   time.Time // the first hour that is compared with those before
	q        *Query
	since    *time.Time
	groups   map[group]*gathered
	models   map[string]string // the first spelling by the lower case, which does not count
	overflow bool
}

func newGathering(q *Query, now time.Time) *gathering {
	g := &gathering{q: q, now: now, recent: now.UTC().Truncate(time.Hour).Add(-recentHours), groups: make(map[group]*gathered), models: make(map[string]string)}
	g.from = g.recent.Add(-comparedHours)
	if q.From.Before(g.from) {
		g.from = q.From
	}
	return g
}

func (g *gathering) add(hour time.Time, of *group, t *tally) {
	if hour.Before(g.from) || hour.After(g.now) { // the clock may have been wrong once
		return
	}
	if g.since == nil || hour.Before(*g.since) {
		g.since = &hour
	}
	if !g.q.matches(of) {
		return
	}
	key := of.project(g.q.By)
	if key.Model != "" {
		lower := strings.ToLower(key.Model)
		g.models[lower] = cmp.Or(g.models[lower], key.Model)
		key.Model = g.models[lower]
	}
	if g.groups[key] == nil && len(g.groups) >= maxGathered {
		key, g.overflow = otherGroup.project(g.q.By), true
	}
	to := g.groups[key]
	if to == nil {
		to = &gathered{points: make(map[time.Time]*brief), begin: g.recent, hours: make(map[time.Time]*brief)}
		g.groups[key] = to
	}
	if !hour.Before(g.q.From) {
		to.all.merge(t)
		addAt(to.points, g.q.From.Add(hour.Sub(g.q.From).Truncate(g.q.Step)), t)
	}
	to.compared.add(hour, t)
}

// answer works the answer out. ended says with an error that nobody waits for it any more.
func (h *History) answer(q *Query, now time.Time, ended func() error) (*Answer, error) {
	var g *gathering
	var answer *Answer
	// A day that was only on disk may be taken into memory while the files are read, and would
	// then count twice or not at all. That happens once to each, so start again.
	for again := true; again; {
		if err := ended(); err != nil {
			return nil, err
		}
		g = newGathering(q, now)
		answer = &Answer{From: q.From, To: now, StepS: int64(q.Step / time.Second), By: q.By, Groups: []Group{}, Changes: []Change{}}
		var err error
		if again, err = h.gather(g, answer, ended); err != nil {
			return nil, err
		}
	}
	if answer.Since == nil {
		answer.Since = g.since
	}
	mixed := otherGroup.project(q.By)
	for key, of := range g.groups {
		// What is in the mixed group depends on how many others there were at the time.
		if !g.overflow || key != mixed {
			for _, change := range of.changes() {
				change.GroupNames = namesOf(&key, q.By)
				answer.Changes = append(answer.Changes, change)
			}
		}
		if of.all.count() > 0 {
			view := of.all.view()
			view.GroupNames, view.Points = namesOf(&key, q.By), pointsOf(of.points)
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
	answer.Groups = slices.Clone(answer.Groups[:len(answer.Groups)-answer.MoreGroups])
	return answer, nil
}

func pointsOf(briefs map[time.Time]*brief) []Point {
	points := make([]Point, 0, len(briefs))
	for at, b := range briefs {
		points = append(points, Point{
			T: at, Count: b.count, Turns: b.turn.n, Median: b.turn.quantile(0.5), P90: b.turn.quantile(0.9), Split: b.split(), Lost: b.lost,
		})
	}
	slices.SortFunc(points, func(x, y Point) int { return x.T.Compare(y.T) })
	return points
}

// foreignLine is a line of a file that is in memory as it is.
type foreignLine struct {
	day  time.Time
	text []byte
}

// gather reads what is in memory and then, without holding anything up, the files of other
// days, the newest first. again is set if that has to be done once more.
func (h *History) gather(g *gathering, answer *Answer, ended func() error) (again bool, err error) {
	h.mu.Lock()
	answer.Problem, answer.OnDisk = h.problem, h.folder != nil && h.problem == ""
	files := h.folder
	if !h.owned {
		files = nil // never another Olla's numbers
	}
	complete := make(map[time.Time]bool, len(h.days))
	var foreign []foreignLine
	for _, date := range slices.Backward(slices.SortedFunc(maps.Keys(h.days), time.Time.Compare)) {
		day := h.days[date]
		complete[date] = day.loaded
		day.each(g.add)
		for _, line := range day.foreign {
			foreign = append(foreign, foreignLine{day: date, text: line})
		}
	}
	h.mu.Unlock()

	for _, line := range foreign {
		if e, _, parseErr := parseEntry(line.text, line.day); parseErr == nil {
			g.add(e.Hour, &e.group, &e.tally)
		}
	}
	if files == nil {
		return false, nil
	}
	if err = h.gatherFiles(g, answer, files, complete, ended); err != nil {
		return false, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for date, loaded := range complete {
		if day := h.days[date]; !loaded && (day == nil || day.loaded) {
			return true, nil
		}
	}
	return false, nil
}

// gatherFiles reads the files of days that are not complete in memory. The error is that of
// ended; what is wrong with the files is said in the answer.
func (h *History) gatherFiles(g *gathering, answer *Answer, files *folder, complete map[time.Time]bool, ended func() error) error {
	days, err := files.days()
	if len(days) > 0 && days[0].day.Before(dayOf(g.from)) {
		answer.Since = &days[0].day // of older days it is enough to know that there is a file
	}
	for _, file := range slices.Backward(days) {
		if file.day.Before(dayOf(g.from)) || file.day.After(g.now) || complete[file.day] {
			continue
		}
		var stop error
		_, readErr := files.read(file.day, func(e *entry, _ []byte, _ bool) error {
			g.add(e.Hour, &e.group, &e.tally)
			stop = ended()
			return stop
		})
		if stop != nil {
			return stop
		}
		err = cmp.Or(err, readErr)
	}
	if err != nil && answer.Problem == "" {
		answer.Problem = explain(err)
	}
	return nil
}

// each calls do with every entry, those of the last hour first, and in each hour those with the
// most requests.
func (d *day) each(do func(hour time.Time, g *group, t *tally)) {
	for _, hour := range slices.Backward(slices.SortedFunc(maps.Keys(d.entries), time.Time.Compare)) {
		groups := d.entries[hour]
		keys := slices.SortedFunc(maps.Keys(groups), func(x, y group) int {
			return cmp.Or(cmp.Compare(groups[y].count(), groups[x].count()), x.compare(&y))
		})
		for i := range keys {
			do(hour, &keys[i], groups[keys[i]])
		}
	}
}

func (g *group) compare(other *group) int {
	return cmp.Or(strings.Compare(g.Task, other.Task), strings.Compare(g.Client, other.Client), strings.Compare(g.Host, other.Host), strings.Compare(g.Behind, other.Behind),
		strings.Compare(g.Model, other.Model), cmp.Compare(g.Rank, other.Rank))
}

// text is for people: the names in the order of the question.
func (n *GroupNames) text() string {
	var parts []string
	for _, part := range []struct {
		name  *string
		words string
		none  string
	}{
		{n.Task, "%s", "no task"}, {n.Client, "%s", "no client"}, {n.Rank, "rank %s", "no rank"}, {n.Model, "%s", "no model"},
	} {
		switch {
		case part.name == nil:
		case *part.name == "":
			parts = append(parts, part.none)
		default:
			parts = append(parts, fmt.Sprintf(part.words, *part.name))
		}
	}
	// The endpoint that answered, and the link it was behind: a link never stands in the place of
	// an endpoint.
	switch {
	case n.Behind != nil && *n.Behind != "" && n.Host != nil:
		parts = append(parts, fmt.Sprintf("on %s via peer %s", *n.Behind, *n.Host))
	case n.Host == nil:
	case *n.Host == "":
		parts = append(parts, "on no endpoint")
	default:
		parts = append(parts, fmt.Sprintf("on %s", *n.Host))
	}
	return strings.Join(parts, " ")
}
