package constants

import (
	"testing"

	"github.com/thushan/olla/internal/core/domain"
)

func TestToldRank(t *testing.T) {
	t.Parallel()
	ctx := WithRequestRank(t.Context(), domain.RequestRank{Rank: 9, Claimed: true, Headers: []string{"X-Mine"}})
	for _, tt := range []struct {
		headers map[string]string
		want    int
		fixed   bool
	}{
		{nil, 9, false},
		{map[string]string{"X-Other": "3"}, 9, false},
		{map[string]string{"x_saguaro_rank": "3"}, 3, true},
		{map[string]string{"X-Saguaro-Priority": "Low"}, 0, true},
		{map[string]string{"X-Saguaro-Priority": "high", "X-Saguaro-Rank": "4"}, 4, true},
		{map[string]string{"X-Mine": "2"}, 2, true},
		{map[string]string{"X-Saguaro-Rank": "urgent"}, 5, true},
	} {
		e := &domain.Endpoint{Headers: tt.headers}
		_, fixed := FixedRank(ctx, e)
		if got, told := ToldRank(ctx, e); got != tt.want || !told || fixed != tt.fixed {
			t.Errorf("%v: %d %t %t", tt.headers, got, told, fixed)
		}
	}
	if _, told := ToldRank(t.Context(), &domain.Endpoint{}); told {
		t.Error("nobody has said a rank")
	}
}
