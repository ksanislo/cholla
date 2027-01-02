package domain

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"
)

const (
	// LoadedModelsLlamaSwap is llama-swap's GET /running.
	LoadedModelsLlamaSwap = "llama-swap"
	// LoadedModelsSaguaro is Saguaro's GET /health.
	LoadedModelsSaguaro = "saguaro"
)

const (
	StatusStringHealthy     = "healthy"
	StatusStringBusy        = "busy"
	StatusStringOffline     = "offline"
	StatusStringWarming     = "warming"
	StatusStringUnhealthy   = "unhealthy"
	StatusStringUnknown     = "unknown"
	StatusStringConfigError = "config_error"
	StatusStringRateLimited = "rate_limited"
)

type Endpoint struct {
	LastChecked   time.Time
	NextCheckTime time.Time
	// RateLimitedUntil is set when a health probe receives 429. The scheduler skips
	// probing this endpoint until the time passes. Never serialised.
	RateLimitedUntil time.Time `json:"-"`
	URL              *url.URL
	HealthCheckURL   *url.URL
	ModelUrl         *url.URL
	ModelFilter      *FilterConfig
	// Availability says whether the endpoint may be given new requests at this moment.
	Availability *Availability `json:"-"`
	// Headers holds verbatim outbound headers copied from endpoint config at load time.
	Headers map[string]string `json:"-"`
	// ReturnToPriority says whether conversations here go back to an endpoint with a higher
	// priority, or is nil for the setting of sticky_sessions.
	ReturnToPriority *bool
	Name             string
	// Pauses is what hold_files, only_when_loaded and idle_unload say, which Availability
	// does not tell. It only shows whether they have changed.
	Pauses                string `json:"-"`
	Type                  string `json:"type,omitempty"`
	Status                EndpointStatus
	URLString             string
	HealthCheckPathString string
	HealthCheckURLString  string
	ModelURLString        string
	// LoadedModelsURLString reports which models are in memory; empty if the backend
	// cannot say.
	LoadedModelsURLString string
	// LoadedModelsFormat is how to read the answer from LoadedModelsURLString.
	LoadedModelsFormat string
	// SlotsURLString lists what the backend is running, whoever sent it; empty if it
	// does not say.
	SlotsURLString string
	// AuthHeaderName is the resolved header name for outbound auth (e.g. "Authorization", "X-Api-Key").
	// Precomputed at load time so the hot path pays no allocation cost.
	// Never serialised: exposing the header name through status endpoints would reveal the
	// auth scheme in use, making credential-guessing attacks cheaper.
	AuthHeaderName string `json:"-"`
	// AuthHeaderValue is the fully composed header value (e.g. "Bearer tok", "Basic base64(...)").
	// Never serialised; leaking credentials through logs or status endpoints would be a security issue.
	AuthHeaderValue string `json:"-"`
	// LoadClass says when this endpoint gets new chats by its class rather than by those two
	// numbers. The normal one, which is what an endpoint that says nothing has, shares the
	// work as it always has.
	LoadClass LoadClass
	// Since is the generation in which the endpoint was added, see Client.Generation.
	Since               uint64 `json:"-"`
	LastLatency         time.Duration
	CheckInterval       time.Duration
	CheckTimeout        time.Duration
	Priority            int
	ConsecutiveFailures int
	BackoffMultiplier   int
	// OfflineAfter is how many health checks in a row must fail before a routable
	// endpoint counts as offline.
	OfflineAfter int
	// MaxActive is the in-flight request count at which the priority balancer
	// prefers another endpoint. 0 inherits proxy.priority_busy_threshold.
	MaxActive int
	// MaxOtherVRAM is how many bytes of a card other programs may hold before the endpoint is
	// paused, 0 for any number.
	MaxOtherVRAM int64
	// ReservedSlots of those are only for requests that are not of low rank.
	ReservedSlots int
	// JoinAtPercent is how full the endpoints with a higher priority must be before this one
	// gets new conversations and shares the load with them. 0 waits until they are full.
	JoinAtPercent int
	// ContextSize is the operator's limit on a request's tokens here; 0 is none.
	ContextSize int64
	// Peer marks another Olla, which stands for all the hosts behind it.
	Peer bool
	// ModelSlots reads the slots of each model behind a llama-swap.
	ModelSlots bool
	// ForwardClientKey replaces AuthHeaderValue with the client's own key on proxied
	// requests, so the backend can tell clients apart.
	ForwardClientKey bool `json:"-"`
	PreservePath     bool
}

