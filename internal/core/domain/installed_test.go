package domain

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestExpectLoad(t *testing.T) {
	ready := func(model string) BackendState { return BackendState{Loaded: []string{model}} }
	switching := func(model string) BackendState { return BackendState{Paused: "switching", Coming: model} }
	for _, tt := range []struct {
		name    string
		ask     string
		after   time.Duration
		report  *BackendState // nil is silence
		paused  string
		mayLoad bool
		swaps   bool
	}{
		{name: "busy, not loading", ask: "Old", mayLoad: true},
		{name: "not installed", ask: "Other", mayLoad: true},
		{name: "port closed", ask: "New", after: time.Minute, paused: "switching", mayLoad: true, swaps: true},
		{name: "silent for too long", ask: "New", after: 6 * time.Minute, mayLoad: true},
		{name: "on its way", ask: "New", after: time.Minute, report: new(switching("New")), paused: "switching", mayLoad: true, swaps: true},
		{name: "loaded", ask: "New", after: time.Minute, report: new(ready("new")), mayLoad: true},
		{name: "not begun yet", ask: "New", after: 10 * time.Second, report: new(ready("old")), paused: "switching", mayLoad: true, swaps: true},
		{name: "given up", ask: "New", after: time.Minute, report: new(ready("old"))},
		{name: "failed", ask: "New", after: time.Minute, report: &BackendState{Paused: "failed"}, paused: "failed"},
		{name: "another load instead", ask: "New", after: time.Minute, report: new(switching("Third")), paused: "switching", mayLoad: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := NewAvailability(nil, false, 0)
				a.SetInstalled([]InstalledModel{{Name: "Old", Loaded: true}, {Name: "New"}, {Name: "Third"}})
				state := ready("old")
				state.At = time.Now()
				a.SetBackend(state)
				a.ExpectLoad(tt.ask)
				time.Sleep(tt.after)
				if tt.report != nil {
					tt.report.At = time.Now()
					a.SetBackend(*tt.report)
				}
				assert.Equal(t, tt.paused, a.Paused())
				assert.Equal(t, tt.swaps, a.Swapping())
				assert.Equal(t, tt.mayLoad, a.MayLoad("New"))
				if tt.swaps {
					assert.Equal(t, "New", a.Arriving())
				}
				if !tt.mayLoad {
					assert.Equal(t, []string{"Old"}, a.Loaded([]string{"New", "Old"}))
					time.Sleep(failedLoadPause)
					assert.True(t, a.MayLoad("New"), "it is tried again some time")
				}
			})
		})
	}
}

func TestSetInstalled_FactsBeforeALoad(t *testing.T) {
	a := NewAvailability(nil, false, 0)
	assert.Nil(t, a.NotLoaded())
	a.SetBackend(BackendState{At: time.Now(), Loaded: []string{"run"}, Slots: map[string]int64{"run": 2}, Contexts: map[string]int64{"run": 500}})
	a.SetInstalled([]InstalledModel{
		{Name: "Run", Loaded: true, Slots: 4, Context: 900, Unproven: true},
		{Name: "Rest", Slots: 8, Context: 700, Images: new(false), LoadTime: time.Minute},
	})
	assert.EqualValues(t, 2, a.Limit(0, "Run"), "the running model's own report counts")
	assert.EqualValues(t, 500, a.ContextOf("Run"))
	assert.EqualValues(t, 8, a.Limit(0, "Rest"))
	assert.EqualValues(t, 700, a.ContextOf("rest"))
	assert.True(t, a.ContextProven("rest"))
	can, known := a.ReadsImages("Rest")
	assert.Equal(t, []bool{false, true}, []bool{can, known})
	assert.True(t, a.HasBlindModel())
	rest := a.NotLoaded()
	assert.Len(t, rest, 1)
	a.KeepInstalled(func(name string) bool { return name == "Run" })
	assert.Empty(t, a.NotLoaded())
}
