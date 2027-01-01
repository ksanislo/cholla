package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

// saguaroAliasRefresh is how long the names of a loaded model are remembered.
const saguaroAliasRefresh = time.Minute

// saguaroLoading is the status of a Saguaro whose model is on its way into memory.
const saguaroLoading = "loading"

// saguaroHealth is the part of Saguaro's GET /health that matters for routing. While it
// loads or after a failed load the same body comes with a 503.
type saguaroHealth struct {
	Status string `json:"status"`
	Model  string `json:"model"`
	Quant  string `json:"model_quant"`
	// MaxContext is the longest context it may use, which is no promise that it fits in
	// memory next to the others.
	MaxContext int64 `json:"max_context"`
	Unloaded   bool  `json:"unloaded"`
	// Unbacked is set when it knows that MaxContext does not fit in its memory.
	Unbacked bool `json:"context_unbacked"`
}

// parseSaguaroHealth also tells a Saguaro from whatever else might answer on that path,
// such as a proxy's own error page or a plain "OK".
func parseSaguaroHealth(status int, body []byte) (saguaroHealth, error) {
	var health saguaroHealth
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		return health, fmt.Errorf("unexpected status %d", status)
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return health, fmt.Errorf("invalid response: %w", err)
	}
	if health.Status == "" {
		return health, errors.New("response has no status")
	}
	if status == http.StatusServiceUnavailable && health.Status == "ok" {
		return health, errors.New("unexpected status 503")
	}
	return health, nil
}

// pollSaguaro reads what a Saguaro is doing. Only reading endpoints are used: its idle
// timer restarts on generation alone, so watching it does not keep a model loaded.
func (p *LoadedModelsPoller) pollSaguaro(ctx context.Context, endpoint *domain.Endpoint, asOf time.Time) error {
	own := p.ownRequests(endpoint.URLString)
	capacity, err := p.readCapacity(endpoint.URLString, func() (*pollReply, error) {
		return p.getURL(ctx, endpoint, util.ResolveURLPath(endpoint.URLString, capacityPath))
	})
	if err != nil {
		return err
	}
	var report slotReport
	var model string
	var loaded bool
	if capacity != nil {
		report, model, loaded = capacity.report(asOf), capacity.Model, capacity.State == capacityReady
	} else if report, model, loaded, err = p.olderSaguaro(ctx, endpoint); err != nil {
		return err
	}

	state := domain.BackendState{At: time.Now(), Paused: report.paused, Coming: report.coming}
	version := ""
	if capacity == nil {
		state.Runs = model
		noteNewModel(endpoint, model, loaded)
	}
	if capacity != nil {
		version = cleanNote(capacity.Version.or(""))
		capacity.describe(&state)
		noteNewError(endpoint, state.Error)
		p.pollChats(ctx, endpoint, capacity, asOf)
	}
	endpoint.Availability.SetVersion(version)
	cardsTaken := p.cardsTaken(endpoint, state.Hardware, asOf)
	if state.Paused != "" {
		// Loading, switching or failed: requests get a 503 until it is over.
		endpoint.Availability.SetBackend(state)
		return nil
	}

	var names []string
	if model != "" && (loaded || capacity != nil) {
		// The list of installed models may know other names than the plain one.
		names = slices.Clone(p.saguaroNames(ctx, endpoint, model))
		for _, alias := range endpoint.Availability.ModelNames().AliasesOf(model) {
			if !slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, alias) }) {
				names = append(names, alias)
			}
		}
	}
	if loaded && report.traits.Quant == "" {
		report.traits.Quant = p.healthQuant(ctx, endpoint, model)
	}
	state.ContextUse, state.ContextsUnproven = report.use, report.unproven
	state.AllSlots = report.all
	state.Running, state.Queued, state.IdleSince = report.busy, report.queued, report.idleSince
	state.Slots, state.Contexts = make(map[string]int64, len(names)), make(map[string]int64, len(names))
	state.Traits = make(map[string]domain.ModelTraits, len(names))
	for _, name := range names {
		name = strings.ToLower(name)
		if loaded {
			state.Loaded = append(state.Loaded, name)
		}
		state.Traits[name] = report.traits
		// These hold for a model that is not loaded too, once it is.
		if report.total > 0 {
			state.Slots[name] = report.total
		}
		if report.context > 0 {
			state.Contexts[name] = report.context
		}
	}
	if loaded {
		p.sink.SetLoaded(endpoint.URLString, names, asOf)
	} else {
		p.sink.SetLoaded(endpoint.URLString, nil, asOf)
	}
	state.Others, state.OthersKnown = p.othersOf(endpoint, report.busy+report.waiting, own, asOf), report.counted
	if (capacity == nil || !capacity.expiry(&state)) && len(state.Loaded) > 0 && endpoint.Availability.OnlyWhenLoaded() {
		p.readSaguaroExpiry(ctx, endpoint, &state)
	}
	if cardsTaken {
		// Only now: what the host says about itself still counts for what it is running.
		state.Paused = domain.PausedForCards
	}
	endpoint.Availability.SetBackend(state)
	return nil
}

