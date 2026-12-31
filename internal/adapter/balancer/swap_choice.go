package balancer

import (
	"slices"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// emptyWithSlot returns the endpoints where a load evicts nothing, the quickest if known.
func emptyWithSlot(candidates []swapCandidate) []*domain.Endpoint {
	var empty []*swapCandidate
	for i := range candidates {
		if c := &candidates[i]; !c.hot && !c.occupied && c.under(0) {
			empty = append(empty, c)
		}
	}
	return quickest(empty)
}

// idleWithSlot returns the endpoints whose models are not in use, for one of them to load
// another. The one that has been idle for longest comes first, then the quickest to load, then the
// one that loses the least of the conversations it keeps.
func idleWithSlot(candidates []swapCandidate) []*domain.Endpoint {
	var idle []*swapCandidate
	free := func(c *swapCandidate) bool { return c.occupied && !c.inUse && c.under(0) }
	spared := sparingTasksIf(candidates, free)
	for i := range spared {
		c := &spared[i]
		if !free(c) {
			continue
		}
		if len(idle) > 0 && c.idle > idle[0].idle {
			idle = idle[:0]
		}
		if len(idle) == 0 || c.idle == idle[0].idle {
			idle = append(idle, c)
		}
	}
	return fewestLost(quickest(idle))
}

// quickest keeps those that load their model fastest, or all if one does not say.
func quickest(candidates []*swapCandidate) []*domain.Endpoint {
	unknown := slices.ContainsFunc(candidates, func(c *swapCandidate) bool { return c.loadTime <= 0 })
	var picked []*domain.Endpoint
	var best time.Duration
	for _, c := range candidates {
		if !unknown && len(picked) > 0 && c.loadTime < best {
			picked = picked[:0]
		}
		if unknown || len(picked) == 0 || c.loadTime == best {
			picked, best = append(picked, c.endpoint), c.loadTime
		}
	}
	return picked
}

// sparingTasks leaves out the endpoints that are the last one for some task, as long as
// another has a place.
func sparingTasks(candidates []swapCandidate) []swapCandidate {
	return sparingTasksIf(candidates, func(c *swapCandidate) bool { return c.under(0) })
}

func sparingTasksIf(candidates []swapCandidate, usable func(*swapCandidate) bool) []swapCandidate {
	other := func(c swapCandidate) bool { return !c.lastOfTask && usable(&c) }
	if !slices.ContainsFunc(candidates, other) {
		return candidates
	}
	return slices.DeleteFunc(slices.Clone(candidates), func(c swapCandidate) bool { return c.lastOfTask })
}

// markLastOfTask finds the candidates that would leave a task without any loaded model by
// loading theirs. live lists the endpoints that take requests, or is nil if that is not
// known. The caller holds the lock.
func (l *LoadedModels) markLastOfTask(candidates []swapCandidate, live []*domain.Endpoint, now time.Time) {
	if len(l.tasks) == 0 || !slices.ContainsFunc(candidates, func(c swapCandidate) bool { return c.occupied }) {
		return
	}
	serves := func(host *hostModels, task map[string]struct{}) bool {
		if !host.known(now) {
			return false
		}
		for model := range host.models() {
			if _, ok := task[config.QualityModelKey(model)]; ok {
				return true
			}
		}
		return false
	}
	for _, task := range l.tasks {
		holder, holders := "", 0
		for url, host := range l.hosts {
			up := live == nil || slices.ContainsFunc(live, func(e *domain.Endpoint) bool { return e.URLString == url })
			if up && serves(host, task) {
				holder, holders = url, holders+1
			}
		}
		if holders != 1 {
			continue
		}
		for i := range candidates {
			c := &candidates[i]
			if _, still := task[config.QualityModelKey(c.model)]; c.occupied && !still && c.endpoint.URLString == holder {
				c.lastOfTask = true
			}
		}
	}
}
