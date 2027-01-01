package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxDashboardLabel keeps a title or link name on one line of a phone.
	maxDashboardLabel = 40
	maxDashboardURL   = 2048
)

// DashboardLink is a link to another page. With Endpoint it is shown on that host's card.
type DashboardLink struct {
	Name string `yaml:"name" json:"name"`
	URL  string `yaml:"url" json:"url"`
	// Endpoint is the host to show it with. One behind a peer is PEER/HOST.
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
}

const (
	machinePagesFull = "full"
	machinePagesNone = "none"
)

// MachinePagesConfig says who of those who may see the dashboard may also open the pages of its
// hosts, with everything that can be done there. Each is full or none, and empty means full.
type MachinePagesConfig struct {
	// ViewerKey is for visitors whom a reverse proxy passes on with the viewer key.
	ViewerKey string `yaml:"viewer_key,omitempty"`
	// Addresses is for those who are let in for their address.
	Addresses string `yaml:"addresses,omitempty"`
}

// ForViewerKey reports whether visitors with the viewer key may open the pages.
func (m MachinePagesConfig) ForViewerKey() bool { return m.ViewerKey != machinePagesNone }

// ForAddresses reports whether visitors without a key may open the pages.
func (m MachinePagesConfig) ForAddresses() bool { return m.Addresses != machinePagesNone }

func (m MachinePagesConfig) validate() error {
	for name, value := range map[string]string{"viewer_key": m.ViewerKey, "addresses": m.Addresses} {
		if value != "" && value != machinePagesFull && value != machinePagesNone {
			return fmt.Errorf("machine_pages.%s must be %q or %q", name, machinePagesFull, machinePagesNone)
		}
	}
	return nil
}

func (c *DashboardConfig) validateLabels() error {
	if err := checkDashboardLabel(c.Title); err != nil {
		return fmt.Errorf("title: %w", err)
	}
	for i := range c.Links {
		if err := c.Links[i].validate(); err != nil {
			return fmt.Errorf("links[%d]: %w", i, err)
		}
	}
	return nil
}

func (l *DashboardLink) validate() error {
	if strings.TrimSpace(l.Name) == "" {
		return errors.New("name is required")
	}
	if err := checkDashboardLabel(l.Name); err != nil {
		return fmt.Errorf("name: %w", err)
	}
	// Errors leave the address out: it may hold a password, which is one reason to refuse it.
	target, err := url.Parse(l.URL)
	switch {
	case err != nil || len(l.URL) > maxDashboardURL:
		return errors.New("url is not a valid address")
	case target.Scheme != "http" && target.Scheme != "https":
		return errors.New("url must start with http:// or https://")
	case target.Hostname() == "":
		return errors.New("url has no host")
	case target.User != nil:
		return errors.New("url must not contain a user name or password")
	}
	return nil
}

// checkDashboardLabel also refuses the invisible characters that make a text read
// differently from what it is.
func checkDashboardLabel(label string) error {
	if utf8.RuneCountInString(label) > maxDashboardLabel {
		return fmt.Errorf("must be at most %d characters", maxDashboardLabel)
	}
	if strings.ContainsFunc(label, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errors.New("must be printable text on one line")
	}
	return nil
}

// dropDeadLinks leaves out the links to hosts that are not configured. A host can be removed
// at any time, and a link left behind is no reason to refuse the whole file.
func (c *Config) dropDeadLinks() {
	links := make([]DashboardLink, 0, len(c.Dashboard.Links))
	for i, link := range c.Dashboard.Links {
		if link.Endpoint != "" && !slices.ContainsFunc(c.Discovery.Static.Endpoints, func(e EndpointConfig) bool {
			// A peer's hosts are not known yet, so only the peer can be checked.
			return e.Name == link.Endpoint || e.Peer && strings.HasPrefix(link.Endpoint, e.Name+"/")
		}) {
			slog.Warn("Dashboard link left out, because no endpoint has the name that it gives", "setting", fmt.Sprintf("dashboard.links[%d]", i), "endpoint", link.Endpoint)
			continue
		}
		links = append(links, link)
	}
	if len(links) < len(c.Dashboard.Links) {
		c.Dashboard.Links = links
	}
}

// validateDashboard checks the section, and what it says about others.
func (c *Config) validateDashboard() error {
	if err := c.Dashboard.Validate(); err != nil || !c.Dashboard.Enabled {
		return err
	}
	c.dropDeadLinks()
	if c.Dashboard.ViewerKeyFile != "" && len(c.Clients) == 0 {
		return errors.New("dashboard.viewer_key_file needs clients: without them everybody who can reach Olla may read its status and use every endpoint")
	}
	return nil
}
