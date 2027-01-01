package handlers

import (
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// hostLists sorts the hosts by what their lists of models are worth after a start. It is taken
// before a model is looked up and used for all that follows from that lookup: a list that comes
// in between would otherwise vouch for an answer that the old one gave.
type hostLists struct {
	// old are those that may no longer have what they are known for.
	old map[*domain.Availability]oldList
	// awaited are those that will soon say what they have, whether anything is known of them or
	// not. Any of them may have got the model since the last run.
	awaited map[*domain.Availability]struct{}
}

type oldList int

const (
	// listNew is the zero value, for hosts that are in neither map.
	listNew oldList = iota
	listToCome
	// listFailed is a host that was asked and did not say. It is used for what it had, or it would
	// be out of use for as long as its list fails.
	listFailed
)

func oldListOf(endpoint *domain.Endpoint) oldList {
	switch {
	case !endpoint.MayLackModels():
		return listNew
	case endpoint.Availability.HasListFailed():
		return listFailed
	default:
		return listToCome
	}
}

// readLists returns nothing to wait for when the hosts are not known.
func (a *Application) readLists(ctx context.Context) (lists hostLists) {
	if a.repository == nil {
		return lists
	}
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		return lists
	}
	for _, endpoint := range usableEndpoints(ctx, endpoints) {
		said := endpoint.Availability
		if state := oldListOf(endpoint); state != listNew {
			if lists.old == nil {
				lists.old = make(map[*domain.Availability]oldList)
			}
			lists.old[said] = state
		}
		if !said.ListAwaited() && !said.FirstLookPending() || said.HasListFailed() {
			continue
		}
		// One that is down may stay so for days.
		if endpoint.LastChecked.IsZero() || endpoint.Status.IsRoutable() {
			if lists.awaited == nil {
				lists.awaited = make(map[*domain.Availability]struct{})
			}
			lists.awaited[said] = struct{}{}
		}
	}
	return lists
}

// of returns what the list of endpoint was worth. One that was not there then is new.
func (l hostLists) of(endpoint *domain.Endpoint) oldList {
	if state, ok := l.old[endpoint.Availability]; ok {
		return state
	}
	return oldListOf(endpoint)
}

// withNew leaves out the endpoints with an old list.
func (l hostLists) withNew(endpoints []*domain.Endpoint) []*domain.Endpoint {
	return slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool { return l.of(e) != listNew })
}

// settled reports whether endpoints, which all have old lists, may be used: nobody else is about
// to say that it has the model. Until then one of them may answer that there is no such model,
// and a client gives up at that.
func (l hostLists) settled(endpoints []*domain.Endpoint) bool {
	return len(l.awaited) == 0 && !slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return l.of(e) == listToCome })
}

// awaitLists waits until one of the hosts awaited in lists is so no longer, and reports whether
// that has happened.
func (a *Application) awaitLists(ctx context.Context, lists hostLists, deadline time.Time) bool {
	for {
		now := a.readLists(ctx)
		for host := range lists.awaited {
			if _, still := now.awaited[host]; !still {
				return true
			}
		}
		if len(lists.awaited) == 0 || ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
		time.Sleep(firstLookPoll)
	}
}
