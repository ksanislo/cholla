package discovery

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	// lookBehindEvery is how often a peer is asked about its hosts while it can serve nothing.
	lookBehindEvery = 5 * time.Second

	// What is taken from a peer about each host. It chooses all of it.
	maxPeerLoaded   = 32
	maxPeerAliases  = 16
	maxPeerCards    = 16
	maxPeerRevision = 64
	maxPeerCount    = 1 << 20 // of places, requests or tokens per second
	maxPeerContext  = 1 << 30
	maxPeerSeconds  = 24 * 60 * 60
)

// earliestPeerTime is the earliest a peer may name for a time it reports: a time before this is
// no time this program has ever seen.
var earliestPeerTime = time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)

// fleetHostsURL is where to ask for endpoint's report with its hosts, and says what is known
// of those. A peer that is too old for that ignores it. It also asks for what may be used of
// each host, which an older peer has no share to tell.
func fleetHostsURL(endpoint *domain.Endpoint, query url.Values) (string, error) {
	address, err := url.Parse(endpoint.LoadedModelsURLString)
	if err != nil {
		return "", err
	}
	all := address.Query()
	maps.Copy(all, query)
	all.Set("hosts", "")
	all.Set("share", "") // only for display: what this gateway may use of each host
	if known := endpoint.Availability.PeerHosts(); known != nil {
		all.Set("hosts", known.Revision)
		details := slices.Clone(known.Unwanted)
		for i := range known.Hosts {
			if known.Hosts[i].Details != nil {
				details = append(details, known.Hosts[i].Revision)
			}
		}
		all.Set("details", strings.Join(details, "."))
	}
	address.RawQuery = all.Encode()
	return address.String(), nil
}

// lookBehind asks a peer that gets no requests about its hosts. One whose hosts are all held
// or loading is such a peer, and that is worth showing. Only the poll loop may call it.
func (p *LoadedModelsPoller) lookBehind(ctx context.Context, endpoint *domain.Endpoint) {
	if !endpoint.Peer || time.Since(p.looked[endpoint.URLString]) < lookBehindEvery {
		return
	}
	p.looked[endpoint.URLString] = time.Now()
	address, err := fleetHostsURL(endpoint, nil)
	if err != nil {
		return
	}
	p.looking.Go(func() { // a dead one must not delay the others
		report, err := p.fetchFleet(ctx, endpoint, address)
		if err == nil {
			notePeerHosts(endpoint, report)
			return
		}
		if known := endpoint.Availability.PeerHosts(); known != nil && ctx.Err() == nil {
			endpoint.Availability.SetPeerHosts(&domain.PeerHosts{Revision: known.Revision, Hosts: known.Hosts, Unwanted: known.Unwanted})
		}
	})
}

// notePeerHosts keeps what the report says about the hosts behind a peer, for display.
func notePeerHosts(endpoint *domain.Endpoint, report *domain.FleetReport) {
	said := endpoint.Availability
	revision := string(report.HostsRevision)
	if !isPeerRevision(revision) {
		said.SetPeerHosts(nil)
		return
	}
	now := &domain.PeerHosts{At: time.Now(), Revision: revision}
	before := said.PeerHosts()
	if report.Hosts == nil {
		if before == nil || before.Revision != now.Revision {
			said.SetPeerHosts(nil) // it has to tell everything again
			return
		}
		now.Hosts, now.Unwanted = before.Hosts, before.Unwanted
		said.SetPeerHosts(now)
		return
	}

	details := make(map[string]*domain.FleetHostDetails)
	if before != nil {
		for i := range before.Hosts {
			details[before.Hosts[i].Revision] = before.Hosts[i].Details
		}
	}
	names := make(map[string]struct{}, len(report.Hosts))
	for i := range report.Hosts {
		host, ok := cleanPeerHost(report.Hosts[i])
		if _, dup := names[host.Name]; !ok || dup {
			// Only until the next report with hosts, as its details are not kept.
			if isPeerRevision(host.Revision) {
				now.Unwanted = append(now.Unwanted, host.Revision)
			}
			continue
		}
		names[host.Name] = struct{}{}
		if host.Details == nil {
			host.Details = details[host.Revision]
		}
		now.Hosts = append(now.Hosts, host)
	}
	said.SetPeerHosts(now)
}

