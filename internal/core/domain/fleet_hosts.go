package domain

import (
	"encoding/json"
	"slices"
	"time"
)

const (
	// MaxFleetHosts is how many hosts a fleet report describes.
	MaxFleetHosts = 64

	// MaxFleetHostModels is how many models it describes on each of them.
	MaxFleetHostModels = 200

	// peerHostsMaxAge is how long the last word about a peer's hosts counts. A peer without
	// news lets FleetWait pass before it answers.
	peerHostsMaxAge = FleetWait + 15*time.Second
)

// FleetAbilityHost is the FleetReport.Abilities entry of an Olla that takes requests for one of
// its hosts, or for the first of several that has a place.
const FleetAbilityHost = "host"

// FleetShare is what the reader of a report may use of one host. It is advice: whether a request
// may run is decided when it arrives.
type FleetShare struct {
	// Overtake is how many requests of each rank, 0 to 9, the host would take although it is
	// full. It is absent when none would.
	Overtake []int `json:"overtake,omitempty"`
	// Free is how many more requests of the reader could begin there now, and Places how many
	// it could have there at most. Both are FleetNoLimit without a limit, and count what the
	// reader's key is limited to.
	Free   int `json:"free"`
	Places int `json:"places"`
	// Queued counts requests that wait inside the host, whoever sent them.
	Queued int64 `json:"queued,omitempty"`
	// ContextTotal and ContextActive are the tokens that fit in the host's memory and those
	// that running requests take. They come with other news and make none by themselves.
	ContextTotal  int64 `json:"context_total,omitempty"`
	ContextActive int64 `json:"context_active,omitempty"`
}

// FleetHost is one of the hosts behind an Olla, as that one sees it. It never has an address,
// and nothing of what the operator there wrote about a hold.
type FleetHost struct {
	// Places is absent when nothing counts them there.
	Places *EndpointLoad `json:"places,omitempty"`
	// ForYou is only for a reader that routes by host, and absent when nothing counts places.
	ForYou *FleetShare `json:"for_you,omitempty"`
	// Details is absent when the reader has those of this Revision, or gets them later.
	Details *FleetHostDetails `json:"details,omitempty"`
	// Recent is what the host did over the last few minutes, as the gateway here knows it.
	// It is absent when nothing is known, and an older gateway reports none.
	Recent *RecentPerf `json:"recent,omitempty"`
	Name   string      `json:"name"`
	Type   string      `json:"type"`
	Status string      `json:"status"`
	// Paused is why the host takes no new requests, if it does not.
	Paused      string `json:"paused,omitempty"`
	ComingModel string `json:"coming_model,omitempty"`
	// Lists is what the host's list of models covers, as in the catalogue of models.
	Lists string `json:"lists,omitempty"`
	// State names all but Details, for a reader that routes by host.
	State string `json:"state,omitempty"`
	// Revision names what Details says.
	Revision string `json:"revision"`
	// LoadedModels is absent for a host that does not report them.
	LoadedModels []LoadedModelStatus `json:"loaded_models,omitzero"`
}

// FleetHostDetails is what changes seldom about a host, and is most of what there is to say.
type FleetHostDetails struct {
	Host   *HostStatus      `json:"host,omitempty"`
	Models []FleetHostModel `json:"models,omitempty"`
}

// FleetHostModel is a model that a host has.
type FleetHostModel struct {
	Family       string `json:"family,omitempty"`
	Params       string `json:"params,omitempty"`
	ActiveParams string `json:"active_params,omitempty"`
	// Aliases are other names that the host takes for it.
	Aliases []string `json:"aliases,omitempty"`
	InstalledModelStatus
	Size int64 `json:"size_bytes,omitempty"`
	// NotLoaded is set if the host lists what it could load and would have to load this one.
	NotLoaded bool `json:"not_loaded,omitempty"`
}

// HostsRevision reads as empty what is no text, for the reason given at FleetHosts.
type HostsRevision string

func (h *HostsRevision) UnmarshalJSON(text []byte) error {
	var revision string
	if json.Unmarshal(text, &revision) != nil {
		revision = ""
	}
	*h = HostsRevision(revision)
	return nil
}

// FleetHosts reads leniently: the hosts are only for display, so one that cannot be read is
// left out rather than spoiling the report that routing needs. If its revision can be read, a
// host with only that stands for it, so that the reader can say that it wants no more of it.
type FleetHosts []FleetHost

func (f *FleetHosts) UnmarshalJSON(text []byte) error {
	*f = FleetHosts{}
	var entries []json.RawMessage
	if json.Unmarshal(text, &entries) != nil {
		return nil //nolint:nilerr // see above
	}
	for _, entry := range entries[:min(len(entries), MaxFleetHosts)] {
		var host FleetHost
		if json.Unmarshal(entry, &host) == nil {
			*f = append(*f, host)
			continue
		}
		var odd struct {
			Revision string `json:"revision"`
		}
		if json.Unmarshal(entry, &odd) == nil {
			*f = append(*f, FleetHost{Revision: odd.Revision})
		}
	}
	return nil
}

// PeerHosts is what a peer has said about the hosts behind it. It is not changed once stored.
type PeerHosts struct {
	At       time.Time
	Revision string
	Hosts    []FleetHost
	// Unwanted has the revisions of hosts that Hosts leaves out, as they are of no use. The
	// peer would send their details again and again if it were not told.
	Unwanted []string
}

// Current reports whether that still counts at now.
func (p *PeerHosts) Current(now time.Time) bool { return now.Sub(p.At) < peerHostsMaxAge }

// SetPeerHosts records what a peer says about its hosts, or nil if it says nothing. The
// names they list are folded there and then, so that no answer pays for the walk.
func (a *Availability) SetPeerHosts(hosts *PeerHosts) {
	if a != nil {
		a.peerHosts.Store(hosts)
		a.peerNames.Store(peerNamesOf(hosts))
	}
}

// PeerHosts is what SetPeerHosts was last given.
func (a *Availability) PeerHosts() *PeerHosts {
	if a == nil {
		return nil
	}
	return a.peerHosts.Load()
}

// KnowsPeerHost reports whether name is one of the hosts that the peer's last report
// listed. Only then may the peer be believed about a machine that answered.
func (a *Availability) KnowsPeerHost(name string) bool {
	if name == "" {
		return false
	}
	said := a.PeerHosts()
	if said == nil {
		return false
	}
	return slices.ContainsFunc(said.Hosts, func(host FleetHost) bool { return host.Name == name })
}
