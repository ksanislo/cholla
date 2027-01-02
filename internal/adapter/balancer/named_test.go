package balancer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// byName is a request that names models[0], where the others may answer instead. on limits which
// endpoints have which of them, and all have all if it is nil.
func (f *swapFleet) byName(ctx context.Context, on map[string]string, models ...string) (context.Context, *domain.ModelChoice) {
	ctx, choice := f.atLeast(ctx, func(l *domain.ModelLevels) {
		l.Named = models[0]
		for _, other := range models[1:] {
			l.Level[other]++
		}
	}, models...)
	for name, has := range on {
		choice.Limit(f.endpoint(name).URLString, strings.Fields(has))
	}
	return ctx, choice
}

func (f *swapFleet) endpoint(name string) *domain.Endpoint {
	for _, endpoint := range f.endpoints {
		if endpoint.Name == name {
			return endpoint
		}
	}
	return nil
}

func TestNamed_Order(t *testing.T) {
	for name, tt := range map[string]struct {
		on      map[string]string
		running map[string]int
		loaded  []string
		want    string // where a request that cannot wait goes
		queued  string // the same with the queue, if it differs
	}{
		"where it is loaded":                              {loaded: []string{"big", "", "small"}, want: "c:small"},
		"an empty host before a better one":               {loaded: []string{"big", "", "big"}, want: "b:small"},
		"an idle host with a better one loads it":         {loaded: []string{"big", "big", "big"}, want: "a:small"},
		"one that is not busy":                            {loaded: []string{"big", "big", "big"}, running: map[string]int{"a": 1, "c": 1}, want: "b:small"},
		"all busy, a better one with a place":             {loaded: []string{"big", "big", "big"}, running: map[string]int{"a": 2, "b": 1, "c": 2}, want: "b:big"},
		"the nearest of these":                            {loaded: []string{"big", "mid", "big"}, running: map[string]int{"a": 1, "b": 1, "c": 1}, want: "b:mid"},
		"loaded but full, a better one with a place":      {loaded: []string{"small", "big", "big"}, running: map[string]int{"a": 2, "b": 1, "c": 2}, want: "b:big"},
		"no place anywhere":                               {loaded: []string{"small", "big", "big"}, running: map[string]int{"a": 2, "b": 2, "c": 2}, want: "a:small", queued: "none"},
		"only hosts that have it can load it":             {on: map[string]string{"a": "big", "b": "small big", "c": "big"}, loaded: []string{"big", "big", "big"}, want: "b:small"},
		"hosts without it, if the one with it is busy":    {on: map[string]string{"a": "big", "b": "small", "c": "big"}, loaded: []string{"", "mid", "big"}, running: map[string]int{"b": 1}, want: "c:big"},
		"a better one is not loaded for it":               {on: map[string]string{"a": "big", "b": "small", "c": "big"}, loaded: []string{"", "mid", ""}, running: map[string]int{"b": 2}, want: "b:small", queued: "none"},
		"with no host for the name left, levels are left": {on: map[string]string{"a": "big", "b": "big", "c": "mid"}, loaded: []string{"", "big", ""}, want: "b:big"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRankedFleet(time.Hour)
			f.report(tt.loaded...)
			for host, n := range tt.running {
				f.running(host, n)
			}
			ctx, choice := f.byName(t.Context(), tt.on, wantSmall...)
			endpoint, err := f.selector.Select(ctx, f.endpoints)
			require.NoError(t, err)
			model, _ := choice.Model(endpoint.URLString)
			assert.Equal(t, tt.want, endpoint.Name+":"+model)
		})
		t.Run(name+", with the queue", func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 2, 2, 2)
				g.models.SetRanking(testTiers, time.Hour, 0)
				g.report(tt.loaded...)
				for host, n := range tt.running {
					g.running(host, n)
				}
				ctx, choice := g.byName(t.Context(), tt.on, wantSmall...)
				want := tt.want
				if tt.queued != "" {
					want = tt.queued
				}
				got := "none"
				if place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints); err == nil {
					model, _ := choice.Model(place.Endpoint.URLString)
					got = place.Endpoint.Name + ":" + model
					place.Release()
				}
				assert.Equal(t, want, got)
			})
		})
	}
}

// Somebody always runs the better model, which has a place left. The name is answered by that, but
// not for ever.
func TestNamed_IsLoadedInTheEnd(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 3)
		g.models.SetRanking(testTiers, time.Hour, 0)
		loaded := "big"
		ask := func() string {
			g.report(loaded)
			ctx, choice := g.byName(t.Context(), nil, wantSmall...)
			place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
			require.NoError(t, err)
			place.Release()
			model, _ := choice.Model(place.Endpoint.URLString)
			return model
		}
		g.running("a", 1)
		assert.Equal(t, "big", ask())
		time.Sleep(busyModelPatience / 2)
		assert.Equal(t, "big", ask())
		time.Sleep(busyModelPatience / 2)
		assert.Equal(t, "small", ask(), "as long as it would have waited if no other could answer")
		loaded = "small"
		assert.Equal(t, "small", ask())
		loaded = "big"
		assert.Equal(t, "big", ask(), "it has been loaded, so the time starts anew")
		time.Sleep(insteadEnds + time.Second)
		assert.Equal(t, "big", ask(), "nobody has asked for it meanwhile")
	})
}