// isPeerRevision keeps out what would not fit into the next question.
func isPeerRevision(revision string) bool {
	return revision != "" && len(revision) <= maxPeerRevision && !strings.ContainsFunc(revision, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'z')
	})
}

// cleanPeerHost bounds what a peer says about a host, or returns ok false if that is of no use.
func cleanPeerHost(host domain.FleetHost) (clean domain.FleetHost, ok bool) {
	host.Name = cleanNote(host.Name)
	if host.Name == "" || !isPeerRevision(host.Revision) {
		return host, false
	}
	host.State = "" // for one that routes by host, which this is not
	host.Type, host.Paused, host.ComingModel = cleanNote(host.Type), cleanNote(host.Paused), cleanNote(host.ComingModel)
	switch domain.EndpointStatus(host.Status) {
	case domain.StatusHealthy, domain.StatusBusy, domain.StatusOffline, domain.StatusWarming, domain.StatusUnhealthy:
	default:
		host.Status = string(domain.StatusUnknown)
	}
	switch host.Lists {
	case "installed", "loaded":
	default:
		host.Lists = ""
	}
	if host.Places != nil {
		host.Places = &domain.EndpointLoad{
			Name: host.Name, Running: within(host.Places.Running, maxPeerCount), Others: within(host.Places.Others, maxPeerCount),
			MaxActive: within(host.Places.MaxActive, maxPeerCount), ReservedSlots: within(host.Places.ReservedSlots, maxPeerCount),
		}
	}
	if host.Recent != nil {
		host.Recent = cleanRecentPerf(host.Recent)
	}
	if share := host.ForYou; share != nil {
		host.ForYou = &domain.FleetShare{
			Free: within(share.Free, maxPeerCount), Places: within(share.Places, maxPeerCount), Queued: within(max(0, share.Queued), maxPeerCount),
			ContextTotal: within(share.ContextTotal, maxPeerContext), ContextActive: within(share.ContextActive, maxPeerContext),
		}
	}
	if host.LoadedModels != nil {
		loaded := make([]domain.LoadedModelStatus, 0, min(len(host.LoadedModels), maxPeerLoaded))
		for _, model := range host.LoadedModels[:min(len(host.LoadedModels), maxPeerLoaded)] {
			if name := cleanNote(model.Model); name != "" {
				loaded = append(loaded, domain.LoadedModelStatus{Model: name, Quant: cleanNote(model.Quant), LoadedSince: model.LoadedSince, InUse: model.InUse})
			}
		}
		host.LoadedModels = loaded
	}
	if host.Details != nil {
		host.Details = &domain.FleetHostDetails{Host: cleanHostStatus(host.Details.Host), Models: cleanPeerModels(host.Details.Models)}
	}
	return host, true
}

// cleanRecentPerf bounds what a peer says of a host's recent speed, the way every other
// number of a report is bounded.
func cleanRecentPerf(perf *domain.RecentPerf) *domain.RecentPerf {
	clean := &domain.RecentPerf{
		WindowS:     within(perf.WindowS, maxPeerSeconds),
		Turns:       within(perf.Turns, maxPeerCount),
		TurnsPerMin: within(perf.TurnsPerMin, maxPeerCount),
	}
	rate := func(value *float64) *float64 {
		if value == nil {
			return nil
		}
		return new(within(*value, maxPeerCount))
	}
	clean.ReadTPS, clean.WriteTPS, clean.TotalWriteTPS = rate(perf.ReadTPS), rate(perf.WriteTPS), rate(perf.TotalWriteTPS)
	if perf.Last != nil {
		known := func(maybe domain.Maybe[float64]) domain.Maybe[float64] {
			if !maybe.Known {
				return maybe
			}
			return domain.Known(within(maybe.Value, maxPeerCount))
		}
		clean.Last = &domain.RecentLast{ReadTPS: known(perf.Last.ReadTPS), WriteTPS: known(perf.Last.WriteTPS), At: perf.Last.At}
	}
	// A last speed is only worth its age: a peer that names a time before this program existed
	// or well after now would make the card read "205000d ago" or "0s ago". The clocks of two
	// machines are never quite the same.
	if clean.Last != nil && (clean.Last.At.Before(earliestPeerTime) || clean.Last.At.After(time.Now().Add(time.Minute))) {
		clean.Last = nil
	}
	return clean
}

