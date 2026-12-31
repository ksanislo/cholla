package handlers

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util/pattern"
)

// What a host has of a model, besides the states in model_extras.go.
const (
	modelAvailable = "available" // it lists the model, and does not say whether that is loaded
	modelAbsent    = "absent"
	modelUnknown   = "unknown"
)

// Why requests do not get a model on a host that has it.
const (
	keptByFilter     = "model_filter"
	keptByName       = "own_name" // a peer's, whose name means something else here
	keptUntilLoaded  = "only_when_loaded"
	keptByFailedLoad = "load_failed"
)

// What a host's list of models covers.
const (
	listsInstalled = "installed" // everything that it could run
	listsLoaded    = "loaded"    // only the model that it runs
	listsOffered   = "offered"   // what another Olla's hosts can do for this one
)

// RoomForFn returns what is known of the places for model on endpoint.
type RoomForFn func(endpoint *domain.Endpoint, model string) domain.ModelRoom

// ModelCatalogue is every model that any host has or the ranking names, against every host.
type ModelCatalogue struct {
	Hosts  []CatalogueHost  `json:"hosts"`
	Models []CatalogueModel `json:"models"`
}

// CatalogueHost is one endpoint.
type CatalogueHost struct {
	// ModelFilter is the endpoint's setting. A client is not shown it.
	ModelFilter *domain.FilterConfig `json:"model_filter,omitempty"`
	Name        string               `json:"name"`
	ID          string               `json:"id"`
	Status      string               `json:"status"`
	// Paused is why the endpoint takes no new requests, if it does not.
	Paused string `json:"paused,omitempty"`
	// Lists is what its list of models covers, and empty if it has not sent any.
	Lists string `json:"lists,omitempty"`
	// Via names the peer that the host is behind, and ViaID is that one's ID.
	Via   string `json:"via,omitempty"`
	ViaID string `json:"via_id,omitempty"`
	// Clients names the clients that may use the endpoint. It is nil if no keys are needed,
	// and for a client.
	Clients []string `json:"clients,omitzero"`
	// AllClients is set when these are all that there are.
	AllClients bool `json:"all_clients,omitempty"`
	// Peer is set for another Olla, which stands for all of its hosts.
	Peer           bool `json:"peer,omitempty"`
	OnlyWhenLoaded bool `json:"only_when_loaded,omitempty"`
}

// CatalogueModel is one model, whatever names the hosts have for it.
type CatalogueModel struct {
	// Marks has one entry for each of the catalogue's hosts, in the same order.
	Marks []ModelMark `json:"marks"`
	ModelSummary
}

// ModelMark is what one host has of a model.
type ModelMark struct {
	// Free is how many requests the host could take for it now, for a loaded model on a host
	// that has a limit.
	Free  *int64 `json:"free,omitempty"`
	State string `json:"state"`
	// KeptAway is why requests do not get the model there, and Rule the part of the filter
	// that is the reason.
	KeptAway string `json:"kept_away,omitempty"`
	Rule     string `json:"rule,omitempty"`
}

// catalogueEntry is an endpoint with what it lists.
type catalogueEntry struct {
	endpoint *domain.Endpoint
	loaded   loadedOn
	// names holds the endpoint's own name for each model, by config.QualityModelKey, and
	// kept why requests do not get some of them. That may also have a name that the endpoint
	// lists and that is no model there.
	names map[string]string
	kept  map[string]string
	// hidden holds, in lower case, all names that model_filter keeps away, if the viewer is
	// not to learn of them.
	hidden map[string]struct{}
	known  domain.ModelNames
	lists  string
}

func (e *catalogueEntry) hides(name string) bool {
	_, hidden := e.hidden[strings.ToLower(name)]
	return hidden
}

// nameOf returns the endpoint's own name for the model that it also takes name for, unless
// that would tell the viewer a hidden one.
func (e *catalogueEntry) nameOf(name string) string {
	if own := e.known.Of(name); !e.hides(name) && !e.hides(own) {
		return own
	}
	return name
}

