package balancer

import (
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// settledFor is how long a conversation stays after it has changed its host, so that
	// two hosts that fill up in turn do not pass it back and forth.
	settledFor = 5 * time.Minute

	// Moving pays off if the conversation is read again in less time than its next turns
	// save. How they will look is not known, so these stand for an agent at work.
	returnTurns = 10
	turnReads   = 2000 // tokens
	turnWrites  = 500
)

// returns finds a host with a higher priority than the one that w's conversation is on,
// with a suitable model loaded and a free place, or nil if the conversation had better
// stay. The caller holds the lock.
func (a *Admission) returns(w *waiter, pinned *domain.Endpoint, candidates []*domain.Endpoint, opts placeOptions, now time.Time) *domain.Endpoint {
	if !a.sticky.cfg.ReturnToPriority || now.Sub(w.home.moved) < settledFor {
		return nil
	}
	if slices.ContainsFunc(domain.RequestTaskFrom(w.ctx).PreferHosts, func(name string) bool { return strings.EqualFold(name, pinned.Name) }) {
		return nil
	}
	var higher []*domain.Endpoint
	for _, endpoint := range candidates {
		if endpoint.Priority > pinned.Priority && (endpoint.Peer || endpoint.ReportsLoaded()) && w.gainsFrom(pinned, endpoint) {
			higher = append(higher, endpoint)
		}
	}
	if len(higher) == 0 || !a.priority.weighsModels(w.ctx, higher) {
		return nil
	}
	opts.loadedOnly = true
	if choice := constants.GetModelChoice(w.ctx); choice != nil && w.home.model != "" {
		opts.suits = func(model string) bool { return choice.AsGood(model, w.home.model) }
	}
	endpoint := a.priority.selectPlace(w.ctx, higher, opts)
	if endpoint != nil && a.logger != nil {
		a.logger.Info("Conversation returns to a host with a higher priority", "from", pinned.Name, "to", endpoint.Name)
	}
	return endpoint
}

// gainsFrom reports whether the conversation is worth reading again on another host. It is
// when one of them does not say how fast it is, because the priority is then all there is.
func (w *waiter) gainsFrom(pinned, other *domain.Endpoint) bool {
	length := w.promptTokens()
	var kept int64
	for _, tag := range tagsOf(lookupKeys(constants.GetStickyAffinity(w.ctx))...) {
		if chat, ok := other.Availability.Chat(tag); ok && chat.Where != domain.ChatOnFile {
			kept = max(kept, chat.Tokens)
		}
	}
	if kept > 0 && kept >= length/2 {
		return true
	}
	oldRead, oldWrite := pinned.Availability.Speeds(modelCandidates(w.ctx, pinned))
	newRead, newWrite := other.Availability.Speeds(modelCandidates(w.ctx, other))
	if length == 0 || oldRead <= 0 || oldWrite <= 0 || newRead <= 0 || newWrite <= 0 {
		return true
	}
	saved := turnReads/oldRead + turnWrites/oldWrite - turnReads/newRead - turnWrites/newWrite
	return float64(length-kept)/newRead < saved*returnTurns
}
