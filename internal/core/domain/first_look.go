package domain

import (
	"strings"
	"sync/atomic"
	"time"
)

// firstLook is about an endpoint that is new, since Olla has just started or because it was added
// while Olla runs. Until it has been asked for its models once, a model that nothing else has
// may be there.
type firstLook struct {
	names map[string]struct{} // in lower case; nil if it may have any
	done  atomic.Int64        // Unix nanoseconds; 0 until then
}

// AwaitFirstLook notes that nobody has asked the endpoint for its models yet.
func (a *Availability) AwaitFirstLook() { a.look.Store(&firstLook{}) }

// ExpectModels says which models the endpoint most likely has, since the one before it at the
// same address had them. It counts only before the first look.
func (a *Availability) ExpectModels(names []string) {
	expected := make(map[string]struct{}, len(names))
	for _, name := range names {
		expected[strings.ToLower(name)] = struct{}{}
	}
	a.look.Store(&firstLook{names: expected})
}

// FirstLookDone notes that the endpoint has been asked, whatever came of it.
func (a *Availability) FirstLookDone() {
	if a == nil {
		return
	}
	if look := a.look.Load(); look != nil {
		look.done.CompareAndSwap(0, time.Now().UnixNano())
	}
}

// FirstLookPending reports whether nobody has asked the endpoint yet.
func (a *Availability) FirstLookPending() bool {
	if a == nil {
		return false
	}
	look := a.look.Load()
	return look != nil && look.done.Load() == 0
}

// MayStillHave reports whether one of the models may have been on the endpoint without anybody
// here knowing, at some time since then.
func (a *Availability) MayStillHave(models []string, then time.Time) bool {
	if a == nil {
		return false
	}
	look := a.look.Load()
	if look == nil {
		return false
	}
	if done := look.done.Load(); done != 0 && done < then.UnixNano() {
		return false
	}
	if look.names == nil {
		return true
	}
	for _, model := range models {
		if _, ok := look.names[strings.ToLower(model)]; ok {
			return true
		}
	}
	return false
}
