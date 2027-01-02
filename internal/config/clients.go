package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"gopkg.in/yaml.v3"
)

// ClientConfig is one user of Olla. Once any client is configured, every request needs
// a client's key.
type ClientConfig struct {
	// Keychain says which endpoints the client may use and what to present there, by
	// endpoint name. An endpoint that is not listed is never used for this client, except as
	// MayUseAll says: nil means all endpoints, and an empty one none.
	Keychain map[string]KeychainEntry `yaml:"keychain"`
	// MaxRank caps the rank the client's requests may claim, 0 to 9. Nil means
	// Config.HighestRank.
	MaxRank *int `yaml:"max_rank,omitempty"`
	// SwapProtect replaces proxy.model_affinity.swap_protect for the client's chats.
	SwapProtect *time.Duration `yaml:"swap_protect,omitempty"`
	// OrBetter lets a better ranked model answer when the client names a ranked one that has no
	// free place and cannot be loaded. Without it Config.TakesBetter counts.
	OrBetter *bool `yaml:"or_better,omitempty"`
	// Hosts is AllHosts or empty. It is needed beside a Keychain that holds only exceptions.
	Hosts string `yaml:"hosts,omitempty"`
	Name  string `yaml:"name"`
	// AnyModel is the task for requests that name no model, or one that nothing here knows.
	AnyModel string `yaml:"any_model,omitempty"`
	// Key is what the client sends to Olla. ${VAR} is expanded, as in endpoint auth.
	Key     string `yaml:"key,omitempty"`
	KeyFile string `yaml:"key_file,omitempty"`
	// KeyHash takes the place of Key: "sha256:" and the hash, so that who reads the config
	// does not learn the key.
	KeyHash string `yaml:"key_hash,omitempty"`
	// LimitGroup names an entry of Config.LimitGroups whose limits this client shares with
	// the others of that name. Empty means it stands alone.
	LimitGroup string `yaml:"limit_group,omitempty"`
	// TrustedNetworks lets in requests without a key that connect from these networks. It
	// takes the place of a key.
	TrustedNetworks []string `yaml:"trusted_networks,omitempty"`
	// ShowHosts says what a linked gateway that uses this key sees of the hosts in its
	// keychain behind this Olla: all of them as it always was, only its own share with the
	// models it may use, or none. Needs a key.
	ShowHosts ShowHosts `yaml:"show_hosts,omitempty"`
	// RequestsPerMinute limits the client's inference requests. 0 means no limit.
	RequestsPerMinute int `yaml:"requests_per_minute,omitempty"`
	// MaxConcurrent limits how many completions the client may have running at once, over all
	// endpoints. 0 means no limit.
	MaxConcurrent int `yaml:"max_concurrent,omitempty"`
	// LeaveFree is how many places /olla/places tells the client to leave to others. It is
	// advice, and limits nothing.
	LeaveFree int `yaml:"leave_free,omitempty"`
	// AcceptWrongKey lets requests from TrustedNetworks in with an unknown key too, for
	// programs that must be given one and send a made-up one.
	AcceptWrongKey bool `yaml:"accept_wrong_key,omitempty"`
	// AllowAllPaths lets the client use every path of the endpoints in its keychain, such
	// as unloading models. Otherwise only inference and model information.
	AllowAllPaths bool `yaml:"allow_all_paths,omitempty"`
}

// LimitGroupConfig is what a group of clients shares: the limits over all of them together.
type LimitGroupConfig struct {
	// Hosts limits the group on one endpoint, by endpoint name. 0 means no limit.
	Hosts map[string]int `yaml:"hosts,omitempty"`
	// MaxConcurrent limits the requests of the whole group running at once, over all
	// endpoints. 0 means no limit.
	MaxConcurrent int `yaml:"max_concurrent,omitempty"`
}

// ShowHosts is show_hosts, which was a bool and may now also be "limited". It holds what the
// operator wrote; the zero value means that nothing was written.
type ShowHosts struct {
	view domain.HostView
	said bool
}

// Said is whether the operator wrote show_hosts for this client.
func (s ShowHosts) Said() bool { return s.said }

// View is what the client sees of the hosts behind this Olla. Unset means all of them in the
// fleet report and nothing else: naming one of them for a request needs show_hosts: true.
func (s ShowHosts) View() domain.HostView {
	if !s.said {
		return domain.HostView{Access: domain.HostsFull}
	}
	return s.view
}

// ShowHostsFor is show_hosts as the operator wrote it, at this view. What was written then counts
// as written, so that a change of the view is a change of the config.
func ShowHostsFor(view domain.HostView) ShowHosts { return ShowHosts{view: view, said: true} }