// aliasesOf returns the other names that the viewer may use for model there.
func (e *catalogueEntry) aliasesOf(model string) []string {
	if e.hides(model) {
		return nil // even this would tell that the endpoint has it
	}
	aliases := e.known.AliasesOf(model)
	if len(e.hidden) == 0 {
		return aliases
	}
	return slices.DeleteFunc(slices.Clone(aliases), e.hides)
}

// modelCatalogue describes the given endpoints, which are those that the viewer may see.
func (a *Application) modelCatalogue(ctx context.Context, modelMap map[string]*domain.EndpointModels, endpoints []*domain.Endpoint,
	endpointIDs map[string]string, aliases map[string][]string,
) *ModelCatalogue {
	unrestricted := domain.ClientFrom(ctx) == nil
	endpoints = slices.Clone(domain.AllowedEndpoints(ctx, endpoints))
	// Own hosts first, whose spelling of a name and whose aliases then count for the others.
	slices.SortFunc(endpoints, func(x, y *domain.Endpoint) int {
		if x.Peer != y.Peer {
			if x.Peer {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(x.Name, y.Name), cmp.Compare(endpointIDs[x.URLString], endpointIDs[y.URLString]))
	})

	entries, merged := a.catalogueEntries(modelMap, endpoints, unrestricted)
	names := make(map[string]string, len(endpoints))
	for _, endpoint := range endpoints {
		names[endpoint.URLString] = endpoint.Name
	}
	summaries := a.buildModelSummaries(merged, names, endpointIDs, aliases)
	var behind []behindHost // a client is not told what is behind a peer
	if unrestricted {
		behind = hostsBehind(entries, endpointIDs)
		summaries = append(summaries, onlyBehind(summaries, behind)...)
		summaries = append(summaries, a.rankedOnly(summaries, entries)...)
	}
	a.addModelExtras(ctx, summaries, endpoints, endpointIDs, behind)

	catalogue := &ModelCatalogue{Hosts: make([]CatalogueHost, 0, len(entries)), Models: make([]CatalogueModel, 0, len(summaries))}
	for i := range entries {
		catalogue.Hosts = append(catalogue.Hosts, a.catalogueHost(ctx, &entries[i], endpointIDs, unrestricted))
		for _, host := range behindOf(entries[i].endpoint, behind) {
			catalogue.Hosts = append(catalogue.Hosts, host.column(endpointIDs[host.peer.URLString]))
		}
	}
	for i := range summaries {
		model := CatalogueModel{ModelSummary: summaries[i], Marks: make([]ModelMark, 0, len(entries))}
		for j := range entries {
			model.Marks = append(model.Marks, a.markOf(&entries[j], model.Name))
			for _, host := range behindOf(entries[j].endpoint, behind) {
				model.Marks = append(model.Marks, host.markOf(model.Name))
			}
			names := entries[j].aliasesOf(model.Name)
			model.addAliases(names)
			for _, alias := range names {
				// The ranking may know it by another name.
				if unrestricted && model.Level == 0 && len(model.Tasks) == 0 {
					a.naming().quality.addLevel(&model.ModelSummary, alias)
				}
			}
		}
		catalogue.Models = append(catalogue.Models, model)
	}
	slices.SortFunc(catalogue.Models, func(x, y CatalogueModel) int {
		return cmp.Or(cmp.Compare(uint(x.Level)-1, uint(y.Level)-1), // unranked ones last
			cmp.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name)))
	})
	return catalogue
}