// noteNewModel asks for a new list from a Saguaro that lists only what it has loaded, when that
// has changed. While it starts, the list lacks the model or its aliases.
func noteNewModel(endpoint *domain.Endpoint, model string, loaded bool) {
	last := endpoint.Availability.Report()
	if last == nil || last.Runs != model || (loaded && len(last.Loaded) == 0) {
		endpoint.Availability.WantListing()
	}
}

// noteNewError asks for a new list of models when a load has failed or worked since the last
// report, because only the list says for certain which model that was.
func noteNewError(endpoint *domain.Endpoint, failed *domain.LoadError) {
	last := endpoint.Availability.Report()
	if last == nil {
		return
	}
	// The time comes with a moved clock, which makes it jump by a second now and then.
	if (last.Error == nil) != (failed == nil) || (failed != nil && failed.At.Sub(last.Error.At).Abs() > 2*clockTolerance) {
		endpoint.Availability.WantListing()
	}
}

// olderSaguaro puts together what a Saguaro without /capacity says about its model.
func (p *LoadedModelsPoller) olderSaguaro(ctx context.Context, endpoint *domain.Endpoint) (report slotReport, model string, loaded bool, err error) {
	body, status, err := p.get(ctx, endpoint)
	if err != nil {
		return report, "", false, err
	}
	health, err := parseSaguaroHealth(status, body)
	if err != nil {
		return report, "", false, err
	}
	if health.Status != "ok" {
		report.paused = health.Status
		if health.Status == domain.PausedFailed {
			report.coming = health.Model // what it could not load
		}
		return report, health.Model, false, nil
	}
	report, answered := p.readSlots(ctx, endpoint)
	if report.context == 0 {
		report.context = health.MaxContext
	}
	report.unproven, report.traits.Quant = health.Unbacked, health.Quant
	// No slots at all means that its engine is not running.
	return report, health.Model, health.Model != "" && !health.Unloaded && (!answered || report.total > 0), nil
}

// healthQuant returns the format of the loaded model from /health, for a Saguaro that does
// not give it with its capacity. It is only shown, so asking now and then is enough.
func (p *LoadedModelsPoller) healthQuant(ctx context.Context, endpoint *domain.Endpoint, model string) string {
	type answer struct {
		at    time.Time
		model string
		quant string
	}
	if cached, ok := p.quants.Load(endpoint.URLString); ok {
		if known, ok := cached.(answer); ok && known.model == model && time.Since(known.at) < saguaroAliasRefresh {
			return known.quant
		}
	}
	quant := ""
	if got, err := p.getURL(ctx, endpoint, util.ResolveURLPath(endpoint.URLString, "/health")); err == nil {
		if health, parseErr := parseSaguaroHealth(got.status, got.body); parseErr == nil && health.Model == model {
			quant = health.Quant
		}
	}
	p.quants.Store(endpoint.URLString, answer{at: time.Now(), model: model, quant: quant})
	return quant
}

