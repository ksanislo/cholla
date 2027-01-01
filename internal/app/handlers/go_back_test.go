package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func rankedApp(t *testing.T, ranking string) *Application {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ranking.yaml")
	require.NoError(t, os.WriteFile(path, []byte(ranking), 0o600))
	cfg := config.DefaultConfig()
	cfg.ModelRankingFile, cfg.Proxy.LoadBalancer = path, "priority"
	require.NoError(t, cfg.Validate())
	app := &Application{Config: cfg, logger: &mockStyledLogger{}}
	app.liveNaming.Store(newModelNaming(cfg, cfg.Ranking(), app.logger))
	return app
}

// The model in a request from another Olla is that one's choice. What its client asked for is the
// task, and a client that named the model sends none.
func TestTaskFromAnotherOlla(t *testing.T) {
	t.Parallel()
	app := rankedApp(t, "ranking: [Big, Mid, Small]\ntasks: {best: Big, any: {at_least: Small, aliases: [old]}}\n")
	all := []string{"Small", "Mid", "Big"}
	for name, tt := range map[string]struct {
		task   string
		linked bool
		want   []string
	}{
		"one that needs the best":    {"best", true, []string{"Big"}},
		"one that needs little":      {"any", true, all},
		"by another name":            {"OLD", true, all},
		"one that is not known here": {"theirs", true, all},
		"none":                       {"", true, nil},
		"from a client":              {"best", false, nil},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		if tt.linked {
			r = r.WithContext(domain.WithViaOlla(r.Context()))
		}
		r.Header.Set(constants.HeaderXOllaTask, tt.task)
		var got []string
		if rule := app.linkedRule(r); rule != nil {
			got = rule.Models
		}
		assert.Equal(t, tt.want, got, name)
	}
}

type countedGoBack struct{ endpoints [][]*domain.Endpoint }

func (c *countedGoBack) GoBack(_ context.Context, endpoints []*domain.Endpoint, _ ...*domain.Endpoint) balancer.GoingBack {
	c.endpoints = append(c.endpoints, endpoints)
	return balancer.GoingBack{}
}
func (c *countedGoBack) IsNeeded(*domain.Endpoint) bool      { return false }
func (c *countedGoBack) GoBackFailed(*domain.Endpoint)       {}
func (c *countedGoBack) ForgetLoad(*domain.Endpoint, string) {}
func (c *countedGoBack) NamedToLoad([]*domain.Endpoint) (*domain.Endpoint, string) {
	return nil, ""
}
func (c *countedGoBack) NamedFailed(*domain.Endpoint, string)   {}
func (c *countedGoBack) IsComing(*domain.Endpoint, string) bool { return true }

func TestGoBack_NothingWithoutADefaultModel(t *testing.T) {
	t.Parallel()
	app, models := rankedApp(t, "ranking: [Big, Small]\ntasks: {any: Small}\n"), &countedGoBack{}
	newModelWatch(app, models).look(t.Context())
	assert.Equal(t, [][]*domain.Endpoint{nil}, models.endpoints, "no endpoint may have a target")
}

// loadsInTest says what is due and what is coming, and notes what becomes of it.
type loadsInTest struct {
	countedGoBack
	due    []*domain.Endpoint
	coming map[string]bool
	said   []string
}

func (l *loadsInTest) GoBack(context.Context, []*domain.Endpoint, ...*domain.Endpoint) balancer.GoingBack {
	return balancer.GoingBack{}
}
func (l *loadsInTest) IsComing(e *domain.Endpoint, _ string) bool { return l.coming[e.Name] }
func (l *loadsInTest) NamedToLoad(free []*domain.Endpoint) (*domain.Endpoint, string) {
	for _, due := range l.due {
		if slices.Contains(free, due) && !due.Availability.Withheld() {
			return due, "small"
		}
	}
	return nil, ""
}
func (l *loadsInTest) NamedFailed(e *domain.Endpoint, _ string) {
	l.said = append(l.said, "failed "+e.Name)
}

// A request of our own that waits holds up none of the other hosts, and only one host loads.
func TestModelWatch_OneHostDoesNotHoldUpTheOthers(t *testing.T) {
	t.Parallel()
	held := map[string]*atomic.Bool{"a": {}, "b": {}}
	var endpoints []*domain.Endpoint
	for _, name := range []string{"a", "b"} {
		endpoints = append(endpoints, &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, Availability: domain.NewAvailability(func() []domain.Hold {
			if held[name].Load() {
				return []domain.Hold{{Note: "held"}}
			}
			return nil
		}, false, 0)})
	}
	for name, tt := range map[string]struct {
		loads bool // a loads, rather than that its request waits
		held  bool
		want  []string
	}{
		"it loads":                   {loads: true, want: []string{"a"}},
		"it loads and is held":       {loads: true, held: true, want: []string{"a", "b"}},
		"it only waits, and is held": {held: true, want: []string{"a", "b"}},
		"it only waits":              {want: []string{"a", "b"}},
	} {
		app := &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}, repository: &mockStatusEndpointRepository{endpoints: endpoints}}
		app.liveNaming.Store(newModelNaming(app.Config, nil, app.logger))
		held["a"].Store(false)
		time.Sleep(1100 * time.Millisecond) // for as long as what was seen of a hold counts
		models := &loadsInTest{due: endpoints, coming: map[string]bool{}}
		w := newModelWatch(app, models)
		asked := make(chan string, 4)
		w.ask = func(ctx context.Context, e *domain.Endpoint, _ string) *core.DiscardedAnswer {
			asked <- e.Name
			<-ctx.Done()
			return core.NewDiscardedAnswer()
		}
		assert.True(t, w.look(t.Context()), name)
		var got []string
		select {
		case first := <-asked:
			got = append(got, first)
		case <-time.After(5 * time.Second):
			t.Fatal("nobody was asked")
		}
		models.coming["a"] = tt.loads
		if tt.held {
			held["a"].Store(true)
			time.Sleep(1100 * time.Millisecond)
		}
		w.look(t.Context())
		select {
		case other := <-asked:
			got = append(got, other)
		case <-time.After(100 * time.Millisecond):
		}
		assert.Equal(t, tt.want, got, name)
		if a := w.running["http://a"]; a != nil {
			assert.Equal(t, len(tt.want) > 1, a.ended, "%s: it would load at the same time once it is let in", name)
		}
		if tt.held {
			w.look(t.Context())
			assert.Empty(t, models.said, "%s: a hold is no failure", name)
		}
		for _, load := range w.running {
			load.once.End()
		}
		w.end()
	}
}
