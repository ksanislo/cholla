package handlers

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/converter"
	"github.com/thushan/olla/internal/core/domain"
)

// listedAliases names the aliases that a request in ctx could use right now, sorted. An
// alias counts when one of its models is on a healthy endpoint that the client may use and
// that belongs to provider; an empty provider means any. Names in taken are left out: they
// are listed already.
//
// They are added to a finished listing and never to the registry, where they would pass for
// models.
func (a *Application) listedAliases(ctx context.Context, provider string, taken []string) []string {
	named := a.naming(ctx)
	aliases := named.aliases
	if len(aliases) == 0 {
		return nil
	}
	endpoints, err := a.repository.GetHealthy(ctx)
	if err != nil {
		return nil // the listing itself has already read the endpoints and reports it
	}
	endpoints = usableEndpoints(ctx, endpoints)
	if provider != "" {
		profile := a.createProviderProfile(provider)
		endpoints = slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool {
			return !profile.IsCompatibleWith(NormaliseProviderType(e.Type))
		})
	}

	var names []string
	for alias, models := range aliases {
		if slices.ContainsFunc(taken, func(name string) bool { return strings.EqualFold(name, alias) }) {
			continue
		}
		if _, generated := named.generated[alias]; generated && !named.resolver.IsAlias(alias) {
			continue // it is the name of a model
		}
		candidates := a.candidatesWithRoom(ctx, endpoints, models, &contextRoom{tokens: named.contextOf(alias)})
		if len(endpointsWithModels(endpoints, candidates)) > 0 {
			names = append(names, alias)
		}
	}
	slices.Sort(names)
	return names
}

// addAliases appends the usable aliases to a listing in OpenAI's format. Other formats
// describe what a backend has on disk, which an alias is not.
func (a *Application) addAliases(ctx context.Context, response any, provider string) any {
	listing, ok := response.(converter.OpenAIModelResponse)
	if !ok {
		return response
	}
	taken := make([]string, 0, len(listing.Data))
	for i := range listing.Data {
		taken = append(taken, listing.Data[i].ID)
	}
	named := a.naming(ctx)
	for _, name := range a.listedAliases(ctx, provider, taken) {
		listing.Data = append(listing.Data, converter.OpenAIModelData{
			ID: name, Object: "model", OwnedBy: "olla", Created: time.Now().Unix(), Alias: true,
			ContextLength: named.contextOf(name),
		})
	}
	return listing
}
