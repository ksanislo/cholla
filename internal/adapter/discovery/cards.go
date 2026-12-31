package discovery

import (
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	pausedForCards = "cards in use by another program"

	// cardsSettle is how long the memory of the cards must be on the other side of the limit
	// before that counts, so that a program which only comes and goes changes nothing.
	cardsSettle = 10 * time.Second

	// cardsUnknown is how long a pause outlasts the last word about the cards. A host that has
	// stopped saying, as after a change of its version, would otherwise stay paused for good.
	cardsUnknown = time.Minute
)

// cardUse is whether other programs hold too much of an endpoint's cards.
type cardUse struct {
	// crossed is since when the reports have said the opposite of taken, zero if they agree.
	crossed time.Time
	// silent is since when nothing has been said about the cards, zero if the last report did.
	silent time.Time
	taken  bool
}

// cardsTaken reports whether endpoint is to be paused for what others hold of its cards. No
// answer about that leaves it as it was for a while.
func (p *LoadedModelsPoller) cardsTaken(endpoint *domain.Endpoint, hardware *domain.Hardware, now time.Time) bool {
	if endpoint.MaxOtherVRAM <= 0 {
		return false
	}
	var use cardUse
	if last, ok := p.cards.Load(endpoint.URLString); ok {
		use, _ = last.(cardUse)
	}
	known := func(card domain.Card) bool { return card.Other != nil }
	if hardware == nil || !slices.ContainsFunc(hardware.Cards, known) {
		if use.silent.IsZero() {
			use.silent = now
		}
		if now.Sub(use.silent) >= cardsUnknown {
			use = cardUse{silent: use.silent}
		}
		p.cards.Store(endpoint.URLString, use)
		return use.taken
	}
	use.silent = time.Time{}
	over := slices.ContainsFunc(hardware.Cards, func(card domain.Card) bool { return known(card) && *card.Other > endpoint.MaxOtherVRAM })
	switch {
	case over == use.taken:
		use.crossed = time.Time{}
	case use.crossed.IsZero():
		use.crossed = now
	case now.Sub(use.crossed) >= cardsSettle:
		use = cardUse{taken: over}
	}
	p.cards.Store(endpoint.URLString, use)
	return use.taken
}
