package discovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// listRegistry keeps the last list of each endpoint.
type listRegistry struct {
	*mockModelRegistry
	names map[string][]string
	calls int
}

func (r *listRegistry) RegisterModels(_ context.Context, url string, models []*domain.ModelInfo) error {
	r.calls++
	r.names[url] = namesOf(models)
	return nil
}

func TestPeerNames(t *testing.T) {
	entry := func(name, kind string) string { return fmt.Sprintf(`{"id":%q,"object":"model","kind":%q}`, name, kind) }
	bodies := map[string]string{}
	repo := NewStaticEndpointRepository()
	var configs []config.EndpointConfig
	for _, name := range []string{"own", "north", "south"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"object":"list","version":1,"data":[` + bodies[name] + `]}`))
		}))
		defer srv.Close()
		configs = append(configs, config.EndpointConfig{Name: name, URL: srv.URL, Type: "openai-compatible", Peer: name != "own"})
	}
	if err := repo.LoadFromConfig(t.Context(), configs); err != nil {
		t.Fatal(err)
	}
	all, err := repo.GetAll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	endpoints := map[string]*domain.Endpoint{}
	for _, e := range all {
		endpoints[e.Name] = e
	}
	var log bytes.Buffer
	registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
	styled := logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(&log, nil)))
	service := NewModelDiscoveryService(NewHTTPModelDiscoveryClient(createTestProfileFactory(t), createTestLogger(), http.DefaultClient), repo, registry, DiscoveryConfig{Timeout: DefaultTimeout}, styled)
	list := func(name string, entries ...string) {
		t.Helper()
		bodies[name] = strings.Join(entries, ",")
		if err := service.DiscoverEndpoint(t.Context(), endpoints[name]); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when, name string, want ...string) {
		t.Helper()
		if got := registry.names[endpoints[name].URLString]; !slices.Equal(slices.Sorted(slices.Values(got)), want) {
			t.Errorf("%s: %s offers %v, want %v", when, name, got, want)
		}
	}
	north := []string{entry("default", "alias"), entry("Big", "alias"), entry("small", "model"), entry("min:big", "quality")}

	list("north", north...)
	check("nothing else known", "north", "Big", "default", "min:big", "small")
	list("own", entry("big:latest", ""), entry("small", ""))
	check("an own host has the model", "north", "default", "min:big", "small")
	check("an own host", "own", "big:latest", "small")

	tasks := func(names ...string) NameUseFn {
		return func(name string) domain.NameUse {
			if slices.Contains(names, name) {
				return domain.NameDefined
			}
			return domain.NameUnused
		}
	}
	service.SetOwnNames(t.Context(), tasks("default", "chat"))
	check("a task here", "north", "min:big", "small")
	list("north", append(north, entry("chat", "model"))...)
	check("the report changes", "north", "min:big", "small")

	list("south", entry("chat", "model"), entry("far", "model"), entry("small", "alias"))
	check("a second peer", "south", "far")
	list("north", append(north, entry("far", "alias"))...)
	check("a model of another peer", "north", "min:big", "small")

	calls := registry.calls
	for range 3 {
		list("north", append(north, entry("chat", "model"), entry("far", "alias"))...)
	}
	service.SetOwnNames(t.Context(), tasks("default", "chat"))
	if got := registry.calls - calls; got != 3 {
		t.Errorf("%d registrations for three lists", got)
	}
	for name, want := range map[string]int{"Big": 1, "default": 1, "chat": 2, "far": 1} {
		told := 0
		for line := range strings.Lines(log.String()) {
			if _, names, ok := strings.Cut(line, "names="); ok {
				names, _, _ = strings.Cut(names, " fix=")
				if !slices.Contains(strings.Split(strings.Trim(names, "\"\n"), ", "), name) {
					continue
				}
				told++
			}
		}
		if told != want {
			t.Errorf("%s was warned about %d times, want %d, once for each peer:\n%s", name, told, want, log.String())
		}
	}

	for name, want := range map[string]bool{"Big": true, "far": true, "small": true, "default": false, "chat": false} {
		if got := strings.Contains(log.String(), fmt.Sprintf("'%s': ['%[1]s', 'NAME-THERE']", name)); got != want {
			t.Errorf("%s: the log says how to use the peer for it: %v, want %v\n%s", name, got, want, log.String())
		}
	}

	leftOut := func() []string {
		return slices.Sorted(slices.Values(namesOf(endpoints["north"].Availability.LeftOut())))
	}
	if got := leftOut(); !slices.Equal(got, []string{"Big", "chat", "default", "far"}) {
		t.Errorf("known as left out: %v", got)
	}
	service.SetOwnNames(t.Context(), tasks())
	check("given up here", "north", "chat", "default", "min:big", "small")
	if got := leftOut(); !slices.Equal(got, []string{"Big", "far"}) {
		t.Errorf("still known as left out: %v", got)
	}

	many := make([]string, 0, 2*maxHeldNames)
	for i := range 2 * maxHeldNames {
		many = append(many, entry(fmt.Sprintf("x%d", i), "alias"))
	}
	service.SetOwnNames(t.Context(), func(string) domain.NameUse { return domain.NameDefined })
	list("south", many...)
	if got := len(service.listings.warned[endpoints["south"].URLString]); got > maxHeldNames {
		t.Errorf("%d names of a peer are remembered", got)
	}

	service.modelRegistry = &mockModelRegistry{registerError: errors.New("full")}
	if err := service.DiscoverEndpoint(t.Context(), endpoints["own"]); err == nil {
		t.Error("a failed registration must be reported")
	}
}

// What the log asks for must not be there already, whatever was known when the lists were read.
func TestPeerNames_AliasThatListsTheName(t *testing.T) {
	var log bytes.Buffer
	styled := logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(&log, nil)))
	registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
	service := NewModelDiscoveryService(nil, nil, registry, DiscoveryConfig{}, styled)
	peer := &domain.Endpoint{Name: "north", URLString: "http://north", Peer: true}
	for endpoint, models := range map[*domain.Endpoint][]*domain.ModelInfo{
		{Name: "own", URLString: "http://own"}: {{Name: "big-long-name"}, {Name: "other"}},
		peer:                                   {{Name: "big-long-name", NameOnly: true}, {Name: "other", NameOnly: true}, {Name: "big"}},
	} {
		if err := service.register(t.Context(), endpoint, models); err != nil {
			t.Fatal(err)
		}
	}
	if log.Len() > 0 {
		t.Errorf("told before the names here are known: %s", log.String())
	}
	for range 2 {
		service.SetOwnNames(t.Context(), func(name string) domain.NameUse {
			if name == "big-long-name" {
				return domain.NameListed
			}
			return domain.NameUnused
		})
	}
	if got := registry.names[peer.URLString]; !slices.Equal(got, []string{"big"}) {
		t.Errorf("the peer offers %v", got)
	}
	lines := slices.Sorted(strings.Lines(log.String()))
	if len(lines) != 2 {
		t.Fatalf("want one line for each name:\n%s", log.String())
	}
	for _, line := range lines {
		listed := strings.Contains(line, "names=big-long-name")
		if strings.Contains(line, "level=INFO") != listed || strings.Contains(line, "model_aliases") == listed {
			t.Errorf("wrong level or hint: %s", line)
		}
	}
}

// A pattern stands for every name that is no model here, also for those a peer has.
func TestPeerNames_Patterns(t *testing.T) {
	uses := map[string]domain.NameUse{"p-ranked": domain.NameRanked, "p-far": domain.NamePattern, "p-own": domain.NamePattern}
	model := func(name string, nameOnly bool) *domain.ModelInfo {
		return &domain.ModelInfo{Name: name, NameOnly: nameOnly}
	}
	host := &domain.Endpoint{Name: "own", URLString: "http://own"}
	peer := &domain.Endpoint{Name: "north", URLString: "http://north", Peer: true}
	other := &domain.Endpoint{Name: "south", URLString: "http://south", Peer: true}
	registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
	service := NewModelDiscoveryService(nil, nil, registry, DiscoveryConfig{}, createTestLogger())
	service.SetOwnNames(t.Context(), func(name string) domain.NameUse { return uses[name] })
	register := func(endpoint *domain.Endpoint, models ...*domain.ModelInfo) {
		t.Helper()
		if err := service.register(t.Context(), endpoint, models); err != nil {
			t.Fatal(err)
		}
	}
	register(peer, model("p-ranked", false), model("p-far", false), model("p-own", false), model("free", false))
	register(other, model("p-far", false), model("p-own", true))
	if got := registry.names[peer.URLString]; !slices.Equal(got, []string{"p-ranked", "free"}) {
		t.Errorf("before the own host is known: %v", got)
	}
	register(host, model("p-own", false))
	if got := registry.names[peer.URLString]; !slices.Equal(got, []string{"p-ranked", "p-own", "free"}) {
		t.Errorf("a model of an own host: %v", got)
	}
	if got := registry.names[other.URLString]; len(got) != 0 {
		t.Errorf("a second peer has only names that are covered here: %v", got)
	}
}

// Many names of peers and many models of hosts must not multiply, since every list that is read
// settles all of them.
func TestPeerNames_Many(t *testing.T) {
	registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
	service := NewModelDiscoveryService(nil, nil, registry, DiscoveryConfig{}, createTestLogger())
	service.SetOwnNames(t.Context(), func(string) domain.NameUse { return domain.NameUnused })
	models := func(prefix string, count int, nameOnly bool) (all []*domain.ModelInfo) {
		for i := range count {
			all = append(all, &domain.ModelInfo{Name: fmt.Sprintf("%s-%d", prefix, i), NameOnly: nameOnly})
		}
		return all
	}
	register := func(name string, peer bool, list []*domain.ModelInfo) {
		t.Helper()
		if err := service.register(t.Context(), &domain.Endpoint{Name: name, URLString: "http://" + name, Peer: peer}, list); err != nil {
			t.Fatal(err)
		}
	}
	register("north", true, models("theirs", 30_000, true))
	for host := range 10 {
		register(fmt.Sprintf("host%d", host), false, models(fmt.Sprintf("m%d", host), 200, false))
	}
	// The best of a few, so that a busy machine does not count. It is a few milliseconds, or
	// more than a second when each name is looked for in all lists.
	best := time.Hour
	for range 3 {
		began := time.Now()
		register("host0", false, models("m0", 200, false))
		best = min(best, time.Since(began))
	}
	if best > 500*time.Millisecond {
		t.Errorf("settling took %s", best)
	}
}
