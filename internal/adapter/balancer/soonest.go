package balancer

import (
	"context"
	"fmt"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// soonestSaved is how many seconds sooner the first token has to come, and soonestShare
	// how much of what the order of the day would have taken, before an urgent request changes
	// host. Both, or the order stays: two hosts that are near one another would otherwise take
	// turns with every request.
	soonestSaved = 0.3
	soonestShare = 0.25

	// soonestReason names the choice in X-Olla-Routing-Reason.
	soonestReason = "soonest_first_token"
)

// Soonest says how soon the first token would come from a host, from what the requests there
// took. seconds is 0 when too little has been measured for it to say anything, which is no
// reason to think the host quick; samples is how many requests it is measured from. held says
// that the chat of this request is known to be on the host, so that only the rest of the prompt
// is counted there.
type Soonest interface {
	FirstToken(model, host string, prompt, busy int64, held bool) (seconds float64, samples int)
}

// WithSoonest lets an urgent request go to the host that would give the first word soonest.
func WithSoonest(s Soonest) PriorityOption {
	return func(p *PrioritySelector) { p.soonest = s }
}

// pickSoonest narrows picked to the host that would give the first token soonest. Only the
// urgent ones do it: somebody waits for their answer, and there speed counts more than order.
// Where nothing has been measured, or the gain is not clear, the order of the day stays.
// prefer_hosts, a client's keychain and the endpoints that are held back are all behind the
// choice of hosts already, so they still win. filed is the endpoint that has the conversation
// of this request, if any: only there is the part of the prompt it has read counted.
//
// look only finds out: nothing is named then, as the request may go elsewhere after all. The
// caller holds the lock of the loaded models, which the measurements do not take.
func (p *PrioritySelector) pickSoonest(ctx context.Context, candidates []swapCandidate, picked []*domain.Endpoint, prompt int64, filed string, look bool) []*domain.Endpoint {
	rank, _ := constants.GetRequestRank(ctx)
	if p.soonest == nil || rank.Rank < domain.UrgentRank || len(picked) < 2 {
		return picked
	}
	soonest := func(endpoint *domain.Endpoint) (float64, bool) {
		for i := range candidates {
			if candidates[i].endpoint != endpoint {
				continue
			}
			// A host that has yet to load the model takes seconds to minutes before its first
			// token, which no reading speed of a fraction of a second makes up for, and what
			// was measured there may be of a model it does not hold any more. It is left out,
			// so an urgent request stays with the order of the day rather than wait for a load.
			if !candidates[i].hot {
				return 0, false
			}
			held := filed != "" && endpoint.URLString == filed
			// active is what this Olla knows of the busyness of the host: the requests of ours
			// on it and what it says runs beside them. A peer says nothing of the latter and
			// reports no count of its own, and the requests we sent it carry no count of its
			// others either, so every wait bucket of a peer holds the same average and this
			// number cannot move what is estimated for it.
			seconds, samples := p.soonest.FirstToken(candidates[i].model, endpoint.Name, prompt, candidates[i].active, held)
			return seconds, samples > 0 && seconds > 0
		}
		return 0, false
	}
	// The quickest of what is measured comes first, as when nothing is measured nothing more
	// need be found and the order of the day is not worth working out.
	var best *domain.Endpoint
	quickest := 0.0
	for _, endpoint := range picked {
		if seconds, ok := soonest(endpoint); ok && (best == nil || seconds < quickest) {
			best, quickest = endpoint, seconds
		}
	}
	if best == nil {
		return picked // nothing measured at all, so nothing can be said about a gain
	}
	// The order of the day is what has to be beaten, and it is not the first of picked: that
	// is only the order in which the steps that narrowed it found the hosts.
	today := todayIs(candidates, picked)
	worst, known := soonest(today)
	if !known {
		return picked // nothing measured there, so the gain cannot be worked out
	}
	if today == best {
		return picked
	}
	if saved := worst - quickest; saved > soonestSaved && saved > soonestShare*worst {
		if !look {
			p.nameSoonest(ctx, best, worst, quickest)
		}
		return []*domain.Endpoint{best}
	}
	return picked
}

// todayIs is the host the order of the day would take: the highest priority among picked, then
// the emptiest, and the first of those that are equal. It leaves out the random choice that
// selectByPriority makes among equals, so that the same request asks the same question twice.
func todayIs(candidates []swapCandidate, picked []*domain.Endpoint) *domain.Endpoint {
	fill := candidateFill(candidates)
	best := picked[0]
	for _, endpoint := range picked[1:] {
		switch {
		case endpoint.Priority > best.Priority:
			best = endpoint
		case endpoint.Priority < best.Priority:
		case fill(endpoint).emptierThan(fill(best)):
			best = endpoint
		}
	}
	return best
}

// nameSoonest says in the answer why the host is not the one the order of the day names.
func (p *PrioritySelector) nameSoonest(ctx context.Context, best *domain.Endpoint, worst, quickest float64) {
	if note := constants.GetHostChoice(ctx); note != nil {
		note.Host, note.Reason = best.Name, fmt.Sprintf("%s: %.2fs of %.2fs", soonestReason, quickest, worst)
	}
	p.logSoonest(best, worst, quickest)
}

func (p *PrioritySelector) logSoonest(best *domain.Endpoint, worst, quickest float64) {
	if p.logger == nil {
		return
	}
	p.logger.Info("Urgent request goes to the endpoint that would answer soonest",
		"endpoint", best.Name, "soonest_s", fmt.Sprintf("%.2f", quickest), "order_s", fmt.Sprintf("%.2f", worst))
}
