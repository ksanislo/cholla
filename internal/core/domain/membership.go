package domain

import (
	"context"
	"sync/atomic"
)

// The clients and endpoints can change while requests run. Every set of them has a
// generation, counted from 0 at the start. A request keeps the Client object of the set it
// came in with, and that one leads to the present state through its account.

// ClientAccount is what all Client objects of one name share, from one set to the next.
type ClientAccount struct {
	current atomic.Pointer[Client]
	revoked atomic.Bool
}

// NewClientAccount makes the account of a client that was not there before.
func NewClientAccount(client *Client) *ClientAccount {
	account := &ClientAccount{}
	account.Update(client)
	return account
}

// Update makes client the present state of the account.
func (a *ClientAccount) Update(client *Client) {
	client.account = a
	a.current.Store(client)
}

// Revoke ends the account for good. A client of the same name that is added later gets a new
// one, so that requests of the old one stay refused.
func (a *ClientAccount) Revoke() { a.revoked.Store(true) }

// Account returns what c shares with its earlier and later versions, nil if it has none.
func (c *Client) Account() *ClientAccount {
	if c == nil {
		return nil
	}
	return c.account
}

// Current returns the client as it is configured now, and false if it has been removed. A nil
// Client stays nil: without client keys there is nothing to remove.
func (c *Client) Current() (*Client, bool) {
	if c == nil || c.account == nil {
		return c, true
	}
	if c.account.revoked.Load() {
		return c, false
	}
	return c.account.current.Load(), true
}

// Removed reports whether the client has been taken out of the configuration.
func (c *Client) Removed() bool {
	_, valid := c.Current()
	return !valid
}

// Credential returns what the client's requests carry to endpoint now. ok is false if they
// must not go there, because of a change since they came in too.
func (c *Client) Credential(endpoint *Endpoint) (credential ClientCredential, ok bool) {
	current, valid := c.Current()
	if !valid || current == nil || endpoint.Since > c.Generation {
		// The endpoint may be another machine under the name of an earlier one, which c had
		// the key for.
		return credential, false
	}
	credential, ok = current.Keychain[endpoint.Name]
	// Asked last: an endpoint is marked before the keychains change. So if this is a newer
	// keychain with the key for another machine of that name, the mark is there.
	if !ok || endpoint.Availability.Removed() {
		return ClientCredential{}, false
	}
	return credential, true
}

type generationContextKey struct{}

// WithGeneration records which set of clients and endpoints was in force when a request
// without a client was let in.
func WithGeneration(ctx context.Context, generation uint64) context.Context {
	return context.WithValue(ctx, generationContextKey{}, generation)
}

// MayUse reports whether the request in ctx may go to endpoint. Without client keys it may go
// to every one that was there when it came in: one that was added later may have come
// together with the keys. A request that names its hosts may use no other.
//
// This is the one place that decides it. Every list of endpoints made for a request goes
// through here, and so does the last look before something is sent.
func MayUse(ctx context.Context, endpoint *Endpoint) bool {
	if !isNamed(ctx, endpoint) {
		return false
	}
	if client := ClientFrom(ctx); client != nil {
		return client.Allows(endpoint)
	}
	generation, known := ctx.Value(generationContextKey{}).(uint64)
	return (!known || endpoint.Since <= generation) && !endpoint.Availability.Removed()
}

// Remove marks an endpoint that is no longer configured. It cannot come back: one that is
// configured again starts anew.
func (a *Availability) Remove() {
	if a == nil {
		return
	}
	a.removed.Store(true)
	a.SetOut(true)
	// Its chats have nothing left to go back to, whatever the health checks said last.
	a.outage.lose()
}

// Removed reports whether the endpoint is no longer configured.
func (a *Availability) Removed() bool { return a != nil && a.removed.Load() }
