package handlers

import (
	"context"
	"hash"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/pkg/format"
)

// PeerHostShare is what may be used of a host behind a linked gateway from here, as that
// gateway says it: not all it has, but what this Olla's key is allowed there.
type PeerHostShare struct {
	// Places is how many requests may run there at most from here.
	Places int `json:"places"`
	// InUse is how many of those are taken, by this Olla and by others.
	InUse int `json:"in_use"`
}

// shareOf is the share of a host, and nil when the gateway has none to tell or counts no
// places, so that the card keeps what it always showed.
func shareOf(host *domain.FleetHost) *PeerHostShare {
	share := host.ForYou
	if share == nil || share.Places <= 0 {
		return nil
	}
	return &PeerHostShare{Places: share.Places, InUse: max(0, share.Places-min(max(share.Free, 0), share.Places))}
}

// PeerHostStatus is a host behind a linked gateway, in the words that EndpointSummary has for
// an own one. A name is only unique within its gateway.
type PeerHostStatus struct {
	// Places is what the gateway there counts, for everybody who uses the host.
	Places *domain.EndpointLoad `json:"places,omitempty"`
	// Share is what may be used of this host from here. It is absent when the gateway has no
	// share to tell, such as an older one, or counts no places.
	Share *PeerHostShare `json:"share,omitempty"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Type  string         `json:"type"`
	// Status is "unknown" when the gateway has not said anything lately.
	Status       string                     `json:"status"`
	LoadedModels []domain.LoadedModelStatus `json:"loaded_models,omitzero"`
	// Recent is what the gateway there says of the host's speed, or, where it says nothing,
	// what our own requests through the link showed of the machine that answered.
	Recent *domain.RecentPerf `json:"recent,omitempty"`
	PausedStatus
}

func peerHostID(peerID, name string) string { return hashIDString(peerID + "/" + name) }

// peerHostStatuses returns nil for an endpoint that shows no hosts, and for a client.
func (a *Application) peerHostStatuses(ctx context.Context, endpoint *domain.Endpoint, endpointID string) []PeerHostStatus {
	hosts := currentPeerHosts(endpoint)
	if len(hosts) == 0 || domain.ClientFrom(ctx) != nil {
		return nil
	}
	quality := a.naming(ctx).quality
	statuses := make([]PeerHostStatus, 0, len(hosts))
	for i := range hosts {
		host := &hosts[i]
		status := PeerHostStatus{
			ID: peerHostID(endpointID, host.Name), Name: host.Name, Type: host.Type, Status: host.Status, Places: host.Places,
			Paused: host.Paused, ComingModel: host.ComingModel, Share: shareOf(host),
			LoadedModels: slices.Clone(host.LoadedModels),
		}
		// What the gateway there says of the host's speed. An older one says none, and then
		// our own requests through the link are all there is, by the machine that answered.
		if status.Recent = host.Recent; status.Recent == nil {
			status.Recent = a.requestLog.RecentPerf(endpoint.Name, host.Name)
		}
		for j := range status.LoadedModels {
			// The ranking here counts, as it decides what requests from here ask for.
			if quality == nil {
				break
			}
			if _, ranked := quality.modelRank[config.QualityModelKey(status.LoadedModels[j].Model)]; ranked {
				status.LoadedModels[j].Tier = quality.tierOf(status.LoadedModels[j].Model)
			}
		}
		if host.Details != nil {
			status.Host = host.Details.Host
			for j := range host.Details.Models {
				if model := &host.Details.Models[j]; model.NotLoaded {
					status.InstalledModels = append(status.InstalledModels, model.InstalledModelStatus)
				}
			}
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// currentPeerHosts returns the hosts behind endpoint. When it has not said anything lately,
// only what is likely to be true still is left of them.
func currentPeerHosts(endpoint *domain.Endpoint) []domain.FleetHost {
	said := endpoint.Availability.PeerHosts()
	switch {
	case said == nil:
		return nil
	case said.Current(time.Now()):
		return said.Hosts
	}
	hosts := make([]domain.FleetHost, 0, len(said.Hosts))
	for _, host := range said.Hosts {
		old := domain.FleetHost{Name: host.Name, Type: host.Type, Status: string(domain.StatusUnknown)}
		if host.Details != nil {
			old.Details = &domain.FleetHostDetails{Models: slices.Clone(host.Details.Models)}
			for i := range old.Details.Models {
				old.Details.Models[i].NotLoaded = false
			}
			if about := host.Details.Host; about != nil {
				old.Details.Host = &domain.HostStatus{Program: about.Program, Version: about.Version}
			}
		}
		hosts = append(hosts, old)
	}
	return hosts
}

func hashPeerHosts(h hash.Hash, hosts []PeerHostStatus) {
	for i := range hosts {
		host := &hosts[i]
		for _, text := range []string{host.ID, host.Name, host.Type, host.Status} {
			hashEtagString(h, text)
		}
		hashPausedStatus(h, &host.PausedStatus)
		hashLoadedModels(h, host.LoadedModels)
		hashReport(h, host.Places)
		hashRecentPerf(h, host.Recent)
		hashReport(h, host.Share)
	}
}

// behindHost is a host behind a peer, as a column of the catalogue.
type behindHost struct {
	host   *domain.FleetHost
	peer   *domain.Endpoint
	models map[string]*domain.FleetHostModel // by config.QualityModelKey of every name
	id     string
}

// hostsBehind returns the hosts behind the peers among entries.
func hostsBehind(entries []catalogueEntry, endpointIDs map[string]string) []behindHost {
	var behind []behindHost
	for i := range entries {
		peer := entries[i].endpoint
		if !peer.Peer {
			continue
		}
		hosts := currentPeerHosts(peer)
		for j := range hosts {
			b := behindHost{host: &hosts[j], peer: peer, id: peerHostID(endpointIDs[peer.URLString], hosts[j].Name), models: make(map[string]*domain.FleetHostModel)}
			b.addModels(entries)
			behind = append(behind, b)
		}
	}
	return behind
}

// behindOf returns those of behind that are behind peer, which are next to each other.
func behindOf(peer *domain.Endpoint, behind []behindHost) []behindHost {
	first := slices.IndexFunc(behind, func(b behindHost) bool { return b.peer == peer })
	if first < 0 {
		return nil
	}
	rest := behind[first:]
	if end := slices.IndexFunc(rest, func(b behindHost) bool { return b.peer != peer }); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

func (b *behindHost) addModels(entries []catalogueEntry) {
	add := func(name string, model *domain.FleetHostModel) {
		for _, known := range []string{name, nameOnOwnHosts(entries, name)} {
			if key := config.QualityModelKey(known); b.models[key] == nil {
				b.models[key] = model
			}
		}
	}
	if b.host.Details != nil {
		for i := range b.host.Details.Models {
			add(b.host.Details.Models[i].Model, &b.host.Details.Models[i])
		}
		for i := range b.host.Details.Models {
			for _, alias := range b.host.Details.Models[i].Aliases {
				add(alias, &b.host.Details.Models[i])
			}
		}
	}
	// The details may still be on their way.
	running := make([]string, 0, 1+len(b.host.LoadedModels))
	running = append(running, b.host.ComingModel)
	for i := range b.host.LoadedModels {
		running = append(running, b.host.LoadedModels[i].Model)
	}
	for _, name := range running {
		if name != "" && b.models[config.QualityModelKey(name)] == nil {
			add(name, &domain.FleetHostModel{Model: name})
		}
	}
}

func (b *behindHost) model(name string) *domain.FleetHostModel {
	return b.models[config.QualityModelKey(name)]
}

func (b *behindHost) state(model *domain.FleetHostModel) string {
	is := func(name string) bool {
		return strings.EqualFold(name, model.Model) || slices.ContainsFunc(model.Aliases, func(alias string) bool { return strings.EqualFold(alias, name) })
	}
	switch {
	case b.host.ComingModel != "" && is(b.host.ComingModel):
		return modelLoading
	case b.host.Status != string(domain.StatusHealthy):
		return modelOffline
	case slices.ContainsFunc(b.host.LoadedModels, func(l domain.LoadedModelStatus) bool { return is(l.Model) }):
		return modelLoaded
	case b.host.LoadedModels != nil || model.NotLoaded:
		return modelInstalled
	}
	return ""
}

func (b *behindHost) markOf(name string) ModelMark {
	model := b.model(name)
	if model == nil {
		if b.host.Lists == listsInstalled {
			return ModelMark{State: modelAbsent}
		}
		return ModelMark{State: modelUnknown}
	}
	mark := ModelMark{State: b.state(model)}
	switch mark.State {
	case "":
		mark.State = modelAvailable
	case modelLoaded:
		if places := b.host.Places; places != nil && places.MaxActive > 0 && b.host.Paused == "" {
			mark.Free = new(max(0, places.MaxActive-places.Running-places.Others))
		}
	case modelInstalled:
		if model.LoadFailed {
			mark.KeptAway = keptByFailedLoad
		}
	}
	return mark
}

func (b *behindHost) column(peerID string) CatalogueHost {
	return CatalogueHost{
		Name: b.host.Name, ID: b.id, Status: b.host.Status, Paused: b.host.Paused, Lists: b.host.Lists, Via: b.peer.Name, ViaID: peerID,
	}
}

// onlyBehind returns the models of behind that are not among models. Those are on hosts that
// their gateway offers nothing of at the moment.
func onlyBehind(models []ModelSummary, behind []behindHost) []ModelSummary {
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		seen[config.QualityModelKey(models[i].Name)] = struct{}{}
	}
	var rest []ModelSummary
	for i := range behind {
		names := make(map[*domain.FleetHostModel][]string)
		for key, model := range behind[i].models {
			names[model] = append(names[model], key)
		}
		for model, keys := range names {
			if slices.ContainsFunc(keys, func(key string) bool { _, known := seen[key]; return known }) {
				continue
			}
			seen[config.QualityModelKey(model.Model)] = struct{}{}
			rest = append(rest, ModelSummary{Name: model.Model, Endpoints: []string{}})
		}
	}
	return rest
}

// addBehind adds what the hosts behind peers say about the model, as addHosts does for others.
func addBehind(model *ModelSummary, behind []behindHost) {
	for i := range behind {
		about := behind[i].model(model.Name)
		if about == nil {
			continue
		}
		model.Hosts = append(model.Hosts, ModelHost{
			ModelAbilities: about.ModelAbilities, Name: behind[i].host.Name, ID: behind[i].id, State: behind[i].state(about), Paused: behind[i].host.Paused,
			Images: about.Images, Quant: about.Quant, Context: about.Context, Slots: about.Slots, LoadS: about.LoadS, LoadFailed: about.LoadFailed,
		})
		if about.Images != nil && (model.Images == nil || *about.Images) {
			model.Images = about.Images
		}
		for _, field := range []struct {
			value *string
			said  string
		}{{&model.Quant, about.Quant}, {&model.Params, about.Params}, {&model.ActiveParams, about.ActiveParams}, {&model.Family, about.Family}} {
			if *field.value == "" {
				*field.value = field.said
			}
		}
		if model.Size == "" && about.Size > 0 {
			model.Size = format.Bytes(uint64(about.Size))
		}
	}
}
