package domain

import "context"

// Client is an authenticated user of Olla. A nil Client means client keys are not
// configured, and may use everything.
type Client struct {
	// Keychain holds the credential to present to each endpoint, by endpoint name.
	Keychain map[string]ClientCredential `json:"-"`
	Name     string
}

// ClientCredential is what a client's requests carry to one endpoint.
type ClientCredential struct {
	// Key is the client's own key for the endpoint.
	Key string `json:"-"`
	// Shared uses the endpoint's own credential instead of Key.
	Shared bool
}

// Allows reports whether the client may use endpoint. One missing from the keychain is
// refused, so a new endpoint is never opened to existing clients by accident.
func (c *Client) Allows(endpoint *Endpoint) bool {
	if c == nil {
		return true
	}
	_, ok := c.Keychain[endpoint.Name]
	return ok
}

type clientContextKey struct{}

// WithClient records which client a request came from.
func WithClient(ctx context.Context, client *Client) context.Context {
	return context.WithValue(ctx, clientContextKey{}, client)
}

// ClientFrom returns the request's client, or nil when client keys are not configured.
func ClientFrom(ctx context.Context) *Client {
	client, _ := ctx.Value(clientContextKey{}).(*Client)
	return client
}
