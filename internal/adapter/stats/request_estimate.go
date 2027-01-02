package stats

import (
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// minEstimateSamples is how many turns each part of an estimate needs. One odd answer among
// fewer would decide it.
const minEstimateSamples = 5

// TurnEstimate is how long a turn should take.
type TurnEstimate struct {
	// Seconds is unknown while there are too few samples.
	Seconds domain.Maybe[float64] `json:"seconds,omitzero"`
	// Samples is the number of turns behind the part with the fewest.
	Samples int `json:"samples"`
}

// turnBook has what estimates are made of.
type turnBook struct {
	// models has a model's output on all hosts, because how much it says does not depend on
	// where it runs. hosts has the speeds, which do.
	models map[string]*tally
	hosts  map[groupKey]*tally
}

func newTurnBook(records []*domain.RequestRecord) turnBook {
	book := turnBook{models: make(map[string]*tally), hosts: make(map[groupKey]*tally)}
	for _, record := range records {
		if record.Host == "" {
			continue
		}
		model := strings.ToLower(record.Model)
		// The machine behind a link is no part of it: an estimate is about the link.
		key := groupKey{first: model, second: record.Host}
		if book.models[model] == nil {
			book.models[model] = &tally{}
		}
		if book.hosts[key] == nil {
			book.hosts[key] = &tally{}
		}
		book.models[model].add(record)
		book.hosts[key].add(record)
	}
	return book
}

// estimate adds up the waiting, the reading of the uncached part of the prompt, and the
// writing of as much as the model says on average.
func (b *turnBook) estimate(model, host string, uncached, waitS float64) TurnEstimate {
	model = strings.ToLower(model)
	said, there := b.models[model], b.hosts[groupKey{first: model, second: host}]
	if said == nil || there == nil {
		return TurnEstimate{}
	}
	samples := min(len(said.output), there.writing.samples)
	if uncached > 0 {
		samples = min(samples, there.reading.samples)
	}
	estimate := TurnEstimate{Samples: samples}
	if samples < minEstimateSamples {
		return estimate
	}
	seconds := waitS + mean(said.output)/there.writing.perSecond().Value
	if uncached > 0 {
		seconds += uncached / there.reading.perSecond().Value
	}
	estimate.Seconds = domain.Known(seconds)
	return estimate
}

func mean(values []float64) float64 {
	sum := 0.0
	for _, value := range values {
		sum += value
	}
	return sum / float64(max(1, len(values)))
}

// EstimateTurn says how long a turn of model on host should take from now: waiting, then
// reading uncached tokens at the speed of that host, then writing the model's usual answer.
// Nothing decides by it yet. It goes through all records, so a caller that needs it for
// every request should keep the result for a while.
func (l *RequestLog) EstimateTurn(model, host string, uncached int64, waiting time.Duration) TurnEstimate {
	book := newTurnBook(l.records(nil))
	return book.estimate(model, host, float64(max(0, uncached)), max(0, waiting).Seconds())
}

// addEstimates gives every model and host the estimate for the model's usual prompt, so that
// the hosts of one model can be compared, with the waiting that is usual on each.
func addEstimates(summaries []RequestSummary, records []*domain.RequestRecord) {
	book := newTurnBook(records)
	for i := range summaries {
		summary := &summaries[i]
		usual := book.models[strings.ToLower(summary.Model)]
		if usual == nil || len(usual.unread) == 0 || summary.WaitS == nil {
			continue
		}
		estimate := book.estimate(summary.Model, summary.Host, mean(usual.unread), summary.WaitS.Mean)
		summary.Estimate = &estimate
	}
}
