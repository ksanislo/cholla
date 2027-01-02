package balancer

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// hostsRemoved is the answer when the configuration no longer has any host that a waiting
// request could go to.
const hostsRemoved = "the endpoints for this request have been removed, try again"

// MembersChanged makes waiting requests go by the clients and endpoints that are configured
// now. Requests of removed clients are refused, also those that wait at a peer. Running ones
// go on, and count for the client's limits until they end.
func (a *Admission) MembersChanged() {
	a.mu.Lock()
	for _, load := range a.clients {
		current, valid := load.limits.Current()
		if load.limits = current; !valid {
			load.end(domain.ErrClientRemoved())
		}
		// A client that has left its group leaves its counts now, and not at its next request,
		// so that the group can be forgotten once what it held has ended.
		a.setGroup(load, current, valid)
	}
	if a.cfg.Enabled {
		now := time.Now()
		for _, w := range slices.Clone(a.waiting) {
			if err := a.obsolete(w, now); err != nil {
				a.refuse(w, err)
			}
		}
	}
	a.forgetIdle()
	a.mu.Unlock()
	a.wake()
}

// obsolete says why w has nothing left to wait for since the configuration has changed, or
// returns nil. The caller holds the lock.
func (a *Admission) obsolete(w *waiter, now time.Time) error {
	if w.client.Removed() {
		return domain.ErrClientRemoved()
	}
	for _, endpoint := range w.endpoints {
		if domain.MayUse(w.ctx, endpoint) {
			return nil
		}
	}
	if len(w.endpoints) == 0 {
		return nil
	}
	return &domain.AdmissionError{
		Status: http.StatusServiceUnavailable, RetryAfter: limitRetryAfter, Waited: w.ticket.Waited + now.Sub(w.since), Code: domain.RefusedHostsRemoved, Reason: hostsRemoved,
	}
}

// refuse ends the wait of w with err. The caller holds the lock.
func (a *Admission) refuse(w *waiter, err error) {
	w.err = err
	a.dequeue(w)
	close(w.done)
}

// forgetIdle drops the counts of clients that are gone and have nothing running any more, and
// then those of groups that no client of theirs is left. The caller holds the lock.
func (a *Admission) forgetIdle() {
	for name, load := range a.clients {
		if load.limits.Removed() && load.total == 0 && load.waiting == 0 {
			load.end(domain.ErrClientRemoved())
			delete(a.clients, name)
		}
	}
	for name, group := range a.groups {
		if group.total > 0 || group.handed > 0 || a.stillIn(name) {
			continue
		}
		delete(a.groups, name)
	}
}

// stillIn reports whether a client that is here counts for the group. The caller holds the lock.
func (a *Admission) stillIn(name string) bool {
	for _, load := range a.clients {
		if load.group != nil && load.group.limits != nil && load.group.limits.Name == name {
			return true
		}
	}
	return false
}

// seen notes the client of a request that is counted here.
func (c *clientLoad) seen(client *domain.Client, closing context.Context) {
	current, valid := client.Current()
	if !valid && c.limits != nil {
		return // an old request must not put its limits in the place of a newer client's
	}
	c.limits = current
	if valid && c.closing.Err() != nil && closing.Err() == nil {
		c.closing, c.end = context.WithCancelCause(closing) // it was removed and is back
	}
}
