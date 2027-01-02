package balancer

import (
	"context"
	"slices"
	"strings"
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

// chatKeys is the keys of one chat, put together once per call so that looking each recent chat
// over is then one look-up, or one walk over the history when a set would not pay for itself. The
// history keys are kept as they were given, without the client glued on: a recent chat is this
// chat's when its key carries the client's prefix and what follows is one of them.
type chatKeys struct {
	// lookup holds the history keys as they were given, for the turns weighing that are many
	// enough for a set to pay for itself.
	lookup map[string]struct{}
	// prefix is the client, which every key of the chat begins with.
	prefix string
	// own is prefix+Key, for an affinity that carries no Lookup.
	own string
	// also is prefix+Also, empty when the request has no second key.
	also string
	// walk holds the history keys as they were given too, for the few turns weighing where a
	// set would cost more to build than the walk it saves. lookup and walk both being nil
	// means the affinity carried no Lookup, so only own stands for the chat.
	walk []string
}

// turnsForSet is how many recent chats have to be weighed for a set of the history keys to be
// worth building. A set costs one insert per history key and then one look-up per recent chat; a
// walk costs a comparison per pair of the two. An insert costs several comparisons, so the walk is
// the dearer of them only once a few recent chats are there to weigh, and below that the walk is
// also the cheaper of the two for a short history. Weighing one recent chat, the usual case of a
// host with a single chat on it, keeps the walk whatever the history, and so costs no more than
// the one-by-one comparison this replaced.
const turnsForSet = 4

// newChatKeys puts together the keys that affinity and client stand for, turns being how many
// recent chats are to be weighed against them.
func newChatKeys(affinity domain.StickyAffinity, client string, turns int) chatKeys {
	keys := chatKeys{prefix: client}
	switch {
	case affinity.Lookup == nil:
		keys.own = client + affinity.Key
	case turns < turnsForSet:
		keys.walk = affinity.Lookup
	default:
		keys.lookup = make(map[string]struct{}, len(affinity.Lookup))
		for _, key := range affinity.Lookup {
			keys.lookup[key] = struct{}{}
		}
	}
	if affinity.Also != "" {
		keys.also = client + affinity.Also
	}
	return keys
}

// has reports whether turn, filed under key, was one of the chat.
func (keys chatKeys) has(key string, turn chatTurn) bool {
	if keys.also != "" && turn.also == keys.also {
		return true
	}
	if keys.lookup == nil && keys.walk == nil {
		return key == keys.own
	}
	rest, ok := strings.CutPrefix(key, keys.prefix)
	if !ok {
		return false
	}
	if keys.lookup != nil {
		_, found := keys.lookup[rest]
		return found
	}
	return slices.Contains(keys.walk, rest)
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
	if len(t.named) > 0 {
		keys := newChatKeys(affinity, client, len(t.named))
		for key, turn := range t.named {
			own := keys.has(key, turn)
			if own {
				until = later(until, turn.until)
			}
			if own || !now.Before(turn.until) {
				delete(t.named, key)
			}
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
	if len(t.named) == 0 {
		return
	}
	keys := newChatKeys(affinity, client, len(t.named))
	for key, turn := range t.named {
		if keys.has(key, turn) {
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
	if len(t.named) == 0 {
		return until
	}
	keys := newChatKeys(affinity, client, len(t.named))
	for key, turn := range t.named {
		if !keys.has(key, turn) {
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
		a.logger.Info("Request waits for recent chats with another model to be over, as no other endpoint can take it",
			"endpoint", found.Host, "loaded", found.Model, "for", found.Until.Sub(now).Round(time.Second).String(), "request_id", id)
	}
	w.waitsFor = found.Host
}
