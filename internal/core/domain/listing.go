package domain

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// SetKeptAway records the listed models that the endpoint's model_filter keeps from requests.
func (a *Availability) SetKeptAway(models []*ModelInfo) {
	if a != nil {
		a.keptAway.Store(&models)
	}
}

// KeptAway returns the models that the backend has and that requests may not use there.
func (a *Availability) KeptAway() []*ModelInfo {
	if a == nil {
		return nil
	}
	if models := a.keptAway.Load(); models != nil {
		return *models
	}
	return nil
}

// SetLeftOut records what a peer lists under names that mean something else here, so that it
// is not asked for them.
func (a *Availability) SetLeftOut(models []*ModelInfo) {
	if a != nil {
		a.leftOut.Store(&models)
	}
}

// LeftOut returns what SetLeftOut was last given.
func (a *Availability) LeftOut() []*ModelInfo {
	if a == nil {
		return nil
	}
	if models := a.leftOut.Load(); models != nil {
		return *models
	}
	return nil
}

// SetTaskNames records which of the names that a peer lists stand for a task or a class of
// models, and are no models themselves.
func (a *Availability) SetTaskNames(names []string) {
	if a == nil {
		return
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[strings.ToLower(name)] = struct{}{}
	}
	a.taskNames.Store(&set)
}

// IsTaskName reports whether a peer lists name without it being a model.
func (a *Availability) IsTaskName(name string) bool {
	if a == nil {
		return false
	}
	set := a.taskNames.Load()
	if set == nil {
		return false
	}
	_, ok := (*set)[strings.ToLower(name)]
	return ok
}

// ModelNames knows a backend's models by all of their names. It is made once for many
// questions, since each answer would otherwise take a look at every alias.
type ModelNames struct {
	own     map[string]string   // by alias or lower-cased model name
	aliases map[string][]string // by model, all in lower case
}

// ModelNames returns the names that the backend has for its models now. The table is
// folded once when the listing is set, in SetInstalled and KeepInstalled, so that the
// request path looks a name up and does not build the maps again per attempt.
func (a *Availability) ModelNames() ModelNames {
	if a == nil {
		return ModelNames{}
	}
	if names := a.names.Load(); names != nil {
		return *names
	}
	return ModelNames{}
}

// namesOf folds one listing of the backend's models into the table. Two listed names that
// differ only by case fold to no spelling, so each stays as it was asked: there is no way
// to tell which of them a name in another case stands for.
func namesOf(models []InstalledModel, known map[string]string) ModelNames {
	var names ModelNames
	if len(known) == 0 && len(models) == 0 {
		return names
	}
	entries := make([]nameEntry, 0, len(models))
	for i := range models {
		entries = append(entries, nameEntry{strings.ToLower(models[i].Name), models[i].Name})
	}
	spelling := foldOwn(entries)
	size := len(spelling) + len(known)
	// A model's own name stands in the map too, under the lower case it is looked up by, so
	// that a request under another case finds the spelling the backend lists for it.
	names.own = make(map[string]string, size)
	maps.Copy(names.own, spelling)
	if len(known) > 0 {
		names.aliases = make(map[string][]string, len(known))
		for alias, model := range known {
			names.own[alias] = cmp.Or(spelling[model], model)
			names.aliases[model] = append(names.aliases[model], alias)
		}
	}
	for _, aliases := range names.aliases {
		slices.Sort(aliases)
	}
	return names
}

// Of returns the backend's own name for the model that name is another name for, which is
// mostly name itself.
func (n ModelNames) Of(name string) string {
	return cmp.Or(n.own[strings.ToLower(name)], name)
}

// AliasesOf returns the other names, in lower case, that the backend takes for model.
func (n ModelNames) AliasesOf(model string) []string {
	return n.aliases[strings.ToLower(model)]
}

