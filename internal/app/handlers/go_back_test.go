package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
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

func (c *countedGoBack) GoBack(_ context.Context, endpoints []*domain.Endpoint) balancer.GoingBack {
	c.endpoints = append(c.endpoints, endpoints)
	return balancer.GoingBack{}
}
func (c *countedGoBack) IsNeeded(*domain.Endpoint) bool { return false }
func (c *countedGoBack) GoBackFailed(*domain.Endpoint)  {}
func (c *countedGoBack) NamedToLoad([]*domain.Endpoint) (*domain.Endpoint, string) {
	return nil, ""
}
func (c *countedGoBack) NamedFailed(*domain.Endpoint, string)   {}
func (c *countedGoBack) IsComing(*domain.Endpoint, string) bool { return true }

func TestGoBack_NothingWithoutADefaultModel(t *testing.T) {
	t.Parallel()
	app, models := rankedApp(t, "ranking: [Big, Small]\ntasks: {any: Small}\n"), &countedGoBack{}
	app.goBack(t.Context(), models)
	assert.Equal(t, [][]*domain.Endpoint{nil}, models.endpoints, "no endpoint may have a target")
}
