package handlers

import (
	"cmp"
	"context"
	"hash"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// Members is one set of clients and endpoints, and the configuration it belongs to. A request
// goes by the set that it came in with. It is never changed.
type Members struct {
	Config *config.Config
	// Clients is nil without client keys.
	Clients    *security.ClientRegistry
	Generation uint64
}

// ConfigStatus is what is known about the config file and the files with keys.
type ConfigStatus struct {
	// LoadedAt is when the clients and endpoints in force were read.
	LoadedAt time.Time `json:"loaded_at"`
	// File is only the name, since visitors of the dashboard see this. The log has the path.
	File string `json:"file"`
	// Error is why the file as it is now is not used. The last good one stays in force.
	Error string `json:"error,omitempty"`
	// NeedsRestart names the settings that have changed in the file and that only a restart
	// applies.
	NeedsRestart []string `json:"needs_restart,omitempty"`
}

type membersContextKey struct{}

// letsIn reports whether the clients in force now let remoteAddr in without a key.
func (a *Application) letsIn(remoteAddr string) bool {
	members := a.members.Load()
	return members != nil && members.Clients.LetsIn(remoteAddr)
}

// SetMembers puts another set in force for all requests that come in from now on.
func (a *Application) SetMembers(members *Members) {
	before := a.members.Swap(members)
	if a.machines != nil {
		a.machines.recheck()
	}
	if members.Clients == nil {
		return
	}
	if before == nil || before.Clients == nil {
		a.logger.Info("Client keys required", "clients", members.Clients.Len(), "dashboard_reads_status_without_key", a.Config.Dashboard.Enabled)
	}
	a.logAllHosts(before, members)
	networks := members.Clients.Networks()
	if len(networks) > 0 && (before == nil || before.Clients == nil || !slices.Equal(networks, before.Clients.Networks())) {
		a.logger.Warn("Requests from these networks need NO KEY. Do not run a proxy, tunnel or port forward on them that lets others reach this port",
			"networks", networks)
		if a.Config.Dashboard.FollowsClients() {
			a.logger.Warn("They may also open the dashboard, with the hosts' own pages unless dashboard.machine_pages.addresses is none. An allowed_cidrs in dashboard.access_policy counts instead",
				"networks", networks)
		}
	}
}

// logAllHosts says which clients may use every host, where that is new. It needs no more than a
// client without a keychain, which had no host at all before 0.14.0.
func (a *Application) logAllHosts(before, now *Members) {
	var known map[string]security.AllHostsAccess
	if before != nil && before.Clients != nil {
		known = before.Clients.AllHosts()
	}
	clients := now.Clients.AllHosts()
	for _, name := range slices.Sorted(maps.Keys(clients)) {
		access := clients[name]
		if was, ok := known[name]; ok && was.NoKey == access.NoKey && slices.Equal(was.Excluded, access.Excluded) {
			continue
		}
		fields := []any{"client", name}
		if len(access.Excluded) > 0 {
			fields = append(fields, "except", strings.Join(access.Excluded, ", "))
		}
		if access.NoKey {
			a.logger.Warn(access.String(), fields...)
		} else {
			a.logger.Info(access.String(), fields...)
		}
	}
}

// WithoutDirectories replaces each of paths in text by the name of the file, for a text that
// is shown to visitors of the dashboard.
func WithoutDirectories(text string, paths ...string) string {
	paths = slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return path == "" })
	// The longest first, since one may be the beginning of another.
	slices.SortFunc(paths, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, path := range paths {
		text = strings.ReplaceAll(text, path, filepath.Base(path))
	}
	return text
}

// SetConfigStatus says how the config file is doing.
func (a *Application) SetConfigStatus(status ConfigStatus) { a.configStatus.Store(&status) }

// config returns the configuration for the request in ctx: the one it came in with, and
// outside of requests the present one. Whatever depends on clients or endpoints has to ask
// here, since a.Config is how things were at the start.
func (a *Application) config(ctx context.Context) *config.Config {
	members, _ := ctx.Value(membersContextKey{}).(*Members)
	if members = cmp.Or(members, a.members.Load()); members != nil {
		return members.Config
	}
	return a.Config
}

// present returns ctx with the client and the set that are in force now, for an answer that
// waits, or that is about what comes next. A request that needed no key stays one of its time
// once there are keys.
func (a *Application) present(ctx context.Context) context.Context {
	ctx = a.withNaming(ctx)
	members := a.members.Load()
	if members == nil {
		return ctx
	}
	client := domain.ClientFrom(ctx)
	if client == nil {
		if members.Clients != nil {
			return ctx
		}
		return withMembers(ctx, members)
	}
	current, valid := client.Current()
	if !valid {
		return ctx
	}
	return withMembers(domain.WithClient(ctx, current), members)
}

func withMembers(ctx context.Context, members *Members) context.Context {
	return domain.WithGeneration(context.WithValue(ctx, membersContextKey{}, members), members.Generation)
}

func hashConfigStatus(h hash.Hash, status *ConfigStatus) {
	if status == nil {
		return
	}
	hashEtagInt64(h, status.LoadedAt.UnixNano())
	hashEtagString(h, status.Error)
	for _, name := range status.NeedsRestart {
		hashEtagString(h, name)
	}
}