// nameEntry is one name of one model as a listing or a report gives it: the name in lower
// case, which is how it is looked up, and the spelling the host has for the model.
type nameEntry struct {
	key      string
	spelling string
}

// foldOwn folds names into the one spelling each stands for. Two different spellings that
// come to the same name in lower case fold to no spelling at all: there is no way to tell
// which of them a name in another case stands for, so both stay as they were asked.
func foldOwn(entries []nameEntry) map[string]string {
	own := make(map[string]string, len(entries))
	twice := make(map[string]struct{})
	for _, entry := range entries {
		if _, bad := twice[entry.key]; bad {
			continue
		}
		if before, seen := own[entry.key]; seen && before != entry.spelling {
			twice[entry.key] = struct{}{}
			delete(own, entry.key)
			continue
		}
		own[entry.key] = entry.spelling
	}
	for key := range twice {
		delete(own, key)
	}
	return own
}

// peerNames is what a peer's report lists about the models of its hosts, by every name.
// It is made once when the report is stored, so that the name of an answer is folded
// without walking the report again per answer.
type peerNames struct {
	// all covers the names of every host of the report.
	all map[string]string
	// hosts covers the names of each host that names any model, by the name of the host.
	hosts map[string]map[string]string
}

// PeerNames returns the names that a peer's report lists for its models, in the spellings
// its hosts have for them. behind is the machine that answered, when the peer says which:
// the names of that host are used, and those of all the hosts when it is not known or names
// no model. The result is empty when the peer says nothing about its hosts, so Of leaves a
// name as it is.
func (a *Availability) PeerNames(behind string) ModelNames {
	if a == nil {
		return ModelNames{}
	}
	table := a.peerNames.Load()
	if table == nil {
		return ModelNames{}
	}
	if behind != "" {
		if own, ok := table.hosts[behind]; ok {
			return ModelNames{own: own}
		}
	}
	return ModelNames{own: table.all}
}

// peerNamesOf folds what a peer's report says about its hosts' models. It is nil when the
// report names no host or no model, so that the name of an answer stays as it was given.
func peerNamesOf(said *PeerHosts) *peerNames {
	if said == nil || len(said.Hosts) == 0 {
		return nil
	}
	table := &peerNames{hosts: make(map[string]map[string]string)}
	var all []nameEntry
	for i := range said.Hosts {
		entries := hostNames(&said.Hosts[i])
		if len(entries) == 0 {
			continue
		}
		table.hosts[said.Hosts[i].Name] = foldOwn(entries)
		all = append(all, entries...)
	}
	if len(table.hosts) == 0 {
		return nil
	}
	// Two hosts that spell one model differently leave it to the table of the host that
	// answered, so the whole report folds only what its hosts agree on.
	table.all = foldOwn(all)
	return table
}

// hostNames lists every name the report gives for the models of one host: those the host
// lists, with their aliases, and those it says it has loaded, since the model of an answer
// is one that had been loaded there.
func hostNames(host *FleetHost) []nameEntry {
	var entries []nameEntry
	if host.Details != nil {
		for j := range host.Details.Models {
			model := &host.Details.Models[j]
			if model.Model == "" {
				continue
			}
			entries = append(entries, nameEntry{strings.ToLower(model.Model), model.Model})
			for _, alias := range model.Aliases {
				if alias != "" {
					entries = append(entries, nameEntry{strings.ToLower(alias), model.Model})
				}
			}
		}
	}
	for j := range host.LoadedModels {
		if name := host.LoadedModels[j].Model; name != "" {
			entries = append(entries, nameEntry{strings.ToLower(name), name})
		}
	}
	return entries
}

// ModelRoom is what is known of the places for one model on one endpoint.
type ModelRoom struct {
	// Loaded is whether a peer has it loaded somewhere. It is nil for other endpoints, and
	// for a peer that does not say.
	Loaded *bool
	// Free is how many requests it could take now where it is loaded, nil if there is no
	// limit or it is not known.
	Free *int64
}