// catalogueEntries reads what each endpoint lists. The map is that with one name for each
// model, and for an unrestricted viewer with the models that the lists for requests leave out.
func (a *Application) catalogueEntries(modelMap map[string]*domain.EndpointModels, endpoints []*domain.Endpoint, unrestricted bool) ([]catalogueEntry, map[string]*domain.EndpointModels) {
	entries := make([]catalogueEntry, 0, len(endpoints))
	merged := make(map[string]*domain.EndpointModels, len(endpoints))
	spelling := make(map[string]string)
	for _, endpoint := range endpoints {
		said, listed := endpoint.Availability, modelMap[endpoint.URLString]
		entry := catalogueEntry{endpoint: endpoint, loaded: a.loadedOn(endpoint), names: make(map[string]string), kept: make(map[string]string), known: said.ModelNames()}
		if !unrestricted {
			entry.hidden = make(map[string]struct{})
			for _, model := range said.KeptAway() {
				entry.hidden[strings.ToLower(model.Name)] = struct{}{}
			}
		}
		models := &domain.EndpointModels{EndpointURL: endpoint.URLString}
		if listed != nil {
			for _, model := range listed.Models {
				entry.add(models, model, entries, spelling)
			}
		}
		if unrestricted {
			for _, model := range said.KeptAway() {
				entry.addKept(models, model, entries, spelling, keptByFilter)
			}
			for _, model := range said.LeftOut() {
				if model.NameOnly {
					entry.kept[config.QualityModelKey(model.Name)] = keptByName
					continue
				}
				entry.addKept(models, model, entries, spelling, keptByName)
			}
			if coming := said.Coming(); coming != "" {
				entry.add(models, &domain.ModelInfo{Name: coming}, entries, spelling)
			}
		}
		entry.lists = coverage(endpoint, listed == nil && len(entry.kept) == 0)
		merged[endpoint.URLString] = models
		entries = append(entries, entry)
	}
	return entries, merged
}

// addKept adds a model that requests do not get, unless they get it under another name.
func (e *catalogueEntry) addKept(models *domain.EndpointModels, model *domain.ModelInfo, entries []catalogueEntry, spelling map[string]string, why string) {
	if key, added := e.add(models, model, entries, spelling); added {
		e.kept[key] = why
	}
}

// add puts model into models once, in the spelling that it was first seen with, and returns
// its key in names. entries are the endpoints before this one.
func (e *catalogueEntry) add(models *domain.EndpointModels, model *domain.ModelInfo, entries []catalogueEntry, spelling map[string]string) (key string, added bool) {
	if model.Name == "" || e.endpoint.Availability.IsTaskName(model.Name) {
		return "", false
	}
	shown := e.nameOf(model.Name)
	if e.endpoint.Peer {
		shown = nameOnOwnHosts(entries, shown)
	}
	key = config.QualityModelKey(shown)
	if _, done := e.names[key]; done {
		return key, false
	}
	e.names[key] = e.known.Of(model.Name)
	if _, known := spelling[key]; !known {
		spelling[key] = shown
	}
	named := *model
	named.Name = spelling[key]
	models.Models = append(models.Models, &named)
	return key, true
}

// coverage says what endpoint's list of models covers. silent is set if it has sent none.
func coverage(endpoint *domain.Endpoint, silent bool) string {
	installed := endpoint.Availability.ListsInstalled()
	switch {
	case endpoint.LoadedModelsFormat == domain.LoadedModelsSaguaro && !installed:
		// An older version, which lists only the model that it runs.
		if silent && endpoint.Status != domain.StatusHealthy {
			return ""
		}
		return listsLoaded
	case silent && !installed:
		return ""
	case endpoint.Peer:
		return listsOffered
	}
	return listsInstalled
}

// nameOnOwnHosts resolves a name that a peer lists where a host here knows it as an alias.
func nameOnOwnHosts(entries []catalogueEntry, name string) string {
	for i := range entries {
		if entries[i].endpoint.Peer {
			continue
		}
		if own := entries[i].nameOf(name); own != name {
			return own
		}
	}
	return name
}

// rankedOnly returns the models of the ranking that are not among models, under any name.
func (a *Application) rankedOnly(models []ModelSummary, entries []catalogueEntry) []ModelSummary {
	quality := a.naming().quality
	if quality == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		seen[config.QualityModelKey(models[i].Name)] = struct{}{}
	}
	var rest []ModelSummary
	for _, tier := range quality.tiers {
		for _, model := range tier.Models {
			key := config.QualityModelKey(model)
			_, done := seen[key]
			if done || slices.ContainsFunc(entries, func(e catalogueEntry) bool { return e.nameOf(model) != model }) {
				continue
			}
			seen[key] = struct{}{}
			rest = append(rest, ModelSummary{Name: model, Endpoints: []string{}})
		}
	}
	return rest
}

