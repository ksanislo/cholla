package balancer

import (
	"context"

	"github.com/thushan/olla/internal/core/domain"
)

// Shares returns, by name, what the client in ctx may use of each of endpoints now: what the
// host has left for it, within the limits of its key. It is nil when places are not counted.
func (a *Admission) Shares(ctx context.Context, endpoints []*domain.Endpoint) map[string]*domain.FleetShare {
	if a.priority == nil {
		return nil
	}
	client := domain.ClientFrom(ctx)
	shares := make(map[string]*domain.FleetShare, len(endpoints))

	a.mu.Lock()
	defer a.mu.Unlock()
	load := a.load(client)
	for _, endpoint := range endpoints {
		active, limit := a.priority.activeRequests(endpoint), a.priority.activeLimit(endpoint, "")
		places := noLimit
		if limit > 0 {
			places = int(limit - a.priority.kept(ctx, endpoint, limit))
		}
		most, left := load.roomOn(endpoint)
		share := &domain.FleetShare{
			Free:     reportedSlots(max(0, min(a.priority.spare(ctx, endpoint), left))),
			Places:   reportedSlots(max(0, min(places, most))),
			Overtake: a.priority.overtakers(ctx, endpoint, active, limit),
			Queued:   endpoint.Availability.Queued(),
		}
		for rank := range share.Overtake {
			share.Overtake[rank] = max(0, min(share.Overtake[rank], left))
		}
		if left <= 0 {
			share.Overtake = nil
		}
		if use := endpoint.Availability.ContextUse(); use != nil {
			share.ContextTotal, share.ContextActive = use.Total, use.Active
		}
		shares[endpoint.Name] = share
	}
	return shares
}

// roomOn returns how many requests the client's limits allow on endpoint at most, and how many
// more now. Those in line at a peer count, as they may begin at any time.
func (c *clientLoad) roomOn(endpoint *domain.Endpoint) (most, left int) {
	most, left = noLimit, noLimit
	if group := c.group; group != nil && group.limits != nil {
		// What the group has left is the client's too: it is one limit over all of them.
		if limit := group.limits.MaxConcurrent; limit > 0 {
			most, left = min(most, limit), min(left, limit-group.total-group.handed)
		}
		if limit := group.limits.Hosts[endpoint.Name]; limit > 0 {
			most, left = min(most, limit), min(left, limit-group.running[endpoint.Name]-group.inLine[endpoint.Name])
		}
	}
	if c.limits == nil {
		return most, left
	}
	if limit := c.limits.MaxConcurrent; limit > 0 {
		most, left = min(most, limit), min(left, limit-c.total-c.handed)
	}
	if limit := c.limits.Keychain[endpoint.Name].MaxConcurrent; limit > 0 {
		most, left = min(most, limit), min(left, limit-c.running[endpoint.Name]-c.inLine[endpoint.Name])
	}
	return most, left
}
