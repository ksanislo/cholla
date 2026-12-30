package routing

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

func TestDiscoveryStrategy_WithoutDiscoveryService(t *testing.T) {
	log := logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler))
	healthy := []*domain.Endpoint{{Name: "a", URLString: "http://a"}}
	for fallback, want := range map[string]int{constants.FallbackBehaviorNone: 0, constants.FallbackBehaviorAll: 1} {
		s := NewDiscoveryStrategy(nil, config.ModelRoutingStrategyOptions{DiscoveryRefreshOnMiss: true, FallbackBehavior: fallback}, log)
		got, decision, _ := s.GetRoutableEndpoints(t.Context(), "unknown", healthy, nil)
		require.NotNil(t, decision)
		assert.Len(t, got, want)
	}
}
