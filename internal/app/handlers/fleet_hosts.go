package handlers

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/filter"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// hostsPace is the least time that a caller waits for news that is only about hosts. A
	// load or a busy machine would otherwise make a report of every look.
	hostsPace = 2 * time.Second

	// maxHostDetails bounds the details in one report, in bytes. The rest follows in the next.
	maxHostDetails = 128 << 10
)

// hostsSeen is what a caller has of the hosts already.
type hostsSeen struct {
	revision string
	details  []string // the revisions of the details that it holds
	asked    bool
}

func seenHosts(r *http.Request) hostsSeen {
	query := r.URL.Query()
	return hostsSeen{asked: query.Has("hosts"), revision: query.Get("hosts"), details: strings.Split(query.Get("details"), ".")}
}

// addFleetHosts puts into report what the caller does not have yet of the hosts behind this
// Olla, and returns whether there is any. That does not change the report's own revision,
// which stands for what routing depends on.
func (a *Application) addFleetHosts(ctx context.Context, report *domain.FleetReport, seen hostsSeen) bool {
	ctx = a.present(ctx)
	client := domain.ClientFrom(ctx)
	// Without client keys there is nobody that the operator could have allowed it.
	if !seen.asked || client == nil || !client.ShowHosts {
		return false
	}
	hosts := a.fleetHosts(ctx, client)
	revisions := make([]domain.FleetHost, len(hosts))
	for i := range hosts {
		revisions[i] = hosts[i]
		revisions[i].Details = nil
	}
	report.HostsRevision = domain.HostsRevision(revisionOf(revisions))

	missing, size := false, 0
	for i := range hosts {
		if slices.Contains(seen.details, hosts[i].Revision) {
			hosts[i].Details = nil
			continue
		}
		text, err := json.Marshal(hosts[i].Details)
		if err != nil || size > 0 && size+len(text) > maxHostDetails {
			hosts[i].Details = nil
			continue
		}
		missing, size = true, size+len(text)
	}
	if !missing && string(report.HostsRevision) == seen.revision {
		return false
	}
	report.Hosts = hosts
	return true
}

// fleetHosts describes this Olla's own hosts that client may use. Those of its peers are never
// among them, so that two Ollas do not show each other their own ones.
func (a *Application) fleetHosts(ctx context.Context, client *domain.Client) domain.FleetHosts {
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		a.logger.Error("Failed to list endpoints for the hosts in the fleet report", "error", err)
		return domain.FleetHosts{}
	}
	own := slices.DeleteFunc(domain.WithoutPeers(endpoints), func(e *domain.Endpoint) bool { return !client.Allows(e) })
	slices.SortFunc(own, func(x, y *domain.Endpoint) int { return strings.Compare(x.Name, y.Name) })
	own = own[:min(len(own), domain.MaxFleetHosts)]

	var load domain.AdmissionStats
	if a.admissionStatsFn != nil {
		load, _ = a.admissionStatsFn(ctx, nil)
	}
	listed, err := a.modelRegistry.GetEndpointModelMap(ctx)
	if err != nil {
		a.logger.Debug("Failed to list models for the hosts in the fleet report", "error", err)
	}
	hosts := make(domain.FleetHosts, 0, len(own))
	for _, endpoint := range own {
		host := a.fleetHost(endpoint, listed[endpoint.URLString])
		if i := slices.IndexFunc(load.Endpoints, func(l domain.EndpointLoad) bool { return l.Name == endpoint.Name }); i >= 0 {
			places := load.Endpoints[i]
			places.ContextTotal, places.ContextActive = 0, 0 // nothing shows them, and they change all the time
			host.Places = &places
		}
		hosts = append(hosts, host)
	}
	return hosts
}

// hiddenModels tells which names must not leave this Olla for endpoint.
func hiddenModels(endpoint *domain.Endpoint) func(name string) bool {
	said := endpoint.Availability
	names, kept := said.ModelNames(), make(map[string]struct{})
	for _, model := range said.KeptAway() {
		kept[strings.ToLower(model.Name)] = struct{}{}
	}
	hides := func(name string) bool {
		_, away := kept[strings.ToLower(name)]
		// A host may run what it does not list, and so nothing has filtered that yet.
		return away || !filter.Passes(endpoint.ModelFilter, name)
	}
	return func(name string) bool { return name != "" && (hides(name) || hides(names.Of(name))) }
}

