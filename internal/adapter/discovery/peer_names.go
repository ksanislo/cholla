package discovery

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// maxHeldNames bounds how many names of one peer are remembered as warned about, since the
// peer chooses them.
const maxHeldNames = 256

// NameUseFn says what a name means here, apart from the models that hosts have.
type NameUseFn func(name string) domain.NameUse

// listings holds what every endpoint lists, so that it can be decided again which of a peer's
// names count when the names here or the models of another endpoint change.
type listings struct {
	useOf  NameUseFn // nil until it is known
	byURL  map[string]*listing
	warned map[string]map[string]struct{} // names by endpoint URL
	mu     sync.Mutex
}

type listing struct {
	endpoint *domain.Endpoint
	models   []*domain.ModelInfo
	// offered is what the registry was last given.
	offered []string
}

// markNamesOnly notes which names of a peer's report are aliases, tasks or levels there. A peer
// that does not say so only lists models.
func markNamesOnly(endpoint *domain.Endpoint, models []*domain.ModelInfo, body []byte) {
	if !endpoint.Peer {
		return
	}
	kinds := make(map[string]string)
	gjson.GetBytes(body, "data").ForEach(func(_, entry gjson.Result) bool {
		kinds[entry.Get("id").String()] = entry.Get("kind").String()
		return true
	})
	for _, model := range models {
		kind := kinds[model.Name]
		model.NameOnly = kind != "" && kind != domain.FleetKindModel
	}
}

// SetOwnNames says which names have a meaning here, and applies that to what peers offer. Call
// it again whenever the names change.
func (s *ModelDiscoveryService) SetOwnNames(ctx context.Context, useOf NameUseFn) {
	s.listings.mu.Lock()
	defer s.listings.mu.Unlock()
	s.listings.useOf = useOf
	s.settlePeers(ctx, s.modelOwners(), "")
}

// register gives the registry what endpoint lists, without the names of a peer that mean
// something else here. Its models may in turn take a name from a peer.
func (s *ModelDiscoveryService) register(ctx context.Context, endpoint *domain.Endpoint, models []*domain.ModelInfo) error {
	s.listings.mu.Lock()
	defer s.listings.mu.Unlock()
	if endpoint.Availability.Removed() {
		return nil // while its list was being read
	}
	if s.listings.byURL == nil {
		s.listings.byURL = make(map[string]*listing)
	}
	l := &listing{endpoint: endpoint, models: models}
	s.listings.byURL[endpoint.URLString] = l
	owners := s.modelOwners()
	if err := s.offer(ctx, l, s.usable(l, owners)); err != nil {
		return err
	}
	s.settlePeers(ctx, owners, endpoint.URLString)
	return nil
}

// lastListed returns what endpoint listed before.
func (s *ModelDiscoveryService) lastListed(endpoint *domain.Endpoint) []*domain.ModelInfo {
	s.listings.mu.Lock()
	defer s.listings.mu.Unlock()
	if l := s.listings.byURL[endpoint.URLString]; l != nil {
		return l.models
	}
	return nil
}

// settlePeers decides again about the names of all peers but the one at except.
func (s *ModelDiscoveryService) settlePeers(ctx context.Context, owners map[string]owner, except string) {
	for url, l := range s.listings.byURL {
		if !l.endpoint.Peer || url == except {
			continue
		}
		models := s.usable(l, owners)
		if slices.Equal(namesOf(models), l.offered) {
			continue
		}
		if err := s.offer(ctx, l, models); err != nil {
			s.logger.ErrorWithEndpoint("Failed to register discovered models", l.endpoint.Name, "error", err)
		}
	}
}

// offer replaces what the registry has for an endpoint. Registries that take the endpoint
// object also learn its type, which scopes per-platform name rules such as Ollama's default tag.
func (s *ModelDiscoveryService) offer(ctx context.Context, l *listing, models []*domain.ModelInfo) error {
	var err error
	if registrar, ok := s.modelRegistry.(endpointModelRegistrar); ok {
		err = registrar.RegisterModelsWithEndpoint(ctx, l.endpoint, models)
	} else {
		err = s.modelRegistry.RegisterModels(ctx, l.endpoint.URLString, models)
	}
	if err != nil {
		return fmt.Errorf("failed to register models: %w", err)
	}
	l.offered = namesOf(models)
	return nil
}

func namesOf(models []*domain.ModelInfo) []string {
	names := make([]string, 0, len(models))
	for _, model := range models {
		names = append(names, model.Name)
	}
	return names
}

