package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/app/handlers"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// errWouldOpen keeps a mistake in the config from opening Olla to everybody. At the start the
// operator sees what happens.
var errWouldOpen = errors.New("there are no clients any more, and without them everybody could use Olla without a key; only a restart applies that")

// Members owns the clients and endpoints that are in force. Apply is the only way to change
// them, for whoever asks: today the config file.
//
// The order in which a change is committed is what keeps every key where it belongs, see
// commit.
type Members struct {
	logger    logger.StyledLogger
	app       *handlers.Application
	discovery *DiscoveryService
	proxy     *ProxyServiceWrapper // nil in tests without one
	current   *handlers.Members
	mu        sync.Mutex
}

// newMembers puts the clients of cfg in force. Its endpoints already are.
func newMembers(cfg *config.Config, app *handlers.Application, disc *DiscoveryService, proxy *ProxyServiceWrapper, log logger.StyledLogger) (*Members, error) {
	clients, err := security.NewClientRegistry(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid clients config: %w", err)
	}
	m := &Members{logger: log, app: app, discovery: disc, proxy: proxy, current: &handlers.Members{Config: cfg, Clients: clients}}
	app.SetMembers(m.current)
	return m, nil
}

// Apply lets change turn the present clients and endpoints into others, checks these as at
// the start and puts them in force as a whole. After an error everything is as it was. The
// error names clients and endpoints, but no key. change must not modify what it is given.
//
// Requests that are running go on, whatever happens to their client or endpoint.
func (m *Members) Apply(ctx context.Context, change func(now config.Members) (config.Members, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	present := m.current.Config.Members()
	wanted, err := change(present)
	if err != nil {
		return err
	}
	if m.current.Clients != nil && len(wanted.Clients) == 0 {
		return errWouldOpen
	}
	cfg, err := m.current.Config.WithMembers(wanted, m.app.RankingInForce())
	if err != nil {
		return err
	}
	clients, err := security.NewClientRegistry(cfg)
	if err != nil {
		return err
	}
	next := &handlers.Members{Config: cfg, Clients: clients, Generation: m.current.Generation + 1}
	endpoints, err := m.discovery.PrepareEndpoints(ctx, wanted.Endpoints, next.Generation)
	if err != nil {
		return err
	}
	fields, same := changes(m.current.Clients, next.Clients, endpoints)
	inForce := cfg.Members()
	sameNames := inForce.SameNames(&present)
	if same && sameNames {
		return nil
	}
	m.commit(next, endpoints)
	if !sameNames {
		m.app.AliasesChanged()
		m.logger.Info("Model aliases, default model or dashboard links changed", "default_model", inForce.DefaultModel, "aliases", len(inForce.Aliases), "links", len(inForce.Links))
	}
	if same {
		return nil
	}
	m.logger.Info("Clients and endpoints changed", append(fields, "clients", len(wanted.Clients), "endpoints", len(wanted.Endpoints))...)
	return nil
}

// commit cannot fail. Between any two of its steps a request sees either the old set, or an
// old set in which something is no longer usable:
//
//  1. Removed endpoints are marked, before anybody has a key for one that takes their name.
//  2. The accounts of the clients lead to the new keychains, and those of removed ones end.
//  3. New requests come in by the new keys. They cannot see the new endpoints yet.
//  4. The new endpoints are there. Requests that came in before 3 never see them, not even
//     those that needed no key because there were no clients.
func (m *Members) commit(next *handlers.Members, endpoints *discovery.EndpointChange) {
	endpoints.MarkRemoved()
	if next.Clients != nil {
		next.Clients.TakeOver(m.current.Clients, next.Generation)
	}
	m.app.SetMembers(next)
	m.current = next
	endpoints.Commit()

	// From here on it is only about being quick and tidy.
	m.discovery.MembersChanged(endpoints)
	if m.proxy != nil {
		m.proxy.SetLimitsClients(next.Config.LimitsClients())
		all, err := m.discovery.GetEndpoints(context.Background())
		if err != nil {
			m.logger.Error("Failed to list endpoints after a change", "error", err)
		}
		m.proxy.MembersChanged(endpoints, all)
	}
}

// changes names what differs, for the log. same is true if nothing does.
func changes(before, after *security.ClientRegistry, endpoints *discovery.EndpointChange) (fields []any, same bool) {
	note := func(what string, names []string) {
		if len(names) > 0 {
			fields = append(fields, what, strings.Join(names, ", "))
		}
	}
	same = true
	if after != nil {
		var added, changed, removed []string
		added, changed, removed, same = after.Changes(before)
		note("clients_added", added)
		note("clients_changed", changed)
		note("clients_removed", removed)
	}
	note("endpoints_added", namesOf(endpoints.Added))
	note("endpoints_changed", namesOf(endpoints.Changed))
	note("endpoints_removed", namesOf(endpoints.Removed))
	return fields, same && len(endpoints.Added)+len(endpoints.Changed)+len(endpoints.Removed) == 0
}

func namesOf(endpoints []*domain.Endpoint) []string {
	names := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		names = append(names, endpoint.Name)
	}
	return names
}