// saguaroNames returns every name for the loaded model. Saguaro lists its aliases as
// models of their own, and the one model it runs answers to all of them.
func (p *LoadedModelsPoller) saguaroNames(ctx context.Context, endpoint *domain.Endpoint, model string) []string {
	type names struct {
		at    time.Time
		model string
		all   []string
	}
	if cached, ok := p.aliases.Load(endpoint.URLString); ok {
		if known, ok := cached.(names); ok && known.model == model && time.Since(known.at) < saguaroAliasRefresh {
			return known.all
		}
	}
	all := []string{model}
	got, err := p.getURL(ctx, endpoint, util.ResolveURLPath(endpoint.URLString, "/v1/models"))
	if err != nil || got.status != http.StatusOK {
		return all // asked again at the next poll
	}
	var listing struct {
		Data []struct {
			ID      string `json:"id"`
			AliasOf string `json:"alias_of"`
		} `json:"data"`
	}
	if json.Unmarshal(got.body, &listing) != nil {
		return all
	}
	for _, entry := range listing.Data {
		if entry.AliasOf == model && !standsForAny(entry.ID) && !slices.Contains(all, entry.ID) {
			all = append(all, entry.ID)
		}
	}
	p.aliases.Store(endpoint.URLString, names{at: time.Now(), model: model, all: all})
	return all
}

