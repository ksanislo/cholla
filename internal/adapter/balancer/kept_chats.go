package balancer

import (
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// chatHome is where a request's conversation was last answered.
type chatHome struct {
	// moved is when it last changed its endpoint.
	moved time.Time
	// left is where the conversation goes once that is back in use.
	left *leftPin
	url  string
	// source is the key source that found it.
	source string
	model  string
	// filed is an endpoint that could read the conversation back from a file, which is only
	// worth something between endpoints that are otherwise equal.
	filed string
	// prompt is what its last answer said of its own prompt, zero if nothing was remembered.
	prompt domain.ChatPrompt
	// pin is what is recorded of it there.
	pin pin
	// length is that of its last request, 0 if unknown.
	length promptLength
	// alone is set when no other conversation is likely to have been found in its place.
	alone bool
	// restored is set when the endpoint said so, and not a pin.
	restored bool
	// decided is set when it was answered elsewhere because of an outage, and whether it goes
	// back is known now. Its pin does not say so yet.
	decided bool
}

// promptLength is how long a conversation is.
type promptLength struct {
	tokens int64
	// counted is false when it is only guessed from the size of the body.
	counted bool
}

// movedTo is moved after the next turn has gone to url.
func (h *chatHome) movedTo(url string) time.Time {
	if h.url != "" && h.url != url {
		return time.Now()
	}
	return h.moved
}

// next is the pin after the next turn has gone to chosen.
func (h *chatHome) next(chosen *domain.Endpoint) pin {
	to := pin{url: chosen.URLString, availability: chosen.Availability, moved: h.movedTo(chosen.URLString), left: h.left, prompt: h.prompt, failed: h.pin.failed}
	if to.left == nil && h.url != "" && h.url != to.url && h.pin.availability.BrieflyOut() {
		to.left = &leftPin{at: time.Now(), pin: h.pin}
	}
	return to
}

// homeOf finds the conversation of a request by its pin. When there is none, as after a
// restart, or its endpoint has dropped the conversation since, the endpoints' own lists of
// what they keep decide.
func (s *StickySessionWrapper) homeOf(ctx context.Context, affinity domain.StickyAffinity, endpoints []*domain.Endpoint) chatHome {
	home := chatHome{source: affinity.Source}
	if affinity.Key == "" {
		return chatHome{}
	}
	if item := s.findPin(affinity); item != nil {
		pinned := item.Value()
		if left := pinned.left; left != nil {
			back, wait := s.backAt(ctx, left, affinity, endpoints)
			home.decided = !wait
			if back {
				pinned = left.pin
			} else if wait {
				home.left = left
			}
		}
		keepModel(ctx, pinned.model)
		if !hasDropped(pinned, affinity, endpoints) {
			home.url, home.model, home.moved, home.length = pinned.url, pinned.model, pinned.moved, pinned.length
			home.prompt = pinned.prompt
			home.pin, home.pin.left = pinned, nil
			if item.Key() == affinity.Also {
				home.source = affinity.AlsoSource
			}
			// A session ID may be that of a title or a subagent too. It only finds what the
			// history does not if that is looked at first, and then moves nobody else.
			home.alone = affinity.Source == StickySourceConversation && (item.Key() != affinity.Also || !affinity.AlsoFirst)
			return home
		}
	}
	if len(affinity.Tags) == 0 {
		return home
	}
	kept, filed := findKept(ctx, affinity, endpoints)
	home.filed = filed
	if kept.endpoint != nil {
		home.url, home.model, home.restored = kept.endpoint.URLString, kept.model, true
		home.pin = pin{url: home.url, model: home.model, availability: kept.endpoint.Availability}
		keepModel(ctx, kept.model)
	}
	return home
}

// pinFor is homeOf for the request in ctx.
func (s *StickySessionWrapper) pinFor(ctx context.Context, endpoints []*domain.Endpoint) chatHome {
	return s.homeOf(ctx, constants.GetStickyAffinity(ctx), endpoints)
}

// hasDropped reports whether the pinned endpoint is certain to have nothing left of the
// conversation, which makes any other as good.
func hasDropped(pinned pin, affinity domain.StickyAffinity, endpoints []*domain.Endpoint) bool {
	if pinned.ended == nil || len(affinity.Tags) == 0 {
		return false
	}
	ended := pinned.ended.at.Load()
	if ended == 0 {
		return false
	}
	i := slices.IndexFunc(endpoints, func(e *domain.Endpoint) bool { return e.URLString == pinned.url })
	if i < 0 {
		return false
	}
	tags := slices.Concat(pinned.tags, tagsOf(lookupKeys(affinity)...))
	return endpoints[i].Availability.HasDropped(tags, time.Unix(0, ended))
}

func lookupKeys(affinity domain.StickyAffinity) []string {
	if affinity.Lookup == nil {
		return []string{affinity.Key}
	}
	return affinity.Lookup
}

func tagsOf(keys ...string) []string {
	tags := make([]string, 0, len(keys))
	for _, key := range keys {
		if key != "" {
			tags = append(tags, domain.ChatTag(key))
		}
	}
	return tags
}

// SeeksChat reports whether the request goes on with a conversation that is neither pinned nor
// on any of the lists that the endpoints have given, so that one more list may change where it
// belongs.
func (s *StickySessionWrapper) SeeksChat(ctx context.Context, endpoints []*domain.Endpoint) bool {
	affinity := constants.GetStickyAffinity(ctx)
	// Only earlier turns give keys to look up, see conversationAffinity.
	if len(affinity.Lookup) == 0 || len(affinity.Tags) == 0 || slices.ContainsFunc(lookupKeys(affinity), s.store.Has) {
		return false
	}
	// The deepest two are the last turn itself and the one before it. Others may also be those of
	// a conversation that only began in the same way.
	for _, tag := range tagsOf(affinity.Lookup[:min(2, len(affinity.Lookup))]...) {
		for _, endpoint := range endpoints {
			if _, ok := endpoint.Availability.Chat(tag); ok {
				return false
			}
		}
	}
	return true
}

type keptBy struct {
	endpoint *domain.Endpoint
	model    string // as the request may ask for it
	chat     domain.KeptChat
}

// findKept returns the endpoint that has most of the request's conversation in memory, and
// one that has it in a file.
func findKept(ctx context.Context, affinity domain.StickyAffinity, endpoints []*domain.Endpoint) (best keptBy, filed string) {
	keeping := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint.Status.IsRoutable() && endpoint.Availability.KeepsChats() {
			keeping = append(keeping, endpoint)
		}
	}
	if len(keeping) == 0 {
		return best, ""
	}
	// The most specific key comes first, so a later one never has more of the conversation.
	for _, key := range lookupKeys(affinity) {
		tag := domain.ChatTag(key)
		for _, endpoint := range keeping {
			chat, ok := endpoint.Availability.Chat(tag)
			if !ok {
				continue
			}
			model, usable := askableModel(ctx, endpoint, chat.Model)
			if !usable {
				continue
			}
			if chat.Where == domain.ChatOnFile {
				if filed == "" {
					filed = endpoint.URLString
				}
				continue
			}
			if best.endpoint == nil || chat.Usable() > best.chat.Usable() ||
				(chat.Usable() == best.chat.Usable() && chat.LastUsed.After(best.chat.LastUsed)) {
				best = keptBy{endpoint: endpoint, model: model, chat: chat}
			}
		}
		if best.endpoint != nil {
			break
		}
	}
	return best, filed
}

// askableModel returns the name by which the request may ask endpoint for model.
func askableModel(ctx context.Context, endpoint *domain.Endpoint, model string) (name string, ok bool) {
	candidates := modelCandidates(ctx, endpoint)
	i := slices.IndexFunc(candidates, func(name string) bool { return endpoint.Availability.SameModel(name, model) })
	if i < 0 {
		return "", false
	}
	return candidates[i], true
}

// recentChat is for how long after its last use a kept conversation is likely to go on.
const recentChat = time.Hour

// fewestLost keeps those endpoints on which a load pushes the least of recently used
// conversations out of memory, or all if one of them does not say.
func fewestLost(endpoints []*domain.Endpoint) []*domain.Endpoint {
	if len(endpoints) < 2 {
		return endpoints
	}
	var picked []*domain.Endpoint
	var least int64
	for _, endpoint := range endpoints {
		lost, known := endpoint.Availability.ChatTokens(recentChat)
		if !known {
			return endpoints
		}
		if len(picked) == 0 || lost < least {
			picked, least = picked[:0], lost
		}
		if lost == least {
			picked = append(picked, endpoint)
		}
	}
	return picked
}