func (a *Application) catalogueHost(ctx context.Context, entry *catalogueEntry, endpointIDs map[string]string, unrestricted bool) CatalogueHost {
	endpoint := entry.endpoint
	host := CatalogueHost{
		Name: endpoint.Name, ID: endpointIDs[endpoint.URLString], Status: endpoint.Status.String(), Paused: endpoint.Availability.Paused(),
		Lists: entry.lists, Peer: endpoint.Peer, OnlyWhenLoaded: endpoint.Availability.OnlyWhenLoaded(),
	}
	if !unrestricted {
		return host
	}
	if endpoint.ModelFilter != nil && !endpoint.ModelFilter.IsEmpty() {
		host.ModelFilter = endpoint.ModelFilter
	}
	if cfg := a.config(ctx); cfg != nil && len(cfg.Clients) > 0 {
		host.Clients = []string{}
		for i := range cfg.Clients {
			if _, may := cfg.Clients[i].Entry(endpoint.Name); may {
				host.Clients = append(host.Clients, cfg.Clients[i].Name)
			}
		}
		slices.Sort(host.Clients)
		host.AllClients = len(host.Clients) == len(cfg.Clients)
	}
	return host
}

// forClient reports whether a client looks at the entry. It is not told what it cannot use.
func (e *catalogueEntry) forClient() bool { return e.hidden != nil }

func (a *Application) markOf(entry *catalogueEntry, model string) ModelMark {
	endpoint, said := entry.endpoint, entry.endpoint.Availability
	key := config.QualityModelKey(model)
	own, has := entry.names[key]
	if !has {
		key = config.QualityModelKey(entry.nameOf(model))
		own, has = entry.names[key]
	}
	kept := entry.kept[key]
	switch {
	case !has && (entry.lists == "" || entry.lists == listsLoaded || kept != "" || !entry.forClient() && said.IsTaskName(model)):
		return ModelMark{State: modelUnknown, KeptAway: kept}
	case !has:
		return ModelMark{State: modelAbsent}
	}

	mark := ModelMark{State: cmp.Or(entry.loaded.state(endpoint, own), modelAvailable)}
	var room domain.ModelRoom
	if a.roomForFn != nil {
		room = a.roomForFn(endpoint, own)
	}
	if mark.State == modelAvailable && room.Loaded != nil {
		mark.State = modelInstalled
		if *room.Loaded {
			mark.State = modelLoaded
		}
	}
	switch {
	case kept == keptByFilter:
		mark.KeptAway, mark.Rule = kept, filterRule(endpoint.ModelFilter, own)
	case kept != "":
		mark.KeptAway = kept
	case mark.State == modelLoaded:
		if said.Paused() == "" {
			mark.Free = room.Free
		}
	case mark.State == modelInstalled && said.OnlyWhenLoaded():
		mark.KeptAway = keptUntilLoaded
	case mark.State == modelInstalled && !said.MayLoad(own):
		mark.KeptAway = keptByFailedLoad
	}
	return mark
}

// filterRule names the setting that keeps model out.
func filterRule(filter *domain.FilterConfig, model string) string {
	if filter == nil {
		return ""
	}
	for _, excluded := range filter.Exclude {
		if pattern.MatchesGlob(model, excluded) {
			return "exclude: " + excluded
		}
	}
	return "include: " + strings.Join(filter.Include, ", ")
}

// addAliases adds what is not there yet. Hosts give their names in lower case.
func (m *CatalogueModel) addAliases(names []string) {
	for _, name := range names {
		if !slices.ContainsFunc(m.Aliases, func(known string) bool { return strings.EqualFold(known, name) }) {
			m.Aliases = append(slices.Clip(m.Aliases), name)
		}
	}
	slices.Sort(m.Aliases)
}