// usable leaves out the names of a peer that mean something else here: what the config and the
// ranking file define, and for a name that is no model there, a model of another endpoint. Only
// a model of an own host keeps a pattern here from covering a peer's model.
func (s *ModelDiscoveryService) usable(l *listing, owners map[string]owner) []*domain.ModelInfo {
	if !l.endpoint.Peer {
		return l.models
	}
	var held, renamed, listed []string
	var leftOut []*domain.ModelInfo
	kept := make([]*domain.ModelInfo, 0, len(l.models))
	for _, model := range l.models {
		use := domain.NameUnused
		if s.listings.useOf != nil {
			use = s.listings.useOf(model.Name)
		}
		here, elsewhere := owners[config.QualityModelKey(model.Name)].besides(l)
		var ours, isModel bool
		switch use {
		case domain.NameDefined:
			ours = true
		case domain.NameListed:
			ours = model.NameOnly
		case domain.NameRanked:
			ours, isModel = model.NameOnly, true
		case domain.NamePattern:
			ours, isModel = model.NameOnly || !here, elsewhere
		case domain.NameUnused:
			ours, isModel = model.NameOnly && elsewhere, elsewhere
		}
		if !ours {
			kept = append(kept, model)
			continue
		}
		leftOut = append(leftOut, model)
		if use == domain.NameListed {
			listed = append(listed, model.Name)
			continue
		}
		held = append(held, model.Name)
		if isModel && model.NameOnly {
			renamed = append(renamed, model.Name)
		}
	}
	l.endpoint.Availability.SetLeftOut(leftOut)
	if s.listings.useOf != nil {
		// Before the names here are known, it would be the wrong reason that is given once.
		s.warnHeld(l.endpoint, held, renamed)
		if news := s.untold(l.endpoint, listed); len(news) > 0 {
			s.logger.Info("A peer has names that aliases here list as well, so it is only asked for the other models of those aliases",
				"peer", l.endpoint.Name, "names", cleanNames(news))
		}
	}
	return kept
}

// owner says who has a model.
type owner struct {
	peer *listing // nil without one
	here bool     // an own host has it
	many bool     // more than one peer has it
}

// besides reports whether an own host has the model, and whether any endpoint but peer has.
func (o owner) besides(peer *listing) (here, elsewhere bool) {
	return o.here, o.here || o.many || (o.peer != nil && o.peer != peer)
}

// modelOwners collects who has which model. It is made once for each time that the names of
// peers are settled, as looking through all lists for each name takes seconds with many names.
func (s *ModelDiscoveryService) modelOwners() map[string]owner {
	owners := make(map[string]owner)
	for _, l := range s.listings.byURL {
		for _, model := range l.models {
			if model.NameOnly {
				continue
			}
			key := config.QualityModelKey(model.Name)
			o := owners[key]
			switch {
			case !l.endpoint.Peer:
				o.here = true
			case o.peer == nil:
				o.peer = l
			case o.peer != l:
				o.many = true
			}
			owners[key] = o
		}
	}
	return owners
}

// untold returns those of a peer's names that the log has not mentioned yet, and remembers them.
func (s *ModelDiscoveryService) untold(peer *domain.Endpoint, names []string) []string {
	known := s.listings.warned[peer.URLString]
	if known == nil {
		known = make(map[string]struct{})
		if s.listings.warned == nil {
			s.listings.warned = make(map[string]map[string]struct{})
		}
		s.listings.warned[peer.URLString] = known
	}
	var news []string
	for _, name := range names {
		if _, told := known[name]; told || len(known) >= maxHeldNames {
			continue
		}
		known[name] = struct{}{}
		news = append(news, name)
	}
	return news
}

func cleanNames(names []string) string {
	clean := make([]string, 0, len(names))
	for _, name := range names {
		clean = append(clean, cleanNote(name))
	}
	return strings.Join(clean, ", ")
}

// warnHeld names each held back name once, however often the peer lists it. Those in renamed are
// models here. The peer may well have the same model under another name, which it does not tell.
func (s *ModelDiscoveryService) warnHeld(peer *domain.Endpoint, names, renamed []string) {
	news := s.untold(peer, names)
	var lines []string
	for _, name := range news {
		if slices.Contains(renamed, name) {
			// In YAML's single quotes, which a log does not escape again.
			quoted := "'" + strings.ReplaceAll(cleanNote(name), "'", "''") + "'"
			lines = append(lines, quoted+": ["+quoted+", 'NAME-THERE']")
		}
	}
	if len(news) == 0 {
		return
	}
	fields := []any{"peer", peer.Name, "names", cleanNames(news)}
	if len(lines) > 0 {
		fields = append(fields, "fix", "if the peer has the same model under another name, add to the config here: model_aliases: {"+strings.Join(lines, ", ")+"}")
	}
	s.logger.Warn("Names that a peer offers already mean something here, so the peer is not asked for them", fields...)
}