// hiddenNames lists, in lower case, the names that a host's own words must not mention either.
func hiddenNames(endpoint *domain.Endpoint, loaded []domain.LoadedModelStatus, hides func(name string) bool) []string {
	said := endpoint.Availability
	kept, notLoaded := said.KeptAway(), said.NotLoaded()
	known := make([]string, 0, 1+len(kept)+len(notLoaded)+len(loaded))
	known = append(known, said.Coming())
	for _, model := range kept {
		known = append(known, model.Name)
	}
	for _, model := range notLoaded {
		known = append(known, model.Name)
	}
	for i := range loaded {
		known = append(known, loaded[i].Model)
	}
	names := said.ModelNames()
	var hidden []string
	for _, name := range known {
		for _, each := range append([]string{name, names.Of(name)}, names.AliasesOf(names.Of(name))...) {
			if hides(each) {
				hidden = append(hidden, strings.ToLower(each))
			}
		}
	}
	return hidden
}

// fleetHost leaves out the names that model_filter keeps from requests, as clients are not
// told those, and when a request last needed a model.
func (a *Application) fleetHost(endpoint *domain.Endpoint, listed *domain.EndpointModels) domain.FleetHost {
	said := endpoint.Availability
	names, hides := said.ModelNames(), hiddenModels(endpoint)

	host := domain.FleetHost{
		Name: endpoint.Name, Type: endpoint.Type, Status: endpoint.Status.String(), Paused: said.Paused(),
		Lists: coverage(endpoint, listed == nil),
	}
	if coming := said.Coming(); !hides(coming) {
		host.ComingModel = coming
	}
	loaded := a.modelsLoadedOn(endpoint)
	if loaded != nil {
		host.LoadedModels = make([]domain.LoadedModelStatus, 0, len(loaded)) // none is an answer too
	}
	for i := range loaded {
		if hides(loaded[i].Model) {
			continue
		}
		loaded[i].LastNeeded, loaded[i].Tier, loaded[i].Downgradable = nil, "", false
		host.LoadedModels = append(host.LoadedModels, loaded[i])
	}

	details := domain.FleetHostDetails{Host: hostStatus(endpoint)}
	seen := make(map[string]struct{})
	add := func(model domain.InstalledModel, notLoaded bool) {
		key := strings.ToLower(model.Name)
		if _, done := seen[key]; done || model.Name == "" || hides(model.Name) || len(details.Models) >= domain.MaxFleetHostModels {
			return
		}
		seen[key] = struct{}{}
		details.Models = append(details.Models, domain.FleetHostModel{
			InstalledModelStatus: installedStatus(&model),
			Aliases:              slices.DeleteFunc(slices.Clone(names.AliasesOf(model.Name)), hides),
			Family:               model.Family, Params: model.Params, ActiveParams: model.ActiveParams, Size: model.Size, NotLoaded: notLoaded,
		})
	}
	for _, model := range said.NotLoaded() {
		add(model, true)
	}
	for i := range loaded {
		add(said.About(names.Of(loaded[i].Model)), false)
	}
	if listed != nil {
		for _, model := range listed.Models {
			add(said.About(names.Of(model.Name)), false)
		}
	}
	slices.SortFunc(details.Models, func(x, y domain.FleetHostModel) int { return strings.Compare(x.Model, y.Model) })

	cleanErrors(&details, hiddenNames(endpoint, loaded, hides))
	host.Revision = detailsRevision(endpoint.Name, details)
	host.Details = &details
	return host
}

// detailsRevision stays the same for changes that nobody would notice. Times count by the
// minute, because those of a host with a wrong clock move a little with every look.
func detailsRevision(name string, details domain.FleetHostDetails) string {
	if details.Host != nil {
		coarse := coarseHostStatus(details.Host)
		coarse.Error = coarseLoadError(coarse.Error)
		if coarse.Load != nil {
			load := domain.LoadStatus{Since: toMinute(coarse.Load.Since), ETAS: math.Round(coarse.Load.ETAS)}
			if coarse.Load.Share != nil {
				load.Share = new(math.Round(*coarse.Load.Share*100) / 100)
			}
			coarse.Load = &load
		}
		if coarse.Blocked != nil {
			coarse.Blocked = &domain.BlockedStatus{Since: toMinute(coarse.Blocked.Since), Reason: coarse.Blocked.Reason}
		}
		details.Host = &coarse
	}
	details.Models = slices.Clone(details.Models)
	for i := range details.Models {
		details.Models[i].Error = coarseLoadError(details.Models[i].Error)
	}
	return revisionOf(struct {
		Name    string
		Details domain.FleetHostDetails
	}{name, details})
}

func coarseLoadError(failed *domain.LoadErrorStatus) *domain.LoadErrorStatus {
	if failed == nil {
		return nil
	}
	return &domain.LoadErrorStatus{At: toMinute(failed.At), Code: failed.Code, Message: failed.Message}
}

func toMinute(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	return new(at.UTC().Truncate(time.Minute))
}
