package handlers

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	placesPath = "/olla/places"

	placeReady    = "ready"
	placeUnloaded = "unloaded"
	placeOffline  = "offline"
)

// PeerFreeFn returns how many places a peer has free for this Olla, if that is known.
type PeerFreeFn func(endpoint *domain.Endpoint) (free int, ok bool)

// PlacesResponse tells a program that runs several agents how many make sense. It is
// advice: what a request may do is decided when it arrives.
type PlacesResponse struct {
	// Running and Waiting are the caller's own requests, or everybody's without a client.
	// They are absent when nothing keeps count of clients.
	Running      *int64       `json:"running,omitempty"`
	Waiting      *int         `json:"waiting,omitempty"`
	Hosts        []HostPlaces `json:"hosts"`
	PlacesTotal  int64        `json:"places_total"`
	PlacesForYou int64        `json:"places_for_you"`
}

// HostPlaces is one endpoint as the caller may use it.
type HostPlaces struct {
	// Places is how many requests the caller could run there at once, its running ones
	// included. It is absent when there is no known limit.
	Places  *int64 `json:"places,omitempty"`
	Running *int64 `json:"running,omitempty"`
	Name    string `json:"name"`
	State   string `json:"state"`
	// Drained is set when the endpoint is held and known to run nothing, for anybody.
	Drained bool `json:"drained"`
}

func (a *Application) placesHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	client := domain.ClientFrom(ctx)
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		a.logger.Error("Failed to list endpoints for their places", "error", err)
		http.Error(w, "Failed to get endpoint data", http.StatusInternalServerError)
		return
	}

	response := PlacesResponse{Hosts: make([]HostPlaces, 0, len(endpoints))}
	active := a.statsCollector.GetConnectionStats()
	own := a.ownRequests(r, client, &response)
	for _, endpoint := range usableEndpoints(ctx, endpoints) {
		running := active[endpoint.URLString]
		others, known := endpoint.Availability.OthersKnown()
		host := HostPlaces{
			Name: endpoint.Name, State: placeState(endpoint),
			Drained: len(endpoint.Availability.Holds()) > 0 && known && running+others == 0,
		}
		if client == nil {
			host.Running = &running
		} else if own != nil {
			mine := int64(own[endpoint.Name].Running)
			host.Running = &mine
		}
		if places, limited := a.placesOn(endpoint, client, host.State, host.Running); limited {
			host.Places = &places
			response.PlacesTotal += places
		}
		response.Hosts = append(response.Hosts, host)
	}
	slices.SortFunc(response.Hosts, func(x, y HostPlaces) int { return cmp.Compare(x.Name, y.Name) })

	response.PlacesForYou = response.PlacesTotal
	if client != nil {
		if client.MaxConcurrent > 0 {
			response.PlacesForYou = min(response.PlacesForYou, int64(client.MaxConcurrent))
		}
		if group := client.Group; group != nil && group.MaxConcurrent > 0 {
			// The group is one limit over all of its clients, so it caps this one too.
			response.PlacesForYou = min(response.PlacesForYou, int64(group.MaxConcurrent))
		}
		response.PlacesForYou = max(0, response.PlacesForYou-int64(client.LeaveFree))
	}

	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		a.logger.Debug("Failed to write places", "error", err)
	}
}

// ownRequests fills in the totals and returns what the client has running on each endpoint,
// or nil if that is not counted.
func (a *Application) ownRequests(r *http.Request, client *domain.Client, response *PlacesResponse) map[string]domain.ClientEndpointLoad {
	var stats domain.AdmissionStats
	counted := false
	if a.admissionStatsFn != nil {
		stats, counted = a.admissionStatsFn(r.Context(), client)
	}
	if counted {
		response.Waiting = &stats.Waiting
	}
	if client == nil {
		var running int64
		for _, n := range a.statsCollector.GetConnectionStats() {
			running += n
		}
		response.Running = &running
		return nil
	}
	if !counted || len(stats.Clients) == 0 {
		return nil
	}
	running := int64(stats.Clients[0].Running)
	response.Running = &running
	if stats.Clients[0].Endpoints == nil {
		return map[string]domain.ClientEndpointLoad{}
	}
	return stats.Clients[0].Endpoints
}

// placeState puts a pause first: a held endpoint is often stopped on purpose, and one that
// switches models may close its port meanwhile.
func placeState(endpoint *domain.Endpoint) string {
	switch paused := endpoint.Availability.Paused(); paused {
	case "":
	case "held", "switching", "loading":
		return paused
	default:
		// Whatever else a backend calls it, it takes nothing.
		return placeOffline
	}
	switch {
	case !endpoint.Status.IsRoutable():
		return placeOffline
	case endpoint.Availability.Unloaded():
		return placeUnloaded
	}
	return placeReady
}

// placesOn returns how many requests client could have running on endpoint, those it has
// there included. limited is false if nothing limits them, or nobody knows.
func (a *Application) placesOn(endpoint *domain.Endpoint, client *domain.Client, state string, running *int64) (places int64, limited bool) {
	switch state {
	case placeReady:
	case placeUnloaded:
		if endpoint.Availability.OnlyWhenLoaded() {
			return 0, true
		}
	default:
		return 0, true
	}

	limit := int64(a.Config.Proxy.PriorityBusyThreshold)
	if endpoint.MaxActive > 0 {
		limit = int64(endpoint.MaxActive)
	}
	limit = endpoint.Availability.Limit(limit, "")
	if endpoint.Peer && a.peerFreeFn != nil {
		if free, ok := a.peerFreeFn(endpoint); ok {
			// What the caller has there is not free, but still the caller's.
			usable := int64(free)
			if running != nil {
				usable += *running
			}
			if limit > 0 {
				usable = min(usable, limit)
			}
			return capPlaces(usable, client, endpoint), true
		}
	}
	if limit > 0 {
		return capPlaces(limit, client, endpoint), true
	}
	if client != nil && client.Keychain[endpoint.Name].MaxConcurrent > 0 {
		return int64(client.Keychain[endpoint.Name].MaxConcurrent), true
	}
	return 0, false
}

func capPlaces(places int64, client *domain.Client, endpoint *domain.Endpoint) int64 {
	if client == nil {
		return places
	}
	if limit := client.Keychain[endpoint.Name].MaxConcurrent; limit > 0 {
		places = min(places, int64(limit))
	}
	if group := client.Group; group != nil {
		if limit := group.Hosts[endpoint.Name]; limit > 0 {
			places = min(places, int64(limit))
		}
	}
	return places
}
