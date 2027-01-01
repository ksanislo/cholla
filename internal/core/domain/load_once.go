package domain

import (
	"context"
	"sync/atomic"
)

// LoadOnce is for a request that only wants a host to load a model. Somebody else may take the
// host back at once, also one that this Olla never hears of. Such a request would then wait and
// have the model loaded again and again, where that of a client has somebody who needs the answer.
type LoadOnce struct {
	cancel context.CancelFunc
	model  atomic.Pointer[string] // the one it was sent for first
	sent   atomic.Int32
	gaveUp atomic.Bool
}

type loadOnceKey struct{}

// WithLoadOnce makes the request in ctx end when it would cause a second load. ctx has to be
// cancelled by the caller when the request is over.
func WithLoadOnce(ctx context.Context) (context.Context, *LoadOnce) {
	ctx, cancel := context.WithCancel(ctx)
	once := &LoadOnce{cancel: cancel}
	return context.WithValue(ctx, loadOnceKey{}, once), once
}

// End releases what belongs to the context.
func (o *LoadOnce) End() { o.cancel() }

// GaveUp reports whether the request was ended for that reason.
func (o *LoadOnce) GaveUp() bool { return o.gaveUp.Load() }

// MayLoad is asked each time before the request in ctx goes to endpoint for model. A host may turn
// it away while it loads, so it may come once more, unless the host has another model by then. It
// always reports true for the request of a client.
func MayLoad(ctx context.Context, endpoint *Endpoint, model string) bool {
	once, _ := ctx.Value(loadOnceKey{}).(*LoadOnce)
	if once == nil {
		return true
	}
	switch once.sent.Add(1) {
	case 1:
		once.model.Store(&model)
		return true
	case 2:
		if *once.model.Load() != model {
			break // what the host has now would do for a client, but there is none
		}
		if state := endpoint.Availability.Report(); state != nil && (len(state.Loaded) == 0 || endpoint.Availability.IsLoaded(model)) {
			return true
		}
	}
	once.gaveUp.Store(true)
	once.cancel()
	return false
}
