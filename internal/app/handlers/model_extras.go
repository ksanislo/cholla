package handlers

import (
	"context"
	"hash"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/thushan/olla/internal/adapter/unifier"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/pkg/format"
)

// What a host has of a model.
const (
	modelLoaded    = "loaded"
	modelInstalled = "installed"
	modelLoading   = "loading"
	modelOffline   = "offline"
)

// ModelExtras is what the dashboard shows of a model beyond what discovery finds. A client
// gets no more of it than what the name of the model says.
type ModelExtras struct {
	// Images is whether any host reads pictures with it, or nil if none says.
	Images *bool `json:"images,omitempty"`
	// ActiveParams is how many of the parameters are used for each token.
	ActiveParams string `json:"active_params,omitempty"`
	// Guessed lists the fields that come from the model's name, because no host gave them.
	Guessed []string `json:"guessed,omitempty"`
	// Tasks lists the tasks of the ranking that the model may answer.
	Tasks []string `json:"tasks,omitempty"`
	// Hosts is in the order of endpoints.
	Hosts []ModelHost `json:"hosts,omitempty"`
	// Level is the model's place in the ranking, 1 for the best.
	Level int `json:"level,omitempty"`
}

// ModelHost is what one endpoint says about a model.
type ModelHost struct {
	Images *bool  `json:"images,omitempty"`
	Name   string `json:"name"`
	ID     string `json:"id"`
	// State is empty if the endpoint does not say what it has loaded.
	State string `json:"state,omitempty"`
	// Paused is why the endpoint takes no new requests, if it does not.
	Paused string `json:"paused,omitempty"`
	Quant  string `json:"quant,omitempty"`
	domain.ModelAbilities
	Context int64   `json:"context,omitempty"`
	Slots   int64   `json:"slots,omitempty"`
	LoadS   float64 `json:"load_s,omitempty"`
	// LoadFailed is set for a while after the endpoint could not load it.
	LoadFailed bool `json:"load_failed,omitempty"`
}

// addModelExtras adds what the hosts report, then what the names suggest.
func (a *Application) addModelExtras(ctx context.Context, models []ModelSummary, endpoints []*domain.Endpoint, endpointIDs map[string]string, behind []behindHost) {
	if domain.ClientFrom(ctx) == nil {
		byID := make(map[string]*domain.Endpoint, len(endpoints))
		loaded := make(map[string]loadedOn, len(endpoints))
		for _, endpoint := range endpoints {
			id := endpointIDs[endpoint.URLString]
			byID[id], loaded[id] = endpoint, a.loadedOn(endpoint)
		}
		quality := a.naming(ctx).quality
		for i := range models {
			addHosts(&models[i], byID, loaded)
			addBehind(&models[i], behind)
			quality.addLevel(&models[i], models[i].Name)
		}
	}
	for i := range models {
		guessFromName(&models[i])
	}
}

// loadedOn holds the models that an endpoint has loaded, in lower case.
type loadedOn struct {
	models map[string]struct{}
	known  bool
}

func (a *Application) loadedOn(endpoint *domain.Endpoint) loadedOn {
	on := loadedOn{models: make(map[string]struct{}), known: endpoint.Availability.ListsInstalled()}
	if a.modelsOnFn == nil {
		return on
	}
	models := a.modelsOnFn(endpoint)
	on.known = on.known || models != nil
	for i := range models {
		on.models[strings.ToLower(models[i].Model)] = struct{}{}
	}
	return on
}

func (l loadedOn) state(endpoint *domain.Endpoint, model string) string {
	_, loaded := l.models[strings.ToLower(model)]
	switch {
	case strings.EqualFold(endpoint.Availability.Coming(), model):
		return modelLoading // its port may be closed meanwhile
	case endpoint.Status != domain.StatusHealthy:
		return modelOffline
	case loaded:
		return modelLoaded
	case l.known:
		return modelInstalled
	}
	return ""
}

