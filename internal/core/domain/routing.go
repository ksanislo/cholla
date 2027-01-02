package domain

import (
	"slices"

	"github.com/puzpuzpuz/xsync/v4"
)

const (
	InspectionMetaPathSupport = "path_support"
)

// RequestType identifies what kind of LLM request this is
type RequestType int

const (
	RequestTypeUnknown RequestType = iota
	RequestTypeChat
	RequestTypeCompletion
	RequestTypeEmbedding
	RequestTypeImage
)

type RequestProfile struct {
	InspectionMeta *xsync.Map[string, any]

	// Rich request metadata for intelligent routing
	ModelCapabilities    *ModelCapabilities    // What the request needs
	ResourceRequirements *ResourceRequirements // Resources needed
	RoutingDecision      *ModelRoutingDecision // Routing strategy decision
	Client               *Client               // Who sent the request; nil without client keys
	Path                 string
	ModelName            string
	SupportedBy          []string
	// ProviderScope is the endpoint types a provider route (/olla/<provider>/) is confined to,
	// empty on /olla/proxy/. SupportedBy alone can't express it: a path shared with another
	// provider (/v1/embeddings) lists both, but provider filtering has already dropped one.
	ProviderScope []string

	// NamedHosts are the only hosts that the request may go to, nil for any.
	NamedHosts []string

	RequestType     RequestType // Chat, completion, embedding, etc.
	EstimatedTokens int         // For capacity planning

	// ViaOlla marks a request another Olla forwarded, which must not go to a peer.
	ViaOlla bool

	RequiresFunctionCall bool
	RequiresVision       bool

	// FailClosedOnNoMatch marks a profile whose SupportedBy represents a hard
	// provider-type boundary rather than a soft compatibility hint. Set only by
	// createProviderProfile for a non-OpenAI provider-scoped route (e.g.
	// /olla/vllm/), never for the OpenAI-inclusive profile or the unscoped
	// /olla/proxy/ route's inspector-derived profile. When true,
	// filterEndpointsByProfile must return the empty set rather than widen to
	// all endpoints if nothing matches - crossing provider types during a
	// same-type outage (e.g. a vllm request silently served by an
	// openai-compatible backend) is a correctness bug, not graceful
	// degradation, and must produce the normal no-routable-endpoints 404/503.
	FailClosedOnNoMatch bool

	// QuietNoMatchFallback logs the widen-to-all fallback at Debug rather than Warn. Set for
	// translator routes, where a fleet with no chat-capable backend widens and is then refused
	// with a sampled 404: a Warn per request would flood the log ahead of it.
	QuietNoMatchFallback bool
}

func NewRequestProfile(path string) *RequestProfile {
	return &RequestProfile{
		Path:           path,
		SupportedBy:    make([]string, 0, 4),
		InspectionMeta: xsync.NewMap[string, any](),
	}
}

func (rp *RequestProfile) IsCompatibleWith(endpointType string) bool {
	if endpointType == ProfileAuto {
		return true
	}

	if len(rp.SupportedBy) == 0 {
		return true
	}

	for _, supported := range rp.SupportedBy {
		if supported == endpointType {
			return true
		}
		// "openai" is a user-facing alias for openai-compatible — endpoints configured
		// with type "openai" speak the same protocol and must be accepted here.
		// Ollama and LM Studio also expose the OpenAI-compatible API surface.
		if supported == ProfileOpenAICompatible && (endpointType == ProfileOllama || endpointType == ProfileLmStudio || endpointType == ProfileOpenAI) {
			return true
		}
	}

	return false
}

func (rp *RequestProfile) AddSupportedProfile(profileType string) {
	if profileType == "" {
		return
	}

	if slices.Contains(rp.SupportedBy, profileType) {
		return
	}

	rp.SupportedBy = append(rp.SupportedBy, profileType)
}

func (rp *RequestProfile) SetInspectionMeta(key string, value any) {
	rp.InspectionMeta.Store(key, value)
}

// MaxRank is the highest request rank; 0 is the lowest.
const MaxRank = 9

// RankBand groups request ranks that are routed the same way.
type RankBand string

const (
	RankBandLow    RankBand = "low"
	RankBandNormal RankBand = "normal"
	RankBandHigh   RankBand = "high"
)

// RequestRank is how important a client said its request is.
type RequestRank struct {
	Band RankBand
	// Headers and Fields are the names under which the config looks for a rank. A peer may
	// look under the same ones, so whatever they say must not contradict Rank.
	Headers []string
	Fields  []string
	Rank    int
	// Claimed is set when the request, its task or its client's limit says so. Otherwise Rank
	// is only the default here.
	Claimed bool
	// ByTask is set when the request's task decided it, whatever the request claims.
	ByTask bool
}

// MinSentRank is the lowest rank that a backend is told. One of 0 would only run there while
// nobody else does, and might never finish.
const MinSentRank = 1

// HighRank is what the word "high" stands for. From UrgentRank on somebody is waiting for the
// answer right now: 1 to 7 is normal work in the order of the numbers, and 0 is for idle time
// only. That is the contract with Saguaro (version 13), so neither side moves the line alone.
// An older backend, which pauses nobody for a number, is told that word from there on.
const (
	HighRank   = 9
	UrgentRank = 8
)

// MaxWaitedRank is as far as waiting raises a rank. Those above it are only given on purpose,
// so nobody who has waited for long stands before or among them.
const MaxWaitedRank = 6

// Sent is the rank as a backend is told it.
func (r RequestRank) Sent() int { return max(MinSentRank, r.Rank) }

// HostChoice names the host that a request went to although the order of the day said another,
// and what that cost. The handler reads it to name the choice in X-Olla-Routing-Reason.
type HostChoice struct {
	// Host is the name of the endpoint that answered.
	Host string
	// Reason says in one word why it was chosen.
	Reason string
}

// StickyOutcome carries the result of a sticky session selection back to the
// handler layer via context. The handler allocates it, passes it in context,
// and the proxy engine reads it to write response headers before WriteHeader.
// Defined here (not in adapter/balancer) so that adapter/proxy/core can read it
// without creating an import cycle.
type StickyOutcome struct {
	// Result is "hit", "miss", "repin", or "disabled".
	Result string
	// Source is which key source produced the affinity key.
	Source string
}

// StickyAffinity identifies the conversation a request belongs to.
type StickyAffinity struct {
	// Key is where the chosen backend is recorded. Empty means no affinity.
	Key string
	// Source is which key source produced the affinity.
	Source string
	// Also is a second key to record the backend under, for a conversation that can be
	// recognised in two ways. AlsoSource is the key source it came from.
	Also       string
	AlsoSource string
	// Tags are the names under which a backend may keep the conversation, those of Key and
	// Also. Empty when the key does not stand for one conversation.
	Tags []string
	// Lookup lists the keys an existing pin may be recorded under, most specific
	// first. Nil means Key itself. Only sources whose key changes every turn set it,
	// and an empty non-nil list then means a new conversation.
	Lookup []string
	// AlsoFirst is set when Also counts before the conversation's history. Whatever else
	// carries that key can then move the conversation.
	AlsoFirst bool
}
