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
	states   []string // for one that routes by host: the FleetHost.State of what it holds
	asked    bool
	// shares is set by a caller that wants to know what it may use of each host, for its own
	// display. It changes nothing else of the report.
	shares bool
	// routes is set by a caller that wants to choose among the hosts itself. All that is only
	// for that is left out for others, so that an older Olla gets what it always got.
	routes bool
}

func seenHosts(r *http.Request) hostsSeen {
	query := r.URL.Query()
	return hostsSeen{
		asked: query.Has("hosts"), revision: query.Get("hosts"), details: strings.Split(query.Get("details"), "."),
		shares: query.Has("share"), routes: query.Has("states"), states: strings.Split(query.Get("states"), "."),
	}
}

// addFleetHosts puts into report what the caller does not have yet of the hosts behind this
// Olla, and returns whether there is any. That does not change the report's own revision,
// which stands for what routing depends on, unless the caller routes by host.
func (a *Application) addFleetHosts(ctx context.Context, report *domain.FleetReport, seen hostsSeen) bool {
	ctx = a.present(ctx)
	client := domain.ClientFrom(ctx)
	// Without client keys there is nobody that the operator could have allowed it.
	if !seen.asked || client == nil || client.Hosts.Access == domain.HostsNone {
		return false
	}
	// A client that sees only its own share needs it whether it asked for it or not.
	hosts := a.fleetHosts(ctx, seen.routes || seen.shares || client.Hosts.Access == domain.HostsLimited, client.Hosts.Access)
	if seen.routes {
		return addRoutedHosts(report, hosts, &seen)
	}
	// The numbers of every request that ended belong to the host, and move with them, so the
	// revision that tells the caller what it already has must carry them, or they would stand
	// still until something else changed.
	for i := range hosts {
		hosts[i].Recent = a.requestLog.RecentPerf(hosts[i].Name, "")
	}
	revisions := make([]domain.FleetHost, len(hosts))
	for i := range hosts {
		revisions[i] = hosts[i]
		revisions[i].Details = nil
	}
	report.HostsRevision = domain.HostsRevision(revisionOf(revisions))

	if !keepNewDetails(hosts, seen.details) && string(report.HostsRevision) == seen.revision {
		return false
	}
	report.Hosts = hosts
	return true
}

// keepNewDetails takes out the details that the caller has, and those that are too much for one
// report. It returns whether any are left.
func keepNewDetails(hosts domain.FleetHosts, seen []string) (left bool) {
	size := 0
	for i := range hosts {
		if slices.Contains(seen, hosts[i].Revision) {
			hosts[i].Details = nil
			continue
		}
		text, err := json.Marshal(hosts[i].Details)
		if err != nil || size > 0 && size+len(text) > maxHostDetails {
			hosts[i].Details = nil
			continue
		}
		left, size = true, size+len(text)
	}
	return left
}

// addRoutedHosts is addFleetHosts for a caller that routes by host. What decides about that is
// part of the report's revision then, and so ends a wait at once.
func addRoutedHosts(report *domain.FleetReport, hosts domain.FleetHosts, seen *hostsSeen) (news bool) {
	news = keepNewDetails(hosts, seen.details)
	report.Abilities = []string{domain.FleetAbilityHost}
	report.HostNames = make([]string, len(hosts))
	decides := make([]domain.FleetHost, len(hosts))
	for i := range hosts {
		host := hosts[i]
		host.Details = nil
		if host.ForYou != nil {
			share := *host.ForYou
			share.ContextActive = toSixteenth(share.ContextActive, share.ContextTotal)
			host.ForYou = &share
		}
		hosts[i].State = revisionOf(&host)

		// A chat's memory grows with every token, and what a host says about itself is for display.
		if host.Revision = ""; host.ForYou != nil {
			host.ForYou.ContextActive, host.ForYou.ContextTotal = 0, 0
		}
		report.HostNames[i], decides[i] = host.Name, host
	}
	report.Hosts = slices.DeleteFunc(hosts, func(h domain.FleetHost) bool { return h.Details == nil && slices.Contains(seen.states, h.State) })
	report.HostsRevision = domain.HostsRevision(revisionOf(report.HostNames))
	report.Revision = revisionOf([]any{report.Revision, decides})
	return news
}

// toSixteenth rounds part, so that only a change that matters is one.
func toSixteenth(part, whole int64) int64 {
	step := max(1, whole/16)
	return part / step * step
}

// fleetHosts describes this Olla's own hosts that the client in ctx may use, with its share of
// them when shares is set. Those of its peers are never among them, so that two Ollas do not
// show each other their own ones.
func (a *Application) fleetHosts(ctx context.Context, shares bool, access domain.HostAccess) domain.FleetHosts {
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		a.logger.Error("Failed to list endpoints for the hosts in the fleet report", "error", err)
		return domain.FleetHosts{}
	}
	own := domain.AllowedEndpoints(ctx, domain.WithoutPeers(endpoints))
	slices.SortFunc(own, func(x, y *domain.Endpoint) int { return strings.Compare(x.Name, y.Name) })
	own = own[:min(len(own), domain.MaxFleetHosts)]

	var load domain.AdmissionStats
	if a.admissionStatsFn != nil {
		load, _ = a.admissionStatsFn(ctx, nil)
	}
	var each map[string]*domain.FleetShare
	if shares && a.sharesFn != nil {
		each = a.sharesFn(a.withHighestRank(ctx), own)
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
		if share := each[endpoint.Name]; share != nil {
			if host.Paused != "" || !endpoint.Status.IsRoutable() {
				share.Free, share.Overtake = 0, nil
			}
			host.ForYou = share
		}
		if access == domain.HostsLimited {
			// What it may see is its own share and the models it may use, so the Revision
			// names those and nothing that comes and goes beside them.
			host = limitedHost(host)
			details := domain.FleetHostDetails{}
			if host.Details != nil {
				details = *host.Details
			}
			host.Revision = detailsRevision(endpoint.Name, details)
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
		loaded[i].GoesBackAt, loaded[i].GoesBackTo = nil, ""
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

// limitedHost takes out what a client with HostsLimited may not see: all the places of the
// host, what runs there of others, and the machine. What is left is its own share of the
// host and the models the client may use.
func limitedHost(host domain.FleetHost) domain.FleetHost {
	host.Places, host.ComingModel, host.Lists, host.LoadedModels, host.State = nil, "", "", nil, ""
	if share := host.ForYou; share != nil {
		host.ForYou = &domain.FleetShare{Places: share.Places, Free: share.Free}
	}
	if details := host.Details; details != nil && len(details.Models) > 0 {
		models := make([]domain.FleetHostModel, 0, len(details.Models))
		for _, model := range details.Models {
			models = append(models, limitedModel(model))
		}
		host.Details = &domain.FleetHostDetails{Models: models}
	} else {
		host.Details = nil
	}
	return host
}

// limitedModel leaves of a model the room it has on the host and how long a load there takes:
// what the host can do, not what the client may use.
func limitedModel(model domain.FleetHostModel) domain.FleetHostModel {
	model.Slots, model.LoadS = 0, 0
	return model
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