// readSaguaroExpiry adds when the model will be unloaded, from GET /api/ps. Where that is
// switched off, which is a 404, idle_unload is used instead. With no answer the model may
// already be on its way out, so it does not count as loaded.
func (p *LoadedModelsPoller) readSaguaroExpiry(ctx context.Context, endpoint *domain.Endpoint, state *domain.BackendState) {
	got, err := p.getURL(ctx, endpoint, util.ResolveURLPath(endpoint.URLString, "/api/ps"))
	if err == nil && got.status == http.StatusNotFound {
		return
	}
	if err != nil || got.status != http.StatusOK {
		state.Loaded = nil
		return
	}
	var listing struct {
		Models *[]struct {
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	if json.Unmarshal(got.body, &listing) != nil || listing.Models == nil || len(*listing.Models) == 0 {
		// An empty list means that its weights are still being read.
		state.Loaded = nil
		return
	}
	expires := (*listing.Models)[0].ExpiresAt
	if expires.Year() <= 1 {
		state.StaysLoaded = true
		return
	}
	// By the backend's own clock, which may be off by more than the margin allows for.
	if date, dateErr := http.ParseTime(got.header.Get("Date")); dateErr == nil {
		expires = time.Now().Add(expires.Sub(date))
	}
	state.UnloadsAt = expires
}

// addSlots reads the endpoint's own slot list, if it has one, for what the state lacks.
func (p *LoadedModelsPoller) addSlots(ctx context.Context, endpoint *domain.Endpoint, asOf time.Time, state *domain.BackendState) {
	own := p.ownRequests(endpoint.URLString)
	report, answered := p.readSlots(ctx, endpoint)
	if !answered {
		return
	}
	state.Others, state.OthersKnown = p.othersOf(endpoint, report.busy, own, asOf), true
	state.Slots = make(map[string]int64, len(state.Loaded))
	if report.total > 0 {
		for _, model := range state.Loaded {
			state.Slots[model] = report.total
		}
	}
}

// pollServer reads a server that has slots_url alone, such as llama.cpp's own. One that
// lists its slots has its model loaded, and never another.
func (p *LoadedModelsPoller) pollServer(ctx context.Context, endpoint *domain.Endpoint, asOf time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, loadedModelsTimeout)
	defer cancel()
	own := p.ownRequests(endpoint.URLString)
	report, answered := p.readSlots(ctx, endpoint)
	if !answered {
		return errors.New("no usable answer from slots_url")
	}
	names := p.serverModels(ctx, endpoint)
	if len(names) == 0 {
		return errors.New("the server does not say which model it has")
	}
	p.sink.SetLoaded(endpoint.URLString, names, asOf)
	state := domain.BackendState{
		At: time.Now(), Others: p.othersOf(endpoint, report.busy, own, asOf), OthersKnown: true,
		Slots: make(map[string]int64, len(names)), Contexts: make(map[string]int64, len(names)),
	}
	for _, name := range names {
		name = strings.ToLower(name)
		state.Loaded = append(state.Loaded, name)
		state.Slots[name], state.Contexts[name] = report.total, report.context
	}
	endpoint.Availability.SetBackend(state)
	return nil
}

// serverModels returns the names of the one model that a server has.
func (p *LoadedModelsPoller) serverModels(ctx context.Context, endpoint *domain.Endpoint) []string {
	type names struct {
		at  time.Time
		all []string
	}
	cached, _ := p.served.Load(endpoint.URLString)
	known, _ := cached.(names)
	if time.Since(known.at) < saguaroAliasRefresh {
		return known.all
	}
	got, err := p.getURL(ctx, endpoint, util.ResolveURLPath(endpoint.URLString, "/v1/models"))
	if err != nil || got.status != http.StatusOK {
		return known.all
	}
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(got.body, &listing) != nil {
		return known.all
	}
	var all []string
	for _, entry := range listing.Data {
		if entry.ID != "" {
			all = append(all, entry.ID)
		}
	}
	p.served.Store(endpoint.URLString, names{at: time.Now(), all: all})
	return all
}

// othersOf returns how many of the requests there are not for this Olla's own requests.
//
// Own requests are counted before and after, and the larger number is taken off: one that
// started or ended in between is then never mistaken for somebody else's.
func (p *LoadedModelsPoller) othersOf(endpoint *domain.Endpoint, busy, ownBefore int64, asOf time.Time) int64 {
	if busy > 0 {
		endpoint.Availability.NoteActive(asOf)
	}
	return max(0, busy-max(ownBefore, p.ownRequests(endpoint.URLString)))
}

// readSlots reads the endpoint's slots_url. answered is false if it has none or gives no
// usable answer.
func (p *LoadedModelsPoller) readSlots(ctx context.Context, endpoint *domain.Endpoint) (report slotReport, answered bool) {
	if endpoint.SlotsURLString == "" {
		return slotReport{}, false
	}
	got, err := p.getURL(ctx, endpoint, endpoint.SlotsURLString)
	if err != nil || got.status != http.StatusOK {
		return slotReport{}, false
	}
	report, err = parseSlots(got.body)
	return report, err == nil
}

// logPauses logs each endpoint that was paused or resumed since the last time.
func (p *LoadedModelsPoller) logPauses(ctx context.Context) {
	endpoints, err := p.repo.GetAll(ctx)
	if err != nil {
		return
	}
	for _, endpoint := range endpoints {
		why, holds := endpoint.Availability.Paused(), endpoint.Availability.Holds()
		// One hold taking over from another is a change too, so compare them all.
		now := why
		var details strings.Builder
		for _, hold := range holds {
			details.WriteString("\n" + hold.Path + " " + hold.Note)
		}
		now += details.String()
		if now == p.paused[endpoint.URLString] {
			continue
		}
		p.paused[endpoint.URLString] = now
		if why == "" {
			p.logger.Info("Endpoint takes requests again", "endpoint", endpoint.Name)
			continue
		}
		fields := []any{"endpoint", endpoint.Name, "reason", why}
		// Not compared above, because its text may have a number in it that keeps changing.
		if report := endpoint.Availability.Report(); why == domain.PausedBlocked && report != nil && report.Blocked != nil {
			fields = append(fields, "message", report.Blocked.Reason)
		}
		for _, hold := range holds {
			fields = append(fields, "hold", hold.Path, "note", hold.Note)
			if !hold.Since.IsZero() {
				fields = append(fields, "held_for", time.Since(hold.Since).Round(time.Second).String())
			}
		}
		p.logger.Warn("Endpoint paused, sending it no new requests", fields...)
	}
}
