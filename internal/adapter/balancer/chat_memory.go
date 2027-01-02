package balancer

import (
	"context"

	"github.com/jellydator/ttlcache/v3"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// PromptOf returns what the conversation of the request in ctx said the last time, for model.
// It is the pin that says where the conversation is, so a conversation that sticky sessions
// no longer know is one whose length is unknown here too.
func (s *StickySessionWrapper) PromptOf(ctx context.Context, model string) (domain.ChatPrompt, bool) {
	if model == "" {
		return domain.ChatPrompt{}, false
	}
	item := s.findPin(constants.GetStickyAffinity(ctx))
	if item == nil {
		return domain.ChatPrompt{}, false
	}
	prompt := item.Value().prompt
	// A number that another model or another client earned says nothing about this request.
	switch {
	case prompt.Model != model, prompt.Client != chatClient(ctx), prompt.Tokens <= 0, prompt.Bytes <= 0:
		return domain.ChatPrompt{}, false
	}
	return prompt, true
}

// NotePrompt remembers what the answer in the request's progress said of its own prompt. Only
// a conversation that is already pinned is written to: a pin that has gone says nothing of
// where the conversation is any more, and the number would then outlive it.
func (s *StickySessionWrapper) NotePrompt(ctx context.Context, prompt domain.ChatPrompt) {
	affinity := constants.GetStickyAffinity(ctx)
	if prompt.Tokens <= 0 || prompt.Bytes <= 0 {
		return
	}
	prompt.Client = chatClient(ctx)
	for _, key := range []string{affinity.Key, affinity.Also} {
		if key == "" {
			continue
		}
		s.changePrompt(key, func(to *pin) { to.prompt = prompt })
	}
}

// Pinned says whether sticky sessions keep the conversation of the request in ctx, so that a
// number noted for it will be found by its next turn.
func (s *StickySessionWrapper) Pinned(ctx context.Context) bool {
	affinity := constants.GetStickyAffinity(ctx)
	// Has and not Get: asking about a conversation is no reason to stretch its lifetime.
	for _, key := range append([]string{affinity.Key, affinity.Also}, affinity.Lookup...) {
		if key != "" && s.store.Has(key) {
			return true
		}
	}
	return false
}

// ForgetPrompt drops what is remembered of the conversation, as after a host said that the
// request was too long for it. The pin stays: only its number is not to be trusted.
func (s *StickySessionWrapper) ForgetPrompt(ctx context.Context) {
	affinity := constants.GetStickyAffinity(ctx)
	for _, key := range []string{affinity.Key, affinity.Also} {
		if key == "" {
			continue
		}
		s.changePrompt(key, func(to *pin) { to.prompt = domain.ChatPrompt{} })
	}
}

// changePrompt changes what a pin remembers, but only while the pin is still the one that was
// read. Another turn of the same conversation may have been answered elsewhere in between, by
// its own repin or by settling, and writing the older value back would undo that and reset the
// TTL it had just set.
func (s *StickySessionWrapper) changePrompt(key string, change func(to *pin)) {
	item := s.store.Get(key)
	if item == nil {
		return
	}
	was := item.Value()
	to := was
	change(&to)
	if now := s.store.Get(key); now == nil || !now.Value().stillAt(was) {
		return
	}
	s.store.Set(key, to, ttlcache.DefaultTTL)
}

// chatClient is who the request came from, empty when nobody is named.
func chatClient(ctx context.Context) string {
	if client := domain.ClientFrom(ctx); client != nil {
		return client.Name
	}
	return ""
}

// PromptOf, NotePrompt and ForgetPrompt pass on to the sticky sessions, which keep the pins
// that these numbers belong to. Without them there is nothing to remember.
func (a *Admission) PromptOf(ctx context.Context, model string) (domain.ChatPrompt, bool) {
	if a.sticky == nil {
		return domain.ChatPrompt{}, false
	}
	return a.sticky.PromptOf(ctx, model)
}

func (a *Admission) NotePrompt(ctx context.Context, prompt domain.ChatPrompt) {
	if a.sticky != nil {
		a.sticky.NotePrompt(ctx, prompt)
	}
}

func (a *Admission) Pinned(ctx context.Context) bool {
	return a.sticky != nil && a.sticky.Pinned(ctx)
}

func (a *Admission) ForgetPrompt(ctx context.Context) {
	if a.sticky != nil {
		a.sticky.ForgetPrompt(ctx)
	}
}
