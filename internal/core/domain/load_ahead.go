package domain

import "context"

// LoadAhead is where the endpoint selector says, while it finds a place for a request, that an
// empty endpoint should load a model for the requests to come. Whoever put it into the context
// then sends something small there, so that no client has to wait for the load.
type LoadAhead struct {
	Endpoint *Endpoint // nil if there is nothing to load
	// Done has to be called when the endpoint has answered. failed is set when there will be no
	// load, and not when the endpoint turned the request away in order to load.
	Done  func(failed bool)
	Model string
}

type loadAheadKey struct{}

// WithLoadAhead lets the selector ask for a load.
func WithLoadAhead(ctx context.Context, ahead *LoadAhead) context.Context {
	return context.WithValue(ctx, loadAheadKey{}, ahead)
}

// LoadAheadFrom returns nil if the request is none that a load could be made with.
func LoadAheadFrom(ctx context.Context) *LoadAhead {
	ahead, _ := ctx.Value(loadAheadKey{}).(*LoadAhead)
	return ahead
}
