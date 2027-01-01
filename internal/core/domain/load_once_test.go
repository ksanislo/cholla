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

func TestWithheldAndForgetLoad(t *testing.T) {
	t.Parallel()
	for paused, want := range map[string]bool{"": false, "loading": false, PausedFailed: false, PausedBlocked: true, PausedForCards: true} {
		a := NewAvailability(nil, false, 0)
		a.SetBackend(BackendState{At: time.Now(), Paused: paused})
		assert.Equal(t, want, a.Withheld(), paused)
	}
	assert.True(t, NewAvailability(func() []Hold { return []Hold{{Note: "held"}} }, false, 0).Withheld())
	assert.False(t, (*Availability)(nil).Withheld())

	a := NewAvailability(nil, false, 0)
	a.SetInstalled([]InstalledModel{{Name: "Small"}, {Name: "Big"}})
	a.ExpectLoad("small")
	assert.True(t, a.Swapping())
	a.ForgetLoad("big")
	assert.True(t, a.Swapping(), "another one")
	a.ForgetLoad("SMALL")
	assert.False(t, a.Swapping())
}

// A load that somebody else's took the place of is over, whether or not a report has shown that one.
func TestLostLoad(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		reports []BackendState
		lost    bool
		over    bool
	}{
		"it has not begun":               {reports: []BackendState{{Loaded: []string{"big"}}}},
		"it goes on":                     {reports: []BackendState{{Paused: "loading", Coming: "small"}}},
		"it is done":                     {reports: []BackendState{{Paused: "loading", Coming: "small"}, {Loaded: []string{"small"}}}, over: true},
		"another one is being loaded":    {reports: []BackendState{{Paused: "loading", Coming: "small"}, {Paused: "loading", Coming: "big"}}, lost: true, over: true},
		"another one has been loaded":    {reports: []BackendState{{Paused: "loading", Coming: "small"}, {Loaded: []string{"big"}}}, lost: true, over: true},
		"nobody says what it is loading": {reports: []BackendState{{Paused: "loading"}, {Loaded: []string{"big"}}}},
	} {
		a := NewAvailability(nil, false, 0)
		a.SetInstalled([]InstalledModel{{Name: "small"}, {Name: "big"}})
		began := time.Now()
		a.ExpectLoad("small")
		for i := range tt.reports {
			tt.reports[i].At = time.Now()
			a.SetBackend(tt.reports[i])
		}
		assert.Equal(t, tt.over, !a.Swapping(), name)
		assert.Equal(t, tt.lost, a.LostLoadSince("Small", began), name)
		assert.False(t, a.LostLoadSince("small", time.Now()), name)
		assert.True(t, a.MayLoad("small"), "%s: that is no failure", name)
	}
}
