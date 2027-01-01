package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestMayLoad(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		state *BackendState
		want  []bool
	}{
		"the model is there now":     {&BackendState{Loaded: []string{"small"}}, []bool{true, true, false}},
		"nothing is there":           {&BackendState{}, []bool{true, true, false}},
		"another model is there":     {&BackendState{Loaded: []string{"big"}}, []bool{true, false}},
		"the host does not say what": {nil, []bool{true, false}},
	} {
		endpoint := &Endpoint{Availability: NewAvailability(nil, false, 0)}
		if tt.state != nil {
			tt.state.At = time.Now()
			endpoint.Availability.SetBackend(*tt.state)
		}
		ctx, once := WithLoadOnce(t.Context())
		for i, want := range tt.want {
			assert.Equal(t, want, MayLoad(ctx, endpoint, "Small"), "%s: %d", name, i)
			assert.Equal(t, !want, once.GaveUp(), name)
			assert.Equal(t, !want, ctx.Err() != nil, name)
		}
		once.End()
		for range 5 {
			assert.True(t, MayLoad(t.Context(), endpoint, "small"), "that of a client may always")
		}
	}
}