// showHostsWords names what show_hosts takes, so that a refusal says what would have worked.
const showHostsWords = `true, false or "limited", or one of yes, no, on, off, full, none`

// UnmarshalYAML takes the bool that show_hosts always was, and "limited".
func (s *ShowHosts) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("show_hosts must be %s", showHostsWords)
	}
	var said bool
	if err := node.Decode(&said); err == nil {
		view := domain.HostView{Access: domain.HostsNone}
		if said {
			view = domain.HostView{Access: domain.HostsFull, Named: true}
		}
		*s = ShowHosts{said: true, view: view}
		return nil
	}
	switch strings.ToLower(node.Value) {
	case "limited":
		*s = ShowHosts{said: true, view: domain.HostView{Access: domain.HostsLimited}}
	case "full", "true", "yes", "on":
		*s = ShowHosts{said: true, view: domain.HostView{Access: domain.HostsFull, Named: true}}
	case "none", "false", "no", "off", "":
		*s = ShowHosts{said: true, view: domain.HostView{Access: domain.HostsNone}}
	default:
		return fmt.Errorf("show_hosts must be %s, got %q", showHostsWords, node.Value)
	}
	return nil
}

// TakesBetter reports whether a better ranked model may answer for the one that the client names.
func (c *ClientConfig) TakesBetter() bool { return c.OrBetter != nil && *c.OrBetter }

// TakesBetter is the same for clients that do not say.
func (c *Config) TakesBetter() bool {
	return c.ModelRankingFile != "" && c.Proxy.LoadBalancer == queueLoadBalancer
}

// UsualMaxRank is the cap of a client without a max_rank: normal work. What is above goes ahead of
// others, which somebody has to have been given.
const UsualMaxRank = 5

// HighestRank is the rank that client may claim. A default_rank above the usual cap counts, as it
// was set for everybody.
func (c *Config) HighestRank(client *ClientConfig) int {
	if client.MaxRank != nil {
		return *client.MaxRank
	}
	return max(UsualMaxRank, c.Proxy.RankRouting.DefaultRank)
}

// CutTaskRanks names the tasks of ranking whose rank no client may have, so that they always run
// with less, and says what the most is that any may.
func (c *Config) CutTaskRanks(ranking *ModelRanking) (tasks []string, most int) {
	if len(c.Clients) == 0 || ranking == nil {
		return nil, 0
	}
	for i := range c.Clients {
		most = max(most, c.HighestRank(&c.Clients[i]))
	}
	for _, name := range slices.Sorted(maps.Keys(ranking.Tasks)) {
		if rank := ranking.Tasks[name].Rank; rank != nil && *rank > most {
			tasks = append(tasks, name)
		}
	}
	return tasks, most
}

// ClientRankCut is a task that a client is bound to get, but not with the rank of the task.
type ClientRankCut struct {
	Client, Task  string
	Rank, Highest int
}

// ClientRankCuts lists the clients, each by itself, whose requests run with a lower rank than the
// task that they are for: the one that stands in for names that nothing knows, or every task if
// none has a rank that the client may claim.
func (c *Config) ClientRankCuts(ranking *ModelRanking) []ClientRankCut {
	if ranking == nil || len(ranking.Tasks) == 0 {
		return nil
	}
	var cuts []ClientRankCut
	for i := range c.Clients {
		client := &c.Clients[i]
		highest := c.HighestRank(client)
		above := func(task string) bool {
			rank := ranking.Tasks[task].Rank
			return rank != nil && *rank > highest
		}
		tasks := slices.DeleteFunc(slices.Sorted(maps.Keys(ranking.Tasks)), func(task string) bool { return !above(task) })
		if client.AnyModel != "" || len(tasks) < len(ranking.Tasks) {
			standIn := cmp.Or(client.AnyModel, c.DefaultModel, DefaultModelName)
			tasks = slices.DeleteFunc(tasks, func(task string) bool { return task != standIn })
		}
		for _, task := range tasks {
			cuts = append(cuts, ClientRankCut{Client: client.Name, Task: task, Rank: *ranking.Tasks[task].Rank, Highest: highest})
		}
	}
	return cuts
}

const clientsKey = "clients"

// AllHosts lets a client use every endpoint, also those that are added later and linked
// gateways.
const AllHosts = "all"

