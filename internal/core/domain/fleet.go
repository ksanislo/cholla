package domain

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const (
	// FleetReportVersion changes when a reader of the old format would misread the new
	// one. Added fields do not change it.
	FleetReportVersion = 1

	// FleetNoLimit is a slot count on hosts that have no limit.
	FleetNoLimit = -1

	// FleetWait is how long an Olla asks a peer to wait for something new to report. It is
	// well below the time after which proxies in between give up.
	FleetWait = 20 * time.Second

	// FleetPath is where an Olla reports what its own hosts can do.
	FleetPath = "/olla/fleet"

	// FleetRecall is the query parameter of a POST to FleetPath that asks for a waiting request
	// back. It holds the PeerWait.ID.
	FleetRecall = "recall"
)

// What a name in a FleetReport is.
const (
	FleetKindModel   = "model"
	FleetKindAlias   = "alias"
	FleetKindQuality = "quality"
)

// The steps a request can land on, from cheapest to most costly.
const (
	FleetStepLoaded   = "loaded"    // a free slot where the model is loaded
	FleetStepEmpty    = "empty"     // a load that is not known to evict anything
	FleetStepOverflow = "overflow"  // a loaded model, slightly over its host's limit
	FleetStepIdleSwap = "idle_swap" // a load that evicts an idle model
	FleetStepShared   = "shared"    // a loaded model, well over its host's limit
	FleetStepBusySwap = "busy_swap" // a load that evicts a model in use
	FleetStepFull     = "full"      // nothing has a slot and nothing has the model
)

// FleetReport is what an Olla tells another about its own hosts. It is also a valid
// OpenAI model list, so one URL serves model discovery, health checks and routing.
type FleetReport struct {
	Object string `json:"object"`
	// Revision names what the report says. It is another one after every change, and after a
	// restart. Peers that cannot wait for changes leave it out.
	Revision string `json:"revision,omitempty"`
	// Cholla is the version of the program that reports. Older ones leave it out.
	Cholla string `json:"cholla_version,omitempty"`
	// HostsRevision names what is known of the hosts. It is empty if the caller may not see them.
	HostsRevision HostsRevision `json:"hosts_revision,omitempty"`
	// Models has one entry for each name a request may use.
	Models []FleetModel `json:"data"`
	// Hosts describes the hosts behind the reporting Olla, for a client that may see them and
	// asks for it. It is absent when the caller has that already, which HostsRevision tells.
	Hosts FleetHosts `json:"hosts,omitzero"`
	// HostNames lists all hosts for a reader that routes by host, since Hosts has only those then
	// that have changed. Abilities is what such a reader may count on here.
	HostNames []string `json:"host_names,omitzero"`
	Abilities []string `json:"abilities,omitempty"`
	Version   int      `json:"version"`
	// HeldMs is how long the request had been waiting when the report was written.
	HeldMs int64 `json:"held_ms,omitempty"`
	// Free is the free slots over all hosts, or FleetNoLimit.
	Free int `json:"free"`
	// Patience is for the reader of the report: how long an answer from this peer may take
	// before something in between gives up, 0 if that is not known.
	Patience time.Duration `json:"-"`
	// Changing is set while the program there is being replaced, so that nobody replaces this
	// one at the same time. Older ones leave it out.
	Changing  bool `json:"changing,omitempty"`
	Available bool `json:"available"`
	// Waits is whether requests may wait here when the caller asks for it with a PeerWait.
	Waits bool `json:"waits,omitempty"`
	// Recalls is whether a request that waits here can be asked back, with FleetRecall.
	Recalls bool `json:"recalls,omitempty"`
}

// FleetRecalled answers a FleetRecall. If GivenBack is true, the request that waited gets a
// refusal that says so, and nothing has been started for it.
type FleetRecalled struct {
	// GivenBack is absent when something else answered.
	GivenBack *bool `json:"given_back"`
}

// FleetModel is how soon a request for one name could be served.
type FleetModel struct {
	// Loaded is absent when no host with the model says what it has loaded.
	Loaded  *bool  `json:"loaded,omitempty"`
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
	Kind    string `json:"kind"`
	Step    string `json:"step"`
	// Overtake is how many requests of each rank, 0 to 9, a full host would take by letting
	// less important ones wait. It is absent when none would.
	Overtake []int      `json:"overtake,omitempty"`
	Slots    FleetSlots `json:"slots"`
	// Free is the slots at Step, or FleetNoLimit.
	Free int `json:"free"`
	// Places is how many requests can run at once, free or not, on the hosts that have the
	// model loaded, or on all that could load it if none has. It is FleetNoLimit without a
	// limit, and absent in the reports of older versions.
	Places int `json:"places,omitempty"`
	// Context is how long a request may surely be on the host that takes the longest, in
	// tokens, held ones included. It is absent if none says, and in reports of older versions.
	Context int64 `json:"context,omitempty"`
	// ContextOpen is set if a host with it does not say how long a request may be there.
	ContextOpen bool `json:"context_open,omitempty"`
}

// FleetSlots counts the requests each step can take. FleetStepShared has no bound and
// FleetStepFull no slots, so neither is listed.
type FleetSlots struct {
	Loaded   int `json:"loaded"`
	Empty    int `json:"empty"`
	Overflow int `json:"overflow"`
	IdleSwap int `json:"idle_swap"`
	BusySwap int `json:"busy_swap"`
}

type viaOllaContextKey struct{}

// WithViaOlla marks a request that another Olla forwarded. It must not be sent to a peer:
// the peer may be where it came from.
func WithViaOlla(ctx context.Context) context.Context {
	return context.WithValue(ctx, viaOllaContextKey{}, true)
}

// IsViaOlla reports whether another Olla forwarded the request.
func IsViaOlla(ctx context.Context) bool {
	via, _ := ctx.Value(viaOllaContextKey{}).(bool)
	return via
}

// ForwardedByOlla recognises the headers Olla adds to what it forwards. A client that
// forges them only loses access to peers.
func ForwardedByOlla(h http.Header) bool {
	for _, value := range h.Values("X-Proxied-By") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "olla/") {
			return true
		}
	}
	for _, value := range h.Values("Via") {
		for hop := range strings.SplitSeq(value, ",") {
			// "1.1 olla/v1.2.3": the protocol, then who received it.
			if fields := strings.Fields(hop); len(fields) > 1 && strings.HasPrefix(strings.ToLower(fields[1]), "olla/") {
				return true
			}
		}
	}
	return false
}

// WithoutPeers returns the endpoints that are not another Olla.
func WithoutPeers(endpoints []*Endpoint) []*Endpoint {
	own := make([]*Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if !endpoint.Peer {
			own = append(own, endpoint)
		}
	}
	return own
}
