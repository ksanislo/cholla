package config

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"gopkg.in/yaml.v3"
)

// Members are the parts of the configuration that can change while Olla runs: who may use it,
// the hosts it uses, and what is only about names.
type Members struct {
	Aliases map[string][]string
	// DefaultModel is as in the Config.
	DefaultModel string
	Clients      []ClientConfig
	Endpoints    []EndpointConfig
	Links        []DashboardLink
}

// Members returns those parts of c.
func (c *Config) Members() Members {
	return Members{Aliases: c.ModelAliases, DefaultModel: c.DefaultModel, Clients: c.Clients, Endpoints: c.Discovery.Static.Endpoints, Links: c.Dashboard.Links}
}

// SameNames reports whether m has the aliases, default model and links of other.
func (m *Members) SameNames(other *Members) bool {
	return m.DefaultModel == other.DefaultModel && maps.EqualFunc(m.Aliases, other.Aliases, slices.Equal) && slices.Equal(m.Links, other.Links)
}

// WithMembers returns a copy of c with other Members, checked as at the start.
// But if the model ranking file cannot be used, they are checked against inForce, the last good
// one. It may be nil.
func (c *Config) WithMembers(members Members, inForce *ModelRanking) (*Config, error) {
	changed := *c
	changed.Clients, changed.Discovery.Static.Endpoints = members.Clients, members.Endpoints
	changed.ModelAliases, changed.DefaultModel, changed.Dashboard.Links = members.Aliases, members.DefaultModel, members.Links
	changed.UnknownKeys = nil // about the file as it was at the start
	checked := changed
	checked.lastRanking = inForce
	if err := checked.Validate(); err != nil {
		return nil, err
	}
	changed.Dashboard.Links = checked.Dashboard.Links // without those to hosts that are gone
	return &changed, nil
}

// SecretFiles lists the files that keys and tokens are read from.
func (c *Config) SecretFiles() []string {
	files := map[string]struct{}{}
	add := func(names ...string) {
		for _, name := range names {
			if name != "" {
				files[name] = struct{}{}
			}
		}
	}
	add(c.Dashboard.ViewerKeyFile)
	for i := range c.Clients {
		add(c.Clients[i].KeyFile)
		for _, entry := range c.Clients[i].Keychain {
			add(entry.KeyFile)
		}
	}
	for i := range c.Discovery.Static.Endpoints {
		if auth := c.Discovery.Static.Endpoints[i].Auth; auth != nil {
			add(auth.TokenFile, auth.KeyFile, auth.UsernameFile, auth.PasswordFile)
		}
	}
	return slices.Sorted(maps.Keys(files))
}

// NeedsRestart names the settings that differ between c, which is in force, and next, and
// that only a restart applies. It never says what they are set to.
func (c *Config) NeedsRestart(next *Config) ([]string, error) {
	now, err := c.fixedSettings()
	if err != nil {
		return nil, err
	}
	then, err := next.fixedSettings()
	if err != nil {
		return nil, err
	}
	names := differences("", now, then)
	slices.Sort(names)
	return names, nil
}

// fixedSettings returns all but the Members, as the config file would have them.
func (c *Config) fixedSettings() (map[string]any, error) {
	fixed := *c
	fixed.Clients, fixed.Discovery.Static.Endpoints = nil, nil
	fixed.ModelAliases, fixed.DefaultModel, fixed.Dashboard.Links = nil, "", nil
	text, err := yaml.Marshal(&fixed)
	if err != nil {
		return nil, fmt.Errorf("cannot compare the settings: %w", err)
	}
	settings := make(map[string]any)
	if err := yaml.Unmarshal(text, &settings); err != nil {
		return nil, fmt.Errorf("cannot compare the settings: %w", err)
	}
	return settings, nil
}

func differences(path string, now, then map[string]any) []string {
	var names []string
	for name := range mergedKeys(now, then) {
		full := name
		if path != "" {
			full = path + "." + name
		}
		before, isSection := now[name].(map[string]any)
		after, stillSection := then[name].(map[string]any)
		switch {
		case isSection && stillSection:
			names = append(names, differences(full, before, after)...)
		case !reflect.DeepEqual(now[name], then[name]):
			names = append(names, full)
		}
	}
	return names
}

func mergedKeys(a, b map[string]any) map[string]struct{} {
	keys := make(map[string]struct{}, len(a))
	for key := range a {
		keys[key] = struct{}{}
	}
	for key := range b {
		keys[key] = struct{}{}
	}
	return keys
}
