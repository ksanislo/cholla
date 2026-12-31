package discovery

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	ollaRoutes     = "/olla/"
	peerRoute      = "/olla/openai"
	peerRouteAlias = "/olla/openai-compatible"
)

// applyPeerDefaults completes the config of an endpoint that is another Olla. Its address
// is enough: everything else follows from the routes an Olla has. Values the operator set
// are kept, so an Olla too old for the fleet report can still be used.
func applyPeerDefaults(cfg *config.EndpointConfig) error {
	if !cfg.Peer {
		return nil
	}
	switch cfg.Type {
	case "", domain.ProfileAuto, "openai", domain.ProfileOpenAICompatible:
		cfg.Type = domain.ProfileOpenAICompatible
	default:
		return fmt.Errorf("endpoint %q: a peer is always openai-compatible, remove type %q", cfg.Name, cfg.Type)
	}

	u, err := url.Parse(cfg.URL)
	if err != nil {
		return fmt.Errorf("endpoint %q: url could not be parsed", cfg.Name)
	}
	prefix := strings.TrimSuffix(u.Path, "/")
	if i := strings.LastIndex(prefix+"/", ollaRoutes); i >= 0 {
		if route := prefix[i:]; route != peerRoute && route != peerRouteAlias && route != strings.TrimSuffix(ollaRoutes, "/") {
			return fmt.Errorf("endpoint %q: a peer's url must be the other Olla's address, optionally with %s", cfg.Name, peerRoute)
		}
		prefix = prefix[:i]
	}
	u.RawPath = ""
	u.Path = prefix + peerRoute
	cfg.URL = u.String()
	cfg.PreservePath = true // the route is part of the address

	u.Path = prefix + domain.FleetPath
	fleetURL := u.String()
	for _, field := range []*string{&cfg.HealthCheckURL, &cfg.ModelURL, &cfg.LoadedModelsURL} {
		if *field == "" {
			*field = fleetURL
		}
	}
	return nil
}

// learnTaskNames notes which names in a peer's list are no models. Requests may use all of
// them, so that the list itself keeps them.
func learnTaskNames(endpoint *domain.Endpoint, body []byte) {
	if !endpoint.Peer {
		return
	}
	var report domain.FleetReport
	if json.Unmarshal(body, &report) != nil {
		return // it was not a fleet report, but some other list of models
	}
	var names []string
	for i := range report.Models {
		if model := &report.Models[i]; model.Kind == domain.FleetKindAlias || model.Kind == domain.FleetKindQuality {
			names = append(names, model.ID)
		}
	}
	endpoint.Availability.SetTaskNames(names)
}
