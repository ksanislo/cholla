package domain

import (
	"reflect"
	"testing"
	"time"
)

// remembered shows a host that was asked before this Olla was started and has not been since.
func remembered(t *testing.T) *Availability {
	t.Helper()
	a := NewAvailability(nil, false, 0)
	a.Remember(time.Now().Add(-time.Hour))
	a.RememberShown([]ShownModel{{Name: "Big", Quant: "Q4_K", Context: 4096}, {Name: "plain"}, {Name: "Ghost", Quant: "Q4_K", Context: 4096}})
	return a
}

func TestShownQuantAndContext(t *testing.T) {
	a := remembered(t)
	if got := a.ShownQuant("big"); got != "Q4_K" {
		t.Errorf("quant = %q, want the one that was remembered", got)
	}
	if got := a.ShownContext("BIG"); got != 4096 {
		t.Errorf("context = %d, want the one that was remembered", got)
	}
	if got := a.ShownQuant("plain"); got != "" {
		t.Errorf("quant of a model the host said nothing of = %q, want nothing", got)
	}
	if got := a.ShownContext("plain"); got != 0 {
		t.Errorf("context of a model the host said nothing of = %d, want nothing", got)
	}
	if got := a.ShownQuant("never-heard-of"); got != "" || a.ShownContext("never-heard-of") != 0 {
		t.Error("a model nobody named shows nothing")
	}

	// What the host says itself is the newest.
	a.SetInstalled([]InstalledModel{{Name: "Big", Quant: "Q8_0", Context: 8192}})
	if got, want := a.ShownQuant("big"), "Q8_0"; got != want {
		t.Errorf("quant = %q, want %q", got, want)
	}
	if got, want := a.ShownContext("big"), int64(8192); got != want {
		t.Errorf("context = %d, want %d", got, want)
	}
	a.Recalled() // it has listed its models again
	if got, want := a.ShownQuant("ghost"), ""; got != want {
		t.Errorf("quant = %q of a model it never named, want %q", got, want)
	}
	if got := a.ShownContext("ghost"); got != 0 {
		t.Errorf("context = %d of a model it never named, want none of the old one", got)
	}

	var none *Availability
	if none.ShownQuant("big") != "" || none.ShownContext("big") != 0 {
		t.Error("without an Availability nothing is shown")
	}
}

// The remembered numbers are for the eye only: nothing that a request is judged by may read
// them, since the host may say something else by the time it comes back.
func TestRememberedShown_KeptOutOfTheRest(t *testing.T) {
	bare := NewAvailability(nil, false, 0)
	a := remembered(t)
	e := &Endpoint{ContextSize: 100000, Availability: a}
	plain := &Endpoint{ContextSize: 100000, Availability: bare}

	if got, want := a.About("big"), bare.About("big"); !reflect.DeepEqual(got, want) {
		t.Errorf("About = %+v, want %+v as without them", got, want)
	}
	if got, want := a.Limit(3, "big"), bare.Limit(3, "big"); got != want {
		t.Errorf("Limit = %d, want %d", got, want)
	}
	if got, want := a.MostPlaces(3), bare.MostPlaces(3); got != want {
		t.Errorf("MostPlaces = %d, want %d", got, want)
	}
	if got, want := e.ReliableContext("big"), plain.ReliableContext("big"); got != want {
		t.Errorf("ReliableContext = %d, want %d", got, want)
	}
	if got, want := a.Loaded([]string{"big"}), bare.Loaded([]string{"big"}); !reflect.DeepEqual(got, want) {
		t.Errorf("Loaded = %v, want %v", got, want)
	}
	if got, want := a.NotLoaded(), bare.NotLoaded(); !reflect.DeepEqual(got, want) {
		t.Errorf("NotLoaded = %v, want %v", got, want)
	}
	gotCan, gotKnown := a.Can("big", NeedVision)
	wantCan, wantKnown := bare.Can("big", NeedVision)
	if gotCan != wantCan || gotKnown != wantKnown {
		t.Errorf("Can = %v, %v; want %v, %v", gotCan, gotKnown, wantCan, wantKnown)
	}
	if got, want := a.Quant("big"), bare.Quant("big"); got != want {
		t.Errorf("Quant = %q, want %q", got, want)
	}
	if got, want := a.ContextOf("big"), bare.ContextOf("big"); got != want {
		t.Errorf("ContextOf = %d, want %d", got, want)
	}
	if a.ListsInstalled() || bare.ListsInstalled() {
		t.Error("neither lists what it could load, so nothing here is about a load")
	}
}
