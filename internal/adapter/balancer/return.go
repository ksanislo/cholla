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

	// A request with less than this share of the tokens of the one before it comes from a
	// client that has compacted its history.
	compactedShare = 0.6
)

// returns finds a host that comes before the one that w's conversation is on, by class and priority,
// with a suitable model loaded and a free place, or nil if the conversation had better
// stay. The caller holds the lock.
func (a *Admission) returns(w *waiter, pinned *domain.Endpoint, candidates []*domain.Endpoint, opts placeOptions, now time.Time) *domain.Endpoint {
	// With most of the conversation to be read again anyway, a move costs nothing extra.
	fresh := w.readsAnew(pinned)
	if !a.goesBack(pinned) || w.ticket.SentHome || (!fresh && now.Sub(w.home.moved) < settledFor) {
		return nil
	}
	if slices.ContainsFunc(domain.RequestTaskFrom(w.ctx).PreferHosts, func(name string) bool { return strings.EqualFold(name, pinned.Name) }) {
		return nil
	}
	var higher []*domain.Endpoint
	for _, endpoint := range candidates {
		if after(pinned, endpoint) && (endpoint.Peer || endpoint.ReportsLoaded()) && (fresh || w.gainsFrom(pinned, endpoint)) {
			higher = append(higher, endpoint)
		}
	}
	if len(higher) == 0 || !a.priority.weighsModels(w.ctx, higher) {
		return nil
	}
	if !a.priority.maySendBack(w.ctx, pinned, candidates, opts.blocked) {
		return nil
	}
	opts.loadedOnly, opts.only = true, higher
	if choice := constants.GetModelChoice(w.ctx); choice != nil && w.home.model != "" {
		opts.suits = func(model string) bool { return choice.AsGood(model, w.home.model) }
	}
	endpoint := a.priority.selectPlace(w.ctx, candidates, opts)
	if endpoint != nil && a.logger != nil && !opts.look {
		a.logger.Info("Conversation returns to an endpoint with a higher priority", "from", pinned.Name, "to", endpoint.Name)
	}
	return endpoint
}

// goesBack reports whether conversations on endpoint look for a host with a higher priority.
func (a *Admission) goesBack(endpoint *domain.Endpoint) bool {
	if endpoint.ReturnToPriority != nil {
		return *endpoint.ReturnToPriority
	}
	return a.sticky.cfg.ReturnToPriority
}

// readsAnew reports whether pinned has little left of the conversation that it could use,
// because the client has compacted the history or because it keeps only a small part.
func (w *waiter) readsAnew(pinned *domain.Endpoint) bool {
	length, last := w.length(), w.home.length
	if w.home.alone && length.tokens > 0 && length.counted == last.counted && float64(length.tokens) < compactedShare*float64(last.tokens) {
		return true
	}
	// A backend lists tokens, which a guess from the body is too far from: images are long.
	kept, known := w.keptOn(pinned)
	return known && length.counted && kept < length.tokens/2
}

// keptOn returns how many tokens of the conversation endpoint has in memory. known is false
// if it does not list the conversation.
func (w *waiter) keptOn(endpoint *domain.Endpoint) (tokens int64, known bool) {
	for _, tag := range tagsOf(lookupKeys(constants.GetStickyAffinity(w.ctx))...) {
		chat, ok := endpoint.Availability.Chat(tag)
		if !ok {
			continue
		}
		known = true
		if chat.Where != domain.ChatOnFile {
			tokens = max(tokens, chat.Usable())
		}
	}
	return tokens, known
}

// gainsFrom reports whether the conversation is worth reading again on another host. It is
// when one of them does not say how fast it is, because the priority is then all there is.
func (w *waiter) gainsFrom(pinned, other *domain.Endpoint) bool {
	length := w.promptTokens()
	kept, _ := w.keptOn(other)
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