func addHosts(model *ModelSummary, byID map[string]*domain.Endpoint, loaded map[string]loadedOn) {
	var quants []string
	for i, id := range model.EndpointIDs {
		endpoint := byID[id]
		if endpoint == nil {
			continue
		}
		about := endpoint.Availability.About(model.Name)
		host := ModelHost{
			ModelAbilities: abilitiesOf(&about.ModelTraits),
			Name:           model.Endpoints[i], ID: id, State: loaded[id].state(endpoint, model.Name), Paused: endpoint.Availability.Paused(),
			// What the host last said, even one that is off and has not been asked since this
			// start. It is shown and nothing else reads it.
			Images: about.Images, Quant: endpoint.Availability.ShownQuant(model.Name), Context: endpoint.Availability.ShownContext(model.Name),
			Slots: about.Slots, LoadS: about.LoadTime.Seconds(), LoadFailed: about.LoadFailed,
		}
		if limit := endpoint.ContextSize; limit > 0 && (host.Context == 0 || limit < host.Context) {
			host.Context = limit
		}
		model.Hosts = append(model.Hosts, host)

		if host.Images != nil && (model.Images == nil || *host.Images) {
			model.Images = host.Images
		}
		if host.Quant != "" && !slices.Contains(quants, host.Quant) {
			quants = append(quants, host.Quant)
		}
		if model.Params == "" {
			model.Params = about.Params
		}
		if model.ActiveParams == "" {
			model.ActiveParams = about.ActiveParams
		}
		if model.Family == "" {
			model.Family = about.Family
		}
		if model.Size == "" && about.Size > 0 {
			model.Size = format.Bytes(uint64(about.Size))
		}
	}
	if model.Quant == "" {
		slices.Sort(quants)
		model.Quant = strings.Join(quants, ", ")
	}
	if model.Images == nil && slices.Contains(model.Capabilities, "vision") {
		yes := true
		model.Images = &yes
	}
}

// addLevel says where the ranking has the model under name. A nil ranking has nothing.
func (q *qualityRanking) addLevel(model *ModelSummary, name string) {
	if q == nil {
		return
	}
	key := config.QualityModelKey(name)
	if rank, ranked := q.modelRank[key]; ranked {
		model.Level = rank + 1
	}
	for _, task := range slices.Sorted(maps.Keys(q.ranking.Tasks)) {
		rule := q.rules[task]
		if rule != nil && slices.ContainsFunc(rule.Models, func(m string) bool { return config.QualityModelKey(m) == key }) {
			model.Tasks = append(model.Tasks, task)
		}
	}
}

// guessFromName fills in what is still missing, and says so. The size is never guessed.
func guessFromName(model *ModelSummary) {
	traits := unifier.TraitsFromName(model.Name)
	guess := func(field string, value *string, guessed string) {
		if *value == "" && guessed != "" {
			*value = guessed
			model.Guessed = append(model.Guessed, field)
		}
	}
	guess("family", &model.Family, traits.Family)
	guess("params", &model.Params, traits.Params)
	guess("active_params", &model.ActiveParams, traits.ActiveParams)
	guess("quant", &model.Quant, traits.Quant)
}

func hashModelExtras(h hash.Hash, extras *ModelExtras) {
	hashBool := func(value *bool) {
		if value == nil {
			hashEtagString(h, "")
			return
		}
		hashEtagString(h, strconv.FormatBool(*value))
	}
	hashBool(extras.Images)
	hashEtagString(h, extras.ActiveParams)
	hashEtagStringSlice(h, extras.Guessed)
	hashEtagStringSlice(h, extras.Tasks)
	hashEtagInt64(h, int64(extras.Level))
	for i := range extras.Hosts {
		host := &extras.Hosts[i]
		hashBool(host.Images)
		hashReport(h, host.ModelAbilities)
		for _, text := range []string{host.Name, host.ID, host.State, host.Paused, host.Quant, strconv.FormatBool(host.LoadFailed)} {
			hashEtagString(h, text)
		}
		hashEtagInt64(h, host.Context)
		hashEtagInt64(h, host.Slots)
		hashEtagInt64(h, int64(host.LoadS*1000))
	}
}
