package balancer

import (
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// chatTurns says until when a model counts as in use after the turns of chats.
type chatTurns struct {
	until time.Time // the latest of all
	// unnamed is that of turns that cannot be told apart: of others, or known by their client alone.
	unnamed time.Time
	// named has those of the chats that are known, by the key of the last turn.
	named map[string]chatTurn
}

type chatTurn struct {
	until time.Time
	also  string // the other key of the chat, if it has one
}

// chatOf is by what the request's chat is recognised. ok is false if its key stands for more than
// one chat. Two clients may well begin a chat with the same words.
func chatOf(ctx context.Context) (affinity domain.StickyAffinity, client string, ok bool) {
	affinity = constants.GetStickyAffinity(ctx)
	if known := domain.ClientFrom(ctx); known != nil {
		client = known.Name + "\x00"
	}
	return affinity, client, len(affinity.Tags) > 0
}

// isOf reports whether turn, filed under key, was one of the chat.
func (turn chatTurn) isOf(key string, affinity *domain.StickyAffinity, client string) bool {
	if affinity.Also != "" && turn.also == client+affinity.Also {
		return true
	}
	if affinity.Lookup == nil {
		return key == client+affinity.Key
	}
	return slices.ContainsFunc(affinity.Lookup, func(k string) bool { return key == client+k })
}

// note counts the model as in use until then, for the chat of ctx.
func (t *chatTurns) note(ctx context.Context, until, now time.Time) {
	t.until = later(t.until, until)
	affinity, client, ok := chatOf(ctx)
	if !ok {
		t.unnamed = later(t.unnamed, until)
		return
	}
	if t.named == nil {
		t.named = make(map[string]chatTurn, 1)
	}
	for key, turn := range t.named {
		own := turn.isOf(key, &affinity, client)
		if own {
			until = later(until, turn.until)
		}
		if own || !now.Before(turn.until) {
			delete(t.named, key)
		}
	}
	// Another chat that began with the same words has the same key.
	key := client + affinity.Key
	turn := chatTurn{until: later(until, t.named[key].until)}
	if affinity.Also != "" {
		turn.also = client + affinity.Also
	}
	t.named[key] = turn
}

// drop ends what the chat of ctx has had of the model, as it has gone on with another.
func (t *chatTurns) drop(ctx context.Context) {
	affinity, client, ok := chatOf(ctx)
	if !ok {
		return
	}
	t.until = t.unnamed
	for key, turn := range t.named {
		if turn.isOf(key, &affinity, client) {
			delete(t.named, key)
			continue
		}
		t.until = later(t.until, turn.until)
	}
}

// byOthers is until when the model is in use by any chat but that of ctx.
func (t *chatTurns) byOthers(ctx context.Context) time.Time {
	affinity, client, ok := chatOf(ctx)
	if !ok {
		return t.until
	}
	until := t.unnamed
	for key, turn := range t.named {
		if !turn.isOf(key, &affinity, client) {
			until = later(until, turn.until)
		}
	}
	return until
}

// turnsOf returns the turns of model, to add to.
func (h *hostModels) turnsOf(model string) *chatTurns {
	turns, ok := h.turns[model]
	if !ok {
		turns = &chatTurns{}
		h.turns[model] = turns
	}
	return turns
}

// waitFor finds the host where a recent chat is all that keeps the request waiting, the one that
// is free first. It returns nil if something else does as well.
func waitFor(candidates []swapCandidate) (found *domain.WaitFor) {
	for i := range candidates {
		c := &candidates[i]
		if c.hot {
			return nil // it waits for a place there
		}
		if !c.occupied || c.busy || c.recent.IsZero() || !c.under(0) || found != nil && !c.recent.Before(found.Until) {
			continue
		}
		found = &domain.WaitFor{Host: c.endpoint.Name, Until: c.recent}
		if len(c.replaces) > 0 {
			found.Model = c.replaces[0]
		}
	}
	return found
}

// noteWaitFor shows what w waits for, and logs it when that is another host than before.
func (a *Admission) noteWaitFor(w *waiter, found *domain.WaitFor, now time.Time) {
	domain.RequestProgressFrom(w.ctx).WaitFor(found)
	if found == nil {
		return
	}
	if a.logger != nil && w.waitsFor != found.Host {
		id, _ := w.ctx.Value(constants.ContextRequestIdKey).(string)
		a.logger.Info("Request waits for recent chats with another model to be over, as no other host can take it",
			"endpoint", found.Host, "loaded", found.Model, "for", found.Until.Sub(now).Round(time.Second).String(), "request_id", id)
	}
	w.waitsFor = found.Host
}
