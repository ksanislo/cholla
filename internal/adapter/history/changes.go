package history

import (
	"fmt"
	"math"
	"time"
)

const (
	// The running hour and the full one before it are compared with the week before them. Its
	// last day is left out if the others say enough: what began some hours ago would soon be
	// what is usual.
	recentHours   = 1 * time.Hour
	comparedHours = 7 * 24 * time.Hour
	leftOutHours  = 24 * time.Hour

	// These are shares and counts, so they fit a fast host as well as a slow one. With fewer
	// requests one odd one would decide.
	minRecent = 20
	minBefore = 50

	// slowerBy and slowerByS are how much the 90th percentile has to grow. Less is no use to
	// anybody, however certain it is: nobody notices a third of a second, on any host.
	slowerBy  = 1.5
	slowerByS = 0.3

	// certain is how many standard deviations a share has to be above what chance gives.
	certain = 3

	// lostShare is the least share of failed or refused requests that is worth saying.
	lostShare = 0.05

	// An hour with fewer turns is skipped when the beginning is looked for, and so many of
	// them in a row end the search.
	minHour    = 5
	maxSilence = 24
)

// Kinds of Change.
const (
	KindSlower = "slower"
	KindLost   = "failing"

	partLine    = "waiting here"
	partQueue   = "waiting at the host"
	partRead    = "reading"
	partMayWait = "reading or waiting at the host"
	partWrite   = "writing"
	partPause   = "paused"
)

// Change is a group that is clearly worse than in the week before.
type Change struct {
	GroupNames
	// Since is the first hour of it, as far as the week reaches.
	Since time.Time `json:"since"`
	Kind  string    `json:"kind"`
	// Mostly is the part of the time that grew most, and Why what it is about, if either is
	// clear.
	Mostly string `json:"mostly,omitempty"`
	Why    string `json:"why,omitempty"`
	// Text says it all but the group's name and Since.
	Text string `json:"text"`
	// Now and Before are seconds that nine of ten turns took less than, or the share of
	// requests that failed or were refused.
	Now          float64 `json:"now"`
	Before       float64 `json:"before"`
	NowSamples   int64   `json:"now_samples"`
	BeforeSample int64   `json:"before_samples"`
}

// moreThanChance reports whether n of all are clearly more than share of them.
func moreThanChance(n, all int64, share float64) bool {
	expected := share * float64(all)
	return float64(n) > expected+certain*math.Sqrt(expected*(1-share))
}

// compare looks for what got worse in the hours of a group.
func compare(hours map[time.Time]*tally, now time.Time) (changes []Change) {
	begin := now.UTC().Truncate(time.Hour).Add(-recentHours)
	var recent, before, lastDay tally
	for hour, t := range hours {
		switch {
		case !hour.Before(begin):
			recent.merge(t)
		case !hour.Before(begin.Add(-leftOutHours)):
			lastDay.merge(t)
		default:
			before.merge(t)
		}
	}
	if before.Turn.n < minBefore {
		before.merge(&lastDay)
	}
	if change := compareLost(&recent, &before); change != nil {
		share := change.Before
		change.Since = beginning(hours, begin, func(t *tally) (n, all int64) { return t.lost(), t.count() }, func(n, all int64) bool {
			return float64(n) > float64(all)*(share+change.Now)/2
		})
		changes = append(changes, *change)
	}
	if change := compareTimes(&recent, &before); change != nil {
		// A third above what was one tenth is not a usual hour.
		change.Since = beginning(hours, begin, func(t *tally) (n, all int64) { return t.Turn.above(change.Before), t.Turn.n }, func(n, all int64) bool {
			return 3*n > all
		})
		changes = append(changes, *change)
	}
	return changes
}

// beginning walks back from begin for as long as the hours are bad as well.
func beginning(hours map[time.Time]*tally, begin time.Time, count func(*tally) (n, all int64), bad func(n, all int64) bool) time.Time {
	since, silent := begin, 0
	if t := hours[begin]; t != nil {
		if n, all := count(t); all >= minHour && !bad(n, all) {
			return begin.Add(time.Hour) // it began in the running hour
		}
	}
	for hour := begin.Add(-time.Hour); silent < maxSilence; hour = hour.Add(-time.Hour) {
		var n, all int64
		if t := hours[hour]; t != nil {
			n, all = count(t)
		}
		switch {
		case all < minHour:
			silent++
			continue
		case !bad(n, all):
			return since
		}
		since, silent = hour, 0
	}
	return since
}