func cleanPeerModels(models []domain.FleetHostModel) []domain.FleetHostModel {
	models = models[:min(len(models), domain.MaxFleetHostModels)]
	clean := make([]domain.FleetHostModel, 0, len(models))
	for _, model := range models {
		if model.Model = cleanNote(model.Model); model.Model == "" {
			continue
		}
		for _, text := range []*string{&model.Quant, &model.Family, &model.Params, &model.ActiveParams, &model.Thinking} {
			*text = cleanNote(*text)
		}
		model.Aliases = cleanList(model.Aliases, maxPeerAliases)
		model.ThinkingLevels = cleanList(model.ThinkingLevels, maxThinkingLevels)
		model.Error = cleanLoadError(model.Error)
		model.Size, model.Context, model.Slots = max(0, model.Size), within(model.Context, maxPeerContext), within(model.Slots, maxPeerCount)
		model.ReadTPS, model.WriteTPS = within(model.ReadTPS, maxPeerCount), within(model.WriteTPS, maxPeerCount)
		model.LoadS = within(model.LoadS, maxPeerSeconds)
		clean = append(clean, model)
	}
	return clean
}

func cleanHostStatus(said *domain.HostStatus) *domain.HostStatus {
	if said == nil {
		return nil
	}
	clean := &domain.HostStatus{
		Program: cleanNote(said.Program), Version: cleanNote(said.Version), StartedAt: said.StartedAt, Error: cleanLoadError(said.Error),
	}
	if len(said.PriorityRange) == 2 {
		clean.PriorityRange = said.PriorityRange
	}
	if load := said.Load; load != nil {
		clean.Load = &domain.LoadStatus{Since: load.Since, ETAS: within(load.ETAS, maxPeerSeconds)}
		if load.Share != nil {
			clean.Load.Share = new(within(*load.Share, 1))
		}
	}
	if blocked := said.Blocked; blocked != nil {
		clean.Blocked = &domain.BlockedStatus{Since: blocked.Since, Reason: cleanNote(blocked.Reason)}
	}
	if hardware := said.Hardware; hardware != nil {
		clean.Hardware = &domain.Hardware{RAMTotal: max(0, hardware.RAMTotal), RAMAvailable: max(0, hardware.RAMAvailable)}
		for _, card := range hardware.Cards[:min(len(hardware.Cards), maxPeerCards)] {
			kept := domain.Card{Name: cleanNote(card.Name), Total: max(0, card.Total), Used: max(0, card.Used)}
			if card.Other != nil {
				kept.Other = new(max(0, *card.Other))
			}
			clean.Hardware.Cards = append(clean.Hardware.Cards, kept)
		}
	}
	return clean
}

func cleanLoadError(said *domain.LoadErrorStatus) *domain.LoadErrorStatus {
	if said == nil {
		return nil
	}
	return &domain.LoadErrorStatus{At: said.At, Code: cleanNote(said.Code), Message: cleanNote(said.Message)}
}

func cleanList(texts []string, most int) []string {
	clean := make([]string, 0, min(len(texts), most))
	for _, text := range texts[:min(len(texts), most)] {
		if text = cleanNote(text); text != "" {
			clean = append(clean, text)
		}
	}
	return slices.Clip(clean)
}

func within[T int | int64 | float64](value, most T) T { return min(max(value, 0), most) }
