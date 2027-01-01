package discovery

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/filter"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// EndpointChange is a checked set of endpoints that is ready to take the place of the present
// one. Until Commit nothing has changed.
type EndpointChange struct {
	repo *StaticEndpointRepository
	next map[string]*domain.Endpoint // by URL
	// Added are those that were not there before, Changed those with other settings, and
	// Removed those that are gone. One with another URL or of another kind is in Removed as it
	// was and in Added as it is now.
	Added, Changed, Removed []*domain.Endpoint
	// NewFilter are those of Changed whose model_filter is another one, and NewListing those
	// whose models have to be read again.
	NewFilter, NewListing []*domain.Endpoint
}

// Prepare checks configs as at the start and works out what differs from what is there. Added
// endpoints get the given generation. There must be no other change until this one has been
// committed or dropped.
func (r *StaticEndpointRepository) Prepare(ctx context.Context, configs []config.EndpointConfig, generation uint64) (*EndpointChange, error) {
	next, err := r.build(configs)
	if err != nil {
		return nil, err
	}
	change := &EndpointChange{repo: r, next: next}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for url, endpoint := range next {
		before := r.endpoints[url]
		if before == nil || !sameHost(before, endpoint) {
			endpoint.Since = generation
			endpoint.Availability.AwaitFirstLook()
			change.Added = append(change.Added, endpoint)
			continue
		}
		if sameSettings(before, endpoint) {
			continue
		}
		change.Changed = append(change.Changed, endpoint)
		if !reflect.DeepEqual(before.ModelFilter, endpoint.ModelFilter) {
			change.NewFilter = append(change.NewFilter, endpoint)
		}
		if before.ModelURLString != endpoint.ModelURLString || before.ModelUrl.String() != endpoint.ModelUrl.String() {
			change.NewListing = append(change.NewListing, endpoint)
		}
	}
	for url, before := range r.endpoints {
		if after := next[url]; after == nil || !sameHost(before, after) {
			gone := *before
			change.Removed = append(change.Removed, &gone)
		}
	}
	for _, list := range [][]*domain.Endpoint{change.Added, change.Changed, change.Removed} {
		slices.SortFunc(list, func(a, b *domain.Endpoint) int { return strings.Compare(a.Name, b.Name) })
	}
	return change, nil
}

// MarkRemoved ends the use of the endpoints that are gone. It has to come before anybody gets
// a key for one that may have the name of one of them.
func (c *EndpointChange) MarkRemoved() {
	for _, endpoint := range c.Removed {
		endpoint.Availability.Remove()
	}
}

// Commit puts the new endpoints in the place of the old ones. Those that stay keep their
// health and all that is known about them.
func (c *EndpointChange) Commit() {
	for _, endpoint := range c.Changed {
		// Looks for hold files, so not under the lock.
		if before := c.repo.at(endpoint.URLString); before != nil && before.Pauses != endpoint.Pauses {
			before.Availability.TakeRules(endpoint.Availability)
		}
	}
	c.repo.mu.Lock()
	defer c.repo.mu.Unlock()
	for url, endpoint := range c.next {
		if before := c.repo.endpoints[url]; before != nil && sameHost(before, endpoint) {
			takeState(endpoint, before)
		}
	}
	c.repo.endpoints = c.next
}

func (r *StaticEndpointRepository) at(url string) *domain.Endpoint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.endpoints[url]
}

// sameHost reports whether two endpoints with the same URL are the same one with, at most,
// other settings.
func sameHost(a, b *domain.Endpoint) bool {
	return a.Name == b.Name && a.Type == b.Type && a.Peer == b.Peer && a.IsSaguaro() == b.IsSaguaro()
}

