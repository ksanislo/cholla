package domain

import (
	"testing"
	"time"
)

func TestAvailabilityLimit(t *testing.T) {
	loaded := func(model string, slots int64) BackendState {
		return BackendState{At: time.Now(), Loaded: []string{model}, Slots: map[string]int64{model: slots}}
	}
	empty := BackendState{At: time.Now(), Slots: map[string]int64{}}
	old := loaded("big", 16)
	old.At = time.Now().Add(-time.Hour)
	for _, tt := range []struct {
		name, model      string
		reports          []BackendState
		configured, want int64
	}{
		{name: "says nothing", reports: []BackendState{{At: time.Now(), Loaded: []string{"big"}}}, model: "big"},
		{name: "says nothing, configured", reports: []BackendState{{At: time.Now()}}, model: "big", configured: 4, want: 4},
		{name: "never asked", configured: 4, want: 4},
		{name: "from the backend", reports: []BackendState{loaded("big", 16)}, model: "BIG", want: 16},
		{name: "configured is an upper limit", reports: []BackendState{loaded("big", 16)}, model: "big", configured: 12, want: 12},
		{name: "and no more than that", reports: []BackendState{loaded("small", 8)}, model: "small", configured: 12, want: 8},
		{name: "goes with the model", reports: []BackendState{loaded("big", 16), loaded("small", 8)}, model: "big", want: 16},
		{name: "a name it does not know", reports: []BackendState{loaded("big", 16), loaded("small", 8)}, model: "nick", want: 8},
		{name: "an unloaded model it knows", reports: []BackendState{loaded("big", 16), empty}, model: "big", want: 16},
		{name: "one to load an unknown model", reports: []BackendState{loaded("big", 16), empty}, model: "new", want: 1},
		{name: "unless configured", reports: []BackendState{empty}, model: "new", configured: 4, want: 4},
		{name: "without a model", reports: []BackendState{loaded("big", 16), empty}, want: 16},
		{name: "silent for long", reports: []BackendState{old}, model: "new", want: 16},
		{name: "a number missing once", reports: []BackendState{loaded("big", 16), {At: time.Now(), Loaded: []string{"big"}, Slots: map[string]int64{}}}, model: "big", want: 16},
	} {
		a := NewAvailability(nil, false, 0)
		for _, report := range tt.reports {
			a.SetBackend(report)
		}
		if got := a.Limit(tt.configured, tt.model); got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, got, tt.want)
		}
	}
	var none *Availability
	if none.Limit(3, "m") != 3 {
		t.Error("without an Availability the configured limit holds")
	}
}

func TestReliableContext(t *testing.T) {
	for _, tt := range []struct {
		name                       string
		reported, configured, want int64
		unproven                   bool
	}{
		{name: "nobody says"},
		{name: "the operator says", configured: 8, want: 8},
		{name: "the backend says", reported: 9, want: 9},
		{name: "the smaller counts", reported: 9, configured: 8, want: 8},
		{name: "a mere maximum is not enough", reported: 9, unproven: true},
		{name: "unless the operator vouches for it", reported: 9, configured: 20, unproven: true, want: 9},
	} {
		e := &Endpoint{ContextSize: tt.configured, Availability: NewAvailability(nil, false, 0)}
		e.Availability.SetBackend(BackendState{At: time.Now(), Contexts: map[string]int64{"m": tt.reported}, ContextsUnproven: tt.unproven})
		e.Availability.SetBackend(BackendState{At: time.Now()}) // unloaded since
		if got := e.ReliableContext("M"); got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, got, tt.want)
		}
	}
}

func TestReliableContext_Peer(t *testing.T) {
	e := &Endpoint{Peer: true, Availability: NewAvailability(nil, false, 0)}
	e.Availability.SetPromised(map[string]PeerContext{"M": {Tokens: 9}, "older": {}, "mixed": {Tokens: 9, Open: true}, "silent": {Open: true}})
	check := func(model string, configured, want int64) {
		t.Helper()
		e.ContextSize = configured
		if got := e.ReliableContext(model); got != want {
			t.Errorf("%s with %d configured: got %d, want %d", model, configured, got, want)
		}
	}
	check("m", 0, 9)
	check("m", 8, 8)
	check("m", 10, 9)
	check("older", 0, 0)
	check("older", 8, 8)
	check("mixed", 0, 9)
	check("mixed", 8, 8)
	check("mixed", 10, 10) // the operator vouches for the host that does not say
	check("silent", 0, 0)
	check("silent", 10, 10)
	if e.Availability.ContextOf("m") != 0 {
		t.Error("it says nothing about what is too long there")
	}
	e.Availability.SetPromised(map[string]PeerContext{"m": {}})
	check("m", 0, 0)
	e.Availability = nil
	check("m", 7, 7)
}

// What a host lists for a model that it has not run counts until it knows better.
func TestReliableContext_Listed(t *testing.T) {
	a := NewAvailability(nil, false, 0)
	e := &Endpoint{Availability: a}
	list := []InstalledModel{{Name: "M", Context: 900, Untried: true}}
	a.SetInstalled(list)
	if got := e.ReliableContext("m"); got != 900 || !a.NotLoaded()[0].Untried {
		t.Errorf("got %d", got)
	}
	a.SetBackend(BackendState{At: time.Now(), Loaded: []string{"m"}, Contexts: map[string]int64{"m": 500}})
	a.SetBackend(BackendState{At: time.Now()})
	a.SetInstalled(list)
	if got := e.ReliableContext("m"); got != 500 {
		t.Errorf("got %d, but it has found out that less fits", got)
	}
}

func TestParseNeededContext(t *testing.T) {
	for header, want := range map[string]int64{"524288": 524288, "": 0, "0": 0, "-5": 0, "256K": 0, "99999999999999999999": 0} {
		if got := ParseNeededContext(header); got != want {
			t.Errorf("%q: got %d, want %d", header, got, want)
		}
	}
}