// A conversation that a better model has answered gets the one that it names once that is possible.
func TestNamed_ConversationGoesBack(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), true, 2)
		g.models.SetRanking(testTiers, time.Hour, 0)
		say := func(loaded string) string {
			g.report(loaded)
			ctx, choice := g.byName(chatCtx(t, "small"), nil, wantSmall...)
			place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
			require.NoError(t, err)
			place.Release()
			model, _ := choice.Model(place.Endpoint.URLString)
			return model
		}
		g.running("a", 1)
		assert.Equal(t, "big", say("big"))
		assert.Equal(t, "big", say("big"))
		g.selector.DecrementConnections(g.endpoint("a"))
		assert.Equal(t, "small", say("big"))
	})
}

// What a better model answers for a lesser name is no reason to keep the better one.
func TestNamed_NeedsOnlyWhatItNames(t *testing.T) {
	f := newRankedFleet(time.Hour)
	f.report("big", "big", "big")
	for _, host := range []string{"a", "b", "c"} {
		f.running(host, 1)
	}
	ctx, _ := f.byName(t.Context(), nil, wantSmall...)
	endpoint, err := f.selector.Select(ctx, f.endpoints)
	require.NoError(t, err)
	assert.Nil(t, f.selector.ModelsOn(endpoint)[0].LastNeeded)
	f.ask(t, t.Context(), nil, wantBig...)
	assert.NotNil(t, f.selector.ModelsOn(endpoint)[0].LastNeeded)
}

// A name that is asked for now and then may always come while the better model is busy. It is
// loaded once a host is free, without anybody asking again.
func TestNamed_IsLoadedOnceAHostIsFree(t *testing.T) {
	for name, tt := range map[string]struct {
		then func(f *swapFleet) // after a better model has answered
		want string
	}{
		"free":                     {want: "a:small"},
		"still running":            {then: func(f *swapFleet) { f.running("a", 1) }, want: "none"},
		"a chat was there":         {then: func(f *swapFleet) { f.models.NoteUse(f.endpoint("a").URLString, []string{"big"}) }, want: "none"},
		"others were there":        {then: func(f *swapFleet) { f.models.NoteOthers(f.endpoint("a").URLString, "big", time.Now()) }, want: "none"},
		"after a while":            {then: func(f *swapFleet) { time.Sleep(insteadForgotten - time.Minute) }, want: "a:small"},
		"forgotten":                {then: func(f *swapFleet) { time.Sleep(insteadForgotten + time.Minute) }, want: "none"},
		"loaded elsewhere":         {then: func(f *swapFleet) { f.report("big", "small", "big"); f.report("big", "big", "big") }, want: "none"},
		"loaded elsewhere and now": {then: func(f *swapFleet) { f.models.SetLoaded(f.endpoint("b").URLString, []string{"small"}, time.Now()) }, want: "none"},
		"only used when loaded": {then: func(f *swapFleet) {
			f.endpoint("a").Availability = domain.NewAvailability(nil, true, 0)
		}, want: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 3, 3, 3)
				g.models.SetRanking(testTiers, time.Hour, 0)
				g.report("big", "big", "big")
				for _, host := range []string{"a", "b", "c"} {
					g.running(host, 1)
				}
				// b could load it too, but not for this client.
				ctx, choice := g.byName(t.Context(), map[string]string{"a": "small big", "b": "big", "c": "big"}, wantSmall...)
				place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, g.endpoints)
				require.NoError(t, err)
				place.Release()
				model, _ := choice.Model(place.Endpoint.URLString)
				assert.Equal(t, "big", model)
				for _, endpoint := range g.endpoints {
					g.selector.DecrementConnections(endpoint)
				}
				if tt.then != nil {
					tt.then(g.swapFleet)
				}
				if tt.want != "none" || name == "forgotten" {
					g.report("big", "big", "big")
				}
				got := "none"
				if endpoint, model := g.selector.NamedToLoad(g.endpoints); endpoint != nil {
					got = endpoint.Name + ":" + model
				}
				assert.Equal(t, tt.want, got)
			})
		})
	}
}

// A host that loses the model again at once, or cannot load it, is not asked over and over.
func TestNamed_TriesAreFarBetween(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 3, 3, 3)
		g.models.SetRanking(testTiers, time.Hour, 0)
		g.report("big", "big", "big")
		g.models.noteInstead("small", []string{g.endpoint("a").URLString}, time.Now())
		var tries []int
		for minute := range 5 * 60 {
			g.report("big", "big", "big")
			if endpoint, model := g.selector.NamedToLoad(g.endpoints); endpoint != nil {
				tries = append(tries, minute)
				g.selector.NamedFailed(endpoint, model)
			}
			time.Sleep(time.Minute)
		}
		assert.Equal(t, []int{0, 5, 15, 35, 75, 155}, tries)
	})
}