func compareLost(recent, before *tally) *Change {
	n, all, allBefore := recent.lost(), recent.count(), before.count()
	if all < minRecent || allBefore < minBefore {
		return nil
	}
	share, usual := float64(n)/float64(all), float64(before.lost())/float64(allBefore)
	// At least one in a hundred, since none so far does not mean never.
	if share < lostShare || share < 2*usual || !moreThanChance(n, all, max(usual, 0.01)) {
		return nil
	}
	return &Change{
		Kind: KindLost, Now: share, Before: usual, NowSamples: all, BeforeSample: allBefore,
		Text: fmt.Sprintf("%.0f%% failed or refused, before %.0f%%", 100*share, 100*usual),
	}
}

func compareTimes(recent, before *tally) *Change {
	if recent.Turn.n < minRecent || before.Turn.n < minBefore {
		return nil
	}
	p90, usual := recent.Turn.quantile(0.9), before.Turn.quantile(0.9)
	if p90 < usual*slowerBy || p90-usual < slowerByS || !moreThanChance(recent.Turn.above(usual), recent.Turn.n, 0.1) {
		return nil
	}
	change := &Change{Kind: KindSlower, Now: p90, Before: usual, NowSamples: recent.Turn.n, BeforeSample: before.Turn.n}
	change.Text = fmt.Sprintf("p90 %s, before %s", secondsText(p90), secondsText(usual))
	if change.Mostly, change.Why = mostly(recent, before); change.Mostly != "" {
		change.Text += ", mostly " + change.Mostly
	}
	if change.Why != "" {
		change.Text += " (" + change.Why + ")"
	}
	return change
}

// mostly names the part of a mean turn that grew most, if that is at least half of the growth.
func mostly(recent, before *tally) (part, why string) {
	now, then := recent.split(), before.split()
	grown := recent.Turn.mean() - before.Turn.mean()
	most := 0.0
	for _, p := range []struct {
		name      string
		now, then float64
	}{
		{partLine, now.Line, then.Line},
		{partQueue, now.Queue, then.Queue},
		{partRead, now.Read, then.Read},
		{partWrite, now.Write, then.Write},
		{partPause, now.Pause, then.Pause},
	} {
		if p.now-p.then > most {
			part, most = p.name, p.now-p.then
		}
	}
	if grown <= 0 || most < grown/2 {
		return "", ""
	}
	switch part {
	case partRead:
		why = because(recent.Unread, before.Unread, recent.Reading, before.Reading, "to read")
		if 2*recent.ReadMayWait > recent.Turn.n {
			part = partMayWait
		}
	case partWrite:
		why = because(recent.Output, before.Output, recent.Writing, before.Writing, "to write")
	}
	return part, why
}

// because tells more work from a lower speed.
func because(tokens, tokensBefore, speed, speedBefore rate, what string) string {
	const enough = 1.3
	now, then := tokens.perTurn(), tokensBefore.perTurn()
	more := 1.0
	if now.Known && then.Value > 0 {
		more = now.Value / then.Value
	}
	fast, before := speed.perSecond(), speedBefore.perSecond()
	slower := 1.0
	if fast.Value > 0 && before.Known {
		slower = before.Value / fast.Value
	}
	switch {
	case more >= enough && more >= slower:
		return fmt.Sprintf("%.0f tokens a turn %s, before %.0f", now.Value, what, then.Value)
	case slower >= enough:
		return fmt.Sprintf("%.0f tokens/s, before %.0f", fast.Value, before.Value)
	}
	return ""
}

func secondsText(s float64) string {
	switch {
	case s < 10:
		return fmt.Sprintf("%.1f s", s)
	case s < 120:
		return fmt.Sprintf("%.0f s", s)
	}
	return fmt.Sprintf("%.0f min", s/60)
}