// takeState gives endpoint what has been found out about the same one as it was before.
func takeState(endpoint, before *domain.Endpoint) {
	endpoint.Availability = before.Availability
	endpoint.Since = before.Since
	endpoint.Status = before.Status
	endpoint.LastChecked = before.LastChecked
	endpoint.LastLatency = before.LastLatency
	endpoint.NextCheckTime = before.NextCheckTime
	endpoint.RateLimitedUntil = before.RateLimitedUntil
	endpoint.ConsecutiveFailures = before.ConsecutiveFailures
	endpoint.BackoffMultiplier = before.BackoffMultiplier
	if soon := time.Now().Add(endpoint.CheckInterval); endpoint.NextCheckTime.After(soon) || credentialsDiffer(endpoint, before) {
		// With another key a refusal may be over, and a shorter interval counts at once.
		endpoint.NextCheckTime, endpoint.RateLimitedUntil = time.Now(), time.Time{}
	}
	if credentialsDiffer(endpoint, before) {
		endpoint.Availability.ForgetRankLimits()
	}
}

func credentialsDiffer(a, b *domain.Endpoint) bool {
	return a.AuthHeaderName != b.AuthHeaderName || a.AuthHeaderValue != b.AuthHeaderValue || !reflect.DeepEqual(a.Headers, b.Headers)
}

// sameSettings compares what the configuration says.
func sameSettings(before, after *domain.Endpoint) bool {
	settings := *after
	takeState(&settings, before)
	settings.NextCheckTime, settings.RateLimitedUntil = before.NextCheckTime, before.RateLimitedUntil
	return reflect.DeepEqual(*before, settings)
}

// MembersChanged adapts what is known about models to a change that has been committed. ctx
// ends the questions to the hosts that this leads to, which are asked in the background.
func (s *ModelDiscoveryService) MembersChanged(ctx context.Context, change *EndpointChange) {
	for _, endpoint := range change.Removed {
		if i := slices.IndexFunc(change.Added, func(e *domain.Endpoint) bool { return e.URLString == endpoint.URLString }); i >= 0 {
			s.expect(ctx, change.Added[i])
		}
		s.forget(ctx, endpoint)
	}
	for _, endpoint := range change.NewFilter {
		// By what is known, since the host may not answer now, and a model that is to be kept
		// away from it must not wait for that.
		if err := s.refilter(ctx, endpoint); err != nil {
			s.logger.ErrorWithEndpoint("Failed to apply the changed model filter", endpoint.Name, "error", err)
		}
	}
	for _, endpoint := range change.NewListing {
		go func() {
			if err := s.DiscoverEndpoint(ctx, endpoint); err != nil {
				s.logger.Debug("Could not read the models of a changed endpoint", "endpoint", endpoint.Name, "error", err)
			}
		}()
	}
}

// expect tells an endpoint, which only has another name or type now, what was there under its
// URL. Its filter counts, so that nobody learns of a model that it is to keep away.
func (s *ModelDiscoveryService) expect(ctx context.Context, endpoint *domain.Endpoint) {
	models, err := s.modelRegistry.GetModelsForEndpoint(ctx, endpoint.URLString)
	if err != nil || len(models) == 0 {
		return // it may have anything
	}
	names := make([]string, 0, len(models))
	for _, model := range models {
		if filter.Passes(endpoint.ModelFilter, model.Name) {
			names = append(names, model.Name)
		}
	}
	endpoint.Availability.ExpectModels(names)
}

// forget takes the models of a removed endpoint out of the registry. The lock keeps a list
// that is being read right now from bringing them back, see register.
func (s *ModelDiscoveryService) forget(ctx context.Context, endpoint *domain.Endpoint) {
	s.resetFailureCount(endpoint.URLString)
	s.listings.mu.Lock()
	defer s.listings.mu.Unlock()
	delete(s.listings.byURL, endpoint.URLString)
	delete(s.listings.warned, endpoint.URLString)
	if err := s.modelRegistry.RemoveEndpoint(ctx, endpoint.URLString); err != nil {
		if _, unknown := errors.AsType[*domain.EndpointNotFoundError](err); !unknown {
			s.logger.WarnWithEndpoint("Failed to forget the models of a removed endpoint", endpoint.Name, "error", err)
		}
	}
	// What it had may have taken a name from a peer.
	s.settlePeers(ctx, s.modelOwners(), endpoint.URLString)
}

func (s *ModelDiscoveryService) refilter(ctx context.Context, endpoint *domain.Endpoint) error {
	return s.registerFiltered(ctx, endpoint, func() []*domain.ModelInfo {
		return slices.Concat(s.lastListed(endpoint), endpoint.Availability.KeptAway())
	})
}
