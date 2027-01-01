package domain

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAvailability_NilRestrictsNothing(t *testing.T) {
	var a *Availability
	a.SetBackend(BackendState{Paused: "x"})
	a.PauseBackend("x")
	a.NoteActive(time.Now())
	if a.Paused() != "" || a.Holds() != nil || a.Others() != 0 || a.OnlyWhenLoaded() || len(a.Loaded([]string{"m"})) != 1 {
		t.Error("a nil Availability must allow everything")
	}
}

func TestAvailability_Paused(t *testing.T) {
	a := NewAvailability(nil, false, 0)
	a.PauseBackend("loading")
	if a.Paused() != "loading" {
		t.Errorf("got %q", a.Paused())
	}
	a.SetBackend(BackendState{At: time.Now().Add(-backendMaxAge - time.Second), Paused: "loading", Others: 3})
	if a.Paused() != "" || a.Others() != 0 {
		t.Error("an old report must not pause the endpoint for ever")
	}
}

func TestAvailability_StuckHoldCheckCountsAsHeld(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	a := NewAvailability(func() []Hold {
		close(entered)
		<-release
		return nil
	}, false, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Holds()
	}()
	<-entered
	if a.Paused() != "held" {
		t.Error("without an answer the endpoint must count as held")
	}
	close(release)
	<-done
	if a.Paused() != "" {
		t.Error("still held")
	}
}

func TestAvailability_Loaded(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name   string
		state  *BackendState
		idle   time.Duration
		active time.Time
		want   string
	}{
		{name: "nothing known"},
		{name: "loaded", state: &BackendState{At: now, Loaded: []string{"m"}}, want: "M"},
		{name: "old report", state: &BackendState{At: now.Add(-loadedMaxAge - time.Second), Loaded: []string{"m"}}},
		{name: "another model", state: &BackendState{At: now, Loaded: []string{"x"}}},
		{name: "paused", state: &BackendState{At: now, Loaded: []string{"m"}, Paused: "reloading"}},
		{name: "unloads soon", state: &BackendState{At: now, Loaded: []string{"m"}, UnloadsAt: now.Add(50 * time.Second)}},
		{name: "at work for longer than its idle time", state: &BackendState{At: now, Loaded: []string{"m"}, UnloadsAt: now, Running: 1}, want: "M"},
		{name: "unloads later", state: &BackendState{At: now, Loaded: []string{"m"}, UnloadsAt: now.Add(2 * time.Minute)}, want: "M"},
		{name: "never unloads", state: &BackendState{At: now, Loaded: []string{"m"}, StaysLoaded: true}, idle: time.Minute, want: "M"},
		{name: "no activity seen yet", state: &BackendState{At: now, Loaded: []string{"m"}}, idle: 10 * time.Minute},
		{name: "active lately", state: &BackendState{At: now, Loaded: []string{"m"}}, idle: 10 * time.Minute, active: now.Add(-8 * time.Minute), want: "M"},
		{name: "active too long ago", state: &BackendState{At: now, Loaded: []string{"m"}}, idle: 10 * time.Minute, active: now.Add(-9*time.Minute - time.Second)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewAvailability(nil, true, tt.idle)
			if tt.state != nil {
				a.SetBackend(*tt.state)
			}
			if !tt.active.IsZero() {
				a.NoteActive(tt.active)
			}
			if got := strings.Join(a.Loaded([]string{"M", ""}), ","); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A trial beside the live instance must not load anything, whatever the settings allow.
func TestAvailability_WithoutLoads(t *testing.T) {
	t.Parallel()
	now := time.Now()
	wanted := func(*Endpoint) []string { return []string{"M", "other"} }
	a := NewAvailability(nil, false, 0)
	all := []*Endpoint{{Name: "host", Availability: a}}
	a.SetBackend(BackendState{At: now, Loaded: []string{"m"}, UnloadsAt: now.Add(20 * time.Second)})
	if got := a.Loaded(wanted(nil)); len(got) != 2 {
		t.Fatalf("usually all may be asked for, got %v", got)
	}
	a.WithoutLoads()
	if got := a.Loaded(wanted(nil)); !slices.Equal(got, []string{"M"}) || len(AcceptingRequests(all, wanted)) != 1 {
		t.Errorf("only the loaded one may, got %v", got)
	}
	if a.OnlyWhenLoaded() || !a.NeedsLoaded() {
		t.Error("it is not reported as the setting")
	}
	if got := AcceptingRequests(all, func(*Endpoint) []string { return nil }); len(got) != 0 {
		t.Error("a request without a model could load one")
	}
	a.SetBackend(BackendState{At: now, Loaded: []string{"m"}, UnloadsAt: now.Add(3 * time.Second)})
	if got := a.Loaded(wanted(nil)); len(got) != 0 {
		t.Errorf("it may be unloaded on the way, got %v", got)
	}

	peer := NewAvailability(nil, false, 0).WithoutLoads()
	if got := peer.Loaded(wanted(nil)); len(got) != 0 {
		t.Errorf("nothing known, got %v", got)
	}
	peer.SetPromised(map[string]PeerContext{"m": {Loaded: true}, "Other": {}})
	if got := peer.Loaded(wanted(nil)); !slices.Equal(got, []string{"M"}) {
		t.Errorf("a place where it is loaded, got %v", got)
	}
}

func TestAvailability_AModelThatAppearsWasJustLoaded(t *testing.T) {
	a := NewAvailability(nil, true, 10*time.Minute)
	a.SetBackend(BackendState{At: time.Now()})
	a.SetBackend(BackendState{At: time.Now(), Loaded: []string{"m"}})
	if len(a.Loaded([]string{"m"})) != 1 {
		t.Error("a load is activity")
	}
}

func TestAcceptingRequests(t *testing.T) {
	loaded := NewAvailability(nil, true, 0)
	loaded.SetBackend(BackendState{At: time.Now(), Loaded: []string{"m"}})
	paused := NewAvailability(func() []Hold { return []Hold{{}} }, false, 0)
	endpoints := []*Endpoint{{Name: "plain"}, {Name: "held", Availability: paused}, {Name: "loaded", Availability: loaded}}
	names := func(model string) string {
		var got []string
		for _, e := range AcceptingRequests(endpoints, func(*Endpoint) []string { return []string{model} }) {
			got = append(got, e.Name)
		}
		return strings.Join(got, " ")
	}
	if got := names("m"); got != "plain loaded" {
		t.Error(got)
	}
	for _, model := range []string{"", "other"} {
		if got := names(model); got != "plain" {
			t.Errorf("%q: %s", model, got)
		}
	}
}
