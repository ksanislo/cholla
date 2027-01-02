package domain

import (
	"context"
	"time"
)

// Client is an authenticated user of Olla. A nil Client means client keys are not
// configured, and may use everything.
type Client struct {
	account *ClientAccount
	// Keychain holds the credential to present to each endpoint, by endpoint name.
	Keychain map[string]ClientCredential `json:"-"`
	// MaxRank caps the rank the client's requests may claim; nil means no cap.
	MaxRank *int
	// SwapProtect is how long a model is kept after one of the client's chats used it; nil
	// means the general setting.
	SwapProtect *time.Duration
	Name        string
	// AnyModel is the task that stands in for a missing or unknown model name; empty means
	// that such requests are refused as usual.
	AnyModel string
	// MaxConcurrent limits the completions the client has running at once; 0 is no limit.
	MaxConcurrent int
	// Generation is that of the set of clients and endpoints this object belongs to.
	Generation uint64 `json:"-"`
	// LeaveFree is how many places the client is advised to leave to others.
	LeaveFree int
	// UsualMaxRank is set if nobody has written MaxRank for the client. A body that cannot be
	// checked for a claim is then no reason to refuse a request.
	UsualMaxRank bool
	// OrBetter lets better ranked models answer for the one that a request names.
	OrBetter bool
	// AllowAllPaths lifts the restriction to inference and model information.
	AllowAllPaths bool
	// ShowHosts lets the client read about its hosts in the fleet report, and name those that
	// a request is for.
	ShowHosts bool
	// Group are the limits that this client shares with the others of its name; nil when it
	// stands alone. Its own limits stay and count beside them.
	Group *LimitGroup
}

// LimitGroup is what several clients share: the limits over all of them together, so that a
// side with several keys does not get one limit for each.
type LimitGroup struct {
	// Name is what the config writes it under.
	Name string
	// MaxConcurrent limits the requests the group has running at once, over all endpoints;
	// 0 is no limit.
	MaxConcurrent int
	// Hosts limits the group on one endpoint, by endpoint name; 0 is no limit.
	Hosts map[string]int
}

// ClientCredential is what a client's requests carry to one endpoint.
type ClientCredential struct {
	// Key is the client's own key for the endpoint.
	Key string `json:"-"`
	// MaxConcurrent is the client's limit on this endpoint; 0 is no limit.
	MaxConcurrent int
	// Shared uses the endpoint's own credential instead of Key.
	Shared bool
}

// Allows reports whether the client may use endpoint. One missing from the keychain is
// refused, so a new endpoint is never opened to existing clients by accident. The keychain
// that counts is the present one.
func (c *Client) Allows(endpoint *Endpoint) bool {
	if c == nil {
		return true
	}
	_, ok := c.Credential(endpoint)
	return ok
}

// AllowedEndpoints returns the endpoints that the request may use, see MayUse.
func AllowedEndpoints(ctx context.Context, endpoints []*Endpoint) []*Endpoint {
	if ClientFrom(ctx) == nil && NamedHosts(ctx) == nil {
		return endpoints
	}
	allowed := make([]*Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if MayUse(ctx, endpoint) {
			allowed = append(allowed, endpoint)
		}
	}
	return allowed
}

type visibleEndpointsContextKey struct{}

// WithVisibleEndpoints limits which endpoints, by URL, may count as having a model.
func WithVisibleEndpoints(ctx context.Context, urls map[string]struct{}) context.Context {
	return context.WithValue(ctx, visibleEndpointsContextKey{}, urls)
}

// VisibleEndpointURLs drops the URLs that WithVisibleEndpoints does not list.
func VisibleEndpointURLs(ctx context.Context, urls []string) []string {
	visible, ok := ctx.Value(visibleEndpointsContextKey{}).(map[string]struct{})
	if !ok {
		return urls
	}
	kept := make([]string, 0, len(urls))
	for _, url := range urls {
		if _, ok := visible[url]; ok {
			kept = append(kept, url)
		}
	}
	return kept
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
