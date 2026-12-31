package domain

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
)

// maxNamedHost is how long the name of one host in a list may be, as it is written there.
const maxNamedHost = 256

// ErrNamedHosts refuses a list of hosts that cannot be read. It says nothing about the hosts.
var ErrNamedHosts = errors.New("the list of hosts is not valid")

// FormatNamedHosts writes the names of hosts as one header. A name may have a comma or other
// letters than those a header takes, so these are escaped as in a URL.
func FormatNamedHosts(names []string) string {
	escaped := make([]string, len(names))
	for i, name := range names {
		escaped[i] = url.PathEscape(name)
	}
	return strings.Join(escaped, ", ")
}

// ParseNamedHosts reads the values of such a header. What is not exactly one good list is an
// error: guessing what was meant could send a request to a host that was not.
func ParseNamedHosts(values []string) ([]string, error) {
	if len(values) != 1 || len(values[0]) > MaxFleetHosts*(maxNamedHost+2) {
		return nil, ErrNamedHosts
	}
	list := strings.Split(values[0], ",")
	if len(list) > MaxFleetHosts {
		return nil, ErrNamedHosts
	}
	names := make([]string, 0, len(list))
	for _, item := range list {
		item = strings.Trim(item, " \t")
		name, err := url.PathUnescape(item)
		if err != nil || name == "" || len(item) > maxNamedHost || strings.ContainsFunc(item, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return nil, ErrNamedHosts
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

type namedHostsContextKey struct{}

// WithNamedHosts confines a request to the hosts of these names, see MayUse. They only ever
// take away from what its client may use.
func WithNamedHosts(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, namedHostsContextKey{}, names)
}

// NamedHosts returns the names of WithNamedHosts, or nil if the request may go to any host.
func NamedHosts(ctx context.Context) []string {
	names, _ := ctx.Value(namedHostsContextKey{}).([]string)
	return names
}

// isNamed reports whether the request in ctx leaves it open to use endpoint. A named host is
// one of this Olla's own: a peer, or a host behind one, is never meant.
func isNamed(ctx context.Context, endpoint *Endpoint) bool {
	names := NamedHosts(ctx)
	return names == nil || !endpoint.Peer && slices.Contains(names, endpoint.Name)
}