// validateClients fails on what would silently leave Olla more open than its config says.
// Elsewhere an unknown key only loses a setting, and is reported as a warning.
func (c *Config) validateClients() error {
	for _, key := range c.UnknownKeys {
		name := key.Path[strings.LastIndexByte(key.Path, '.')+1:]
		if belongsToClient(name) && !strings.HasPrefix(key.Path, clientsKey+"[") {
			// Only the name: what it stands under may be a key in the wrong place.
			return fmt.Errorf("%s in line %d is not under a client, so it would limit nobody; check the indentation: keychain and hosts belong under an entry of %q, excluded under an endpoint in a keychain", strings.ToLower(name), key.Line, clientsKey)
		}
		if strings.HasPrefix(key.Path, clientsKey+"[") || strings.HasPrefix(key.Path, clientsKey+".") {
			return fmt.Errorf("unknown key %s; nothing under clients may be misspelt", key)
		}
		if looksLikeClients(key.Path) {
			return fmt.Errorf("unknown key %s: did you mean a top-level %q? Without it Olla needs no key", key, clientsKey)
		}
	}
	if c.Server.RequireClients && len(c.Clients) == 0 {
		return errors.New("server.require_clients is set but no clients are configured")
	}
	return nil
}

// looksLikeClients recognises the section one slip away from its name, or put under
// another one.
func looksLikeClients(path string) bool {
	return path[strings.LastIndexByte(path, '.')+1:] == clientsKey || isNearly(path, clientsKey)
}

// belongsToClient recognises the settings that say which hosts a client may use. Anywhere else
// they have no effect, and a client that has lost them may use every host.
func belongsToClient(name string) bool {
	return isNearly(name, "keychain") || strings.EqualFold(name, "hosts") || strings.EqualFold(name, "excluded")
}

// isNearly reports whether name is setting, but for its case or one slip.
func isNearly(name, setting string) bool {
	name = strings.ToLower(name)
	if name == setting {
		return true
	}
	for i := range len(setting) + 1 {
		head, tail := setting[:i], setting[i:]
		if tail != "" && (name == head+tail[1:] || // one letter missing
			len(name) == len(setting) && name[:i] == head && name[i+1:] == tail[1:]) { // or wrong
			return true
		}
		if len(tail) > 1 && name == head+tail[1:2]+tail[:1]+tail[2:] { // two swapped
			return true
		}
		if len(name) == len(setting)+1 && name[:i]+name[i+1:] == setting { // one too many
			return true
		}
	}
	return false
}

// KeychainEntry is what a client's requests carry to one endpoint: a key of its own, or
// with Shared the endpoint's own auth.
type KeychainEntry struct {
	Key     string `yaml:"key,omitempty"`
	KeyFile string `yaml:"key_file,omitempty"`
	// MaxConcurrent is the client's max_concurrent on this endpoint alone.
	MaxConcurrent int  `yaml:"max_concurrent,omitempty"`
	Shared        bool `yaml:"shared,omitempty"`
	// Excluded keeps a client that MayUseAll away from this endpoint.
	Excluded bool `yaml:"excluded,omitempty"`
}

// MayUseAll reports whether c may use every endpoint that its keychain does not exclude. A
// client that says nothing about them may, so that a name and a key are enough.
func (c *ClientConfig) MayUseAll() bool {
	return c.Hosts == AllHosts || c.Hosts == "" && c.Keychain == nil
}

// checkClientsAreClear refuses a keychain or hosts without a value. Decoded they look like
// missing ones, which open every host, and may be the rest of a list that somebody took out.
func checkClientsAreClear(data []byte) error {
	var file struct {
		Clients []struct {
			Name     string    `yaml:"name"`
			Keychain yaml.Node `yaml:"keychain"`
			Hosts    yaml.Node `yaml:"hosts"`
		} `yaml:"clients"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return withoutValues(err)
	}
	for i := range file.Clients {
		c := &file.Clients[i]
		for _, setting := range []struct {
			node *yaml.Node
			name string
		}{{&c.Keychain, "keychain"}, {&c.Hosts, "hosts"}} {
			if isBlank(setting.node) {
				return fmt.Errorf("client %q: %s has no value, which is unclear; leave the line out to let the client use all endpoints, or write keychain: {} for none", c.Name, setting.name)
			}
		}
	}
	return nil
}

// isBlank reports whether a setting is there without a value.
func isBlank(node *yaml.Node) bool {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	return node.Kind == yaml.ScalarNode && (node.ShortTag() == "!!null" || node.Value == "")
}

// Entry returns what c has for a configured endpoint, and false if it may not use that one.
// This is the one place that says what MayUseAll means: the endpoint's own auth, unless the
// keychain says otherwise.
func (c *ClientConfig) Entry(endpoint string) (KeychainEntry, bool) {
	entry, listed := c.Keychain[endpoint]
	if !c.MayUseAll() {
		return entry, listed
	}
	switch {
	case !listed:
		entry.Shared = true
	case entry.Key == "" && entry.KeyFile == "" && entry.MaxConcurrent > 0:
		entry.Shared = true // it is there for the limit
	}
	return entry, !entry.Excluded
}
