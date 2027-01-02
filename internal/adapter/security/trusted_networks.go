package security

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/util"
)

// notPublic are the ranges that a trusted network must lie in: nobody outside can come from
// one. The documentation ranges are here so that the examples load.
var notPublic = func() []netip.Prefix {
	cidrs := []string{
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"fc00::/7", "fe80::/10", "::1/128",
		"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::/32",
	}
	ranges := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		ranges = append(ranges, netip.MustParsePrefix(cidr))
	}
	return ranges
}()

// networkClient is a client that is known by where it connects from.
type networkClient struct {
	client         *AuthenticatedClient
	networks       []netip.Prefix
	acceptWrongKey bool
}

// parseTrustedNetwork has errors that never repeat text, which may be a key in the wrong place.
func parseTrustedNetwork(text string) (netip.Prefix, error) {
	network, err := netip.ParsePrefix(text)
	if err != nil {
		addr, addrErr := netip.ParseAddr(text)
		if addrErr != nil || addr.Zone() != "" {
			return netip.Prefix{}, errors.New("is not a network such as 192.0.2.0/24")
		}
		network = netip.PrefixFrom(addr, addr.BitLen())
	}
	if network != network.Masked() {
		return netip.Prefix{}, errors.New("has bits set after its prefix; write the first address of the network")
	}
	if !slices.ContainsFunc(notPublic, func(outer netip.Prefix) bool {
		return outer.Bits() <= network.Bits() && outer.Contains(network.Addr())
	}) {
		return netip.Prefix{}, errors.New("includes public addresses, which would let strangers in without a key")
	}
	return network, nil
}

// addNetworks registers client for the networks in c instead of for a key.
func (r *ClientRegistry) addNetworks(c *config.ClientConfig, client *AuthenticatedClient) error {
	switch {
	case c.Key != "" || c.KeyFile != "" || c.KeyHash != "":
		return errors.New("a client has either a key or trusted_networks; make two clients")
	case c.AllowAllPaths:
		return errors.New("allow_all_paths needs a key, it cannot be used with trusted_networks")
	case c.ShowHosts.Said():
		return errors.New("show_hosts needs a key, the report with the hosts is not open to trusted_networks")
	}
	entry := networkClient{client: client, acceptWrongKey: c.AcceptWrongKey}
	for i, text := range c.TrustedNetworks {
		network, err := parseTrustedNetwork(text)
		if err != nil {
			return fmt.Errorf("trusted_networks: entry %d %w", i+1, err)
		}
		for j := range r.networks {
			// One inside another is an exception from it, see networkOf.
			if slices.Contains(r.networks[j].networks, network) {
				return fmt.Errorf("trusted_networks: entry %d is also a network of client %q", i+1, r.networks[j].client.Client.Name)
			}
		}
		entry.networks = append(entry.networks, network)
	}
	r.networks = append(r.networks, entry)
	r.all = append(r.all, client)
	return nil
}

// FromNetwork returns the client for a request without a valid key, by the address that its
// connection comes from, or nil. wrongKey is set when it has a key that is not known.
//
// A request that somebody passed on gets none, since it would be let in for the address of
// whoever did. Nor does one from a web page, which any site that a person on the network
// visits could send.
func (r *ClientRegistry) FromNetwork(req *http.Request) (client *AuthenticatedClient, wrongKey bool) {
	if len(r.networks) == 0 || util.ViaProxy(req.Header) || len(req.Header.Values("Origin")) > 0 {
		return nil, false
	}
	entry, ok := r.networkOf(req.RemoteAddr)
	if !ok {
		return nil, false
	}
	wrongKey = hasCredential(req.Header)
	if entry == nil || wrongKey && !entry.acceptWrongKey || entry.client.Client.Removed() {
		return nil, wrongKey
	}
	return entry.client, wrongKey
}

// networkOf returns whose network a connection from remoteAddr comes from, or nil. ok is false if
// that is no address. The smallest network with the address counts, and only that one: what its
// client may not do is not made up for by a wider one.
func (r *ClientRegistry) networkOf(remoteAddr string) (entry *networkClient, ok bool) {
	peer, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return nil, false
	}
	addr := peer.Addr().Unmap().WithZone("")
	smallest := -1
	for i := range r.networks {
		for _, network := range r.networks[i].networks {
			if network.Contains(addr) && network.Bits() > smallest {
				entry, smallest = &r.networks[i], network.Bits()
			}
		}
	}
	return entry, true
}

// LetsIn reports whether a connection from remoteAddr needs no key. Whether somebody else is
// behind it is for the caller to check.
func (r *ClientRegistry) LetsIn(remoteAddr string) bool {
	if r == nil {
		return false
	}
	entry, _ := r.networkOf(remoteAddr)
	return entry != nil && !entry.client.Client.Removed()
}

// Networks describes who gets in without a key, for a warning at startup.
func (r *ClientRegistry) Networks() []string {
	described := make([]string, 0, len(r.networks))
	for i := range r.networks {
		entry := &r.networks[i]
		names := make([]string, 0, len(entry.networks))
		for _, network := range entry.networks {
			names = append(names, network.String())
		}
		text := entry.client.Client.Name + ": " + strings.Join(names, ", ")
		if entry.acceptWrongKey {
			text += " (also with an unknown key)"
		}
		described = append(described, text)
	}
	return described
}

// hasCredential reports whether the request tries to say who it is. An empty bearer token,
// which clients without a key send, does not.
func hasCredential(h http.Header) bool {
	for _, value := range h.Values(constants.HeaderAuthorization) {
		if value = strings.TrimSpace(value); value != "" && !strings.EqualFold(value, "bearer") {
			return true
		}
	}
	return slices.ContainsFunc(h.Values(constants.HeaderXAPIKey), func(v string) bool { return strings.TrimSpace(v) != "" })
}