// IsSaguaro reports whether requests to the endpoint reach a Saguaro, directly or through a
// server such as llama-swap that passes them on as they are.
func (e *Endpoint) IsSaguaro() bool {
	return !e.Peer && (e.Type == ProfileSaguaro || e.LoadedModelsFormat == LoadedModelsSaguaro)
}

func (e *Endpoint) GetURLString() string {
	return e.URLString
}

// ReportsLoaded reports whether the endpoint can be asked what it has loaded. A slot list
// alone will do, since a server that has one runs a single model.
func (e *Endpoint) ReportsLoaded() bool {
	return e.LoadedModelsURLString != "" || e.SlotsURLString != ""
}

func (e *Endpoint) GetHealthCheckURLString() string {
	return e.HealthCheckURLString
}

// ReliableContext is how long a request for model may surely be here, in tokens, or 0 if
// nobody says. The operator's own number stands in for a backend that does not know, and for a
// peer's host that does not.
func (e *Endpoint) ReliableContext(model string) int64 {
	reported, proven := e.Availability.ContextOf(model), e.Availability.ContextProven(model)
	if e.Peer {
		said := e.Availability.promisedContext(model)
		if said.Open && e.ContextSize > 0 {
			return e.ContextSize
		}
		reported, proven = said.Tokens, true
	}
	switch {
	case reported == 0:
		return e.ContextSize
	case e.ContextSize > 0:
		return min(reported, e.ContextSize)
	case !proven:
		return 0
	}
	return reported
}

type EndpointStatus string

const (
	StatusHealthy   EndpointStatus = StatusStringHealthy
	StatusBusy      EndpointStatus = StatusStringBusy
	StatusOffline   EndpointStatus = StatusStringOffline
	StatusWarming   EndpointStatus = StatusStringWarming
	StatusUnhealthy EndpointStatus = StatusStringUnhealthy
	StatusUnknown   EndpointStatus = StatusStringUnknown
	// StatusConfigError indicates the endpoint is reachable but the credentials
	// or headers are wrong. The operator must fix config; retrying achieves nothing.
	StatusConfigError EndpointStatus = StatusStringConfigError
	// StatusRateLimited indicates the endpoint returned 429. The scheduler should
	// honour the Retry-After delay before probing again.
	StatusRateLimited EndpointStatus = StatusStringRateLimited
)

func (s EndpointStatus) IsRoutable() bool {
	switch s {
	case StatusHealthy, StatusBusy, StatusWarming:
		return true
	default:
		return false
	}
}

func (s EndpointStatus) GetTrafficWeight() float64 {
	switch s {
	case StatusHealthy:
		return 1.0
	case StatusBusy:
		return 0.3
	case StatusWarming:
		return 0.1
	default:
		return 0.0
	}
}

func (s EndpointStatus) String() string {
	return string(s)
}

// ErrOutdatedCheck is what UpdateEndpoint returns when something newer is known than the state
// it was given, which it then leaves out.
var ErrOutdatedCheck = errors.New("a newer check of the endpoint is known")

type EndpointNotFoundError struct {
	URL string
}

func (e *EndpointNotFoundError) Error() string {
	return fmt.Sprintf("endpoint not found: %s", e.URL)
}

type EndpointRepository interface {
	GetAll(ctx context.Context) ([]*Endpoint, error)
	GetRoutable(ctx context.Context) ([]*Endpoint, error)
	GetHealthy(ctx context.Context) ([]*Endpoint, error)
	// UpdateEndpoint returns ErrOutdatedCheck if it did not take the state.
	UpdateEndpoint(ctx context.Context, endpoint *Endpoint) error
	Exists(ctx context.Context, endpointURL *url.URL) bool
}

type EndpointSelector interface {
	Select(ctx context.Context, endpoints []*Endpoint) (*Endpoint, error)
	Name() string
	IncrementConnections(endpoint *Endpoint)
	DecrementConnections(endpoint *Endpoint)
}

// FailureNotifier is implemented by selectors that track which hosts failed a chat,
// so the next turn can avoid them. The sticky session wrapper implements this.
type FailureNotifier interface {
	NoteFailure(ctx context.Context, endpoint *Endpoint)
}
