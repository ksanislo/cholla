package balancer

import (
	"cmp"
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// goBackFleet is three hosts with half an hour after which they go back to small. Time is that of
// a bubble.
type goBackFleet struct {
	*swapFleet
	t *testing.T
}

func inGoBackFleet(t *testing.T, test func(t *testing.T, f *goBackFleet)) {
	t.Helper()
	inBubble(t, func(t *testing.T) { test(t, &goBackFleet{swapFleet: newRankedFleet(30 * time.Minute), t: t}) })
}

// after lets time pass. The hosts go on reporting loaded.
func (f *goBackFleet) after(d time.Duration, loaded ...string) *goBackFleet {
	time.Sleep(d)
	f.report(loaded...)
	return f
}

// look is what the timer does: a request for the default model, which may not be sent yet.
func (f *goBackFleet) look(endpoints ...*domain.Endpoint) string {
	f.t.Helper()
	return f.lookFor(testTiers, wantSmall, endpoints)
}

// The ranking of the tests below has four models, the last of which is the default one, so that
// going back to it is a step down from every other.
var recentTiers = map[string]int{"big": 0, "mid": 1, "small": 2, "tiny": 3}

var (
	needMid   = []string{"mid", "big"}
	needSmall = []string{"small", "mid", "big"}
	needTiny  = []string{"tiny", "small", "mid", "big"}
	needBig   = []string{"big"}
)

// inRecentFleet is inGoBackFleet where the hosts also look back for what was needed lately.
func inRecentFleet(t *testing.T, recentNeed time.Duration, test func(t *testing.T, f *goBackFleet)) {
	t.Helper()
	inBubble(t, func(t *testing.T) {
		f := newSwapFleet()
		f.models.SetRanking(recentTiers, 30*time.Minute, recentNeed)
		test(t, &goBackFleet{swapFleet: f, t: t})
	})
}

// lookFor is look for a task of its own on a ranking of its own.
func (f *goBackFleet) lookFor(tiers map[string]int, models []string, endpoints []*domain.Endpoint) string {
	f.t.Helper()
	ctx, _ := f.atLeastIn(f.t.Context(), tiers, nil, models...)
	return f.lookIn(ctx, endpoints)
}

// lookIn is look for a request of its own.
func (f *goBackFleet) lookIn(ctx context.Context, endpoints []*domain.Endpoint) string {
	f.t.Helper()
	if endpoints == nil {
		endpoints = f.endpoints
	}
	found := f.selector.GoBack(ctx, endpoints)
	if found.Endpoint == nil {
		return "none"
	}
	state := map[GoingBackState]string{GoingBackWaiting: "waiting", GoingBackReady: "ready", GoingBackLoading: "loading"}[found.State]
	return found.Endpoint.Name + ":" + found.Model + " " + state
}

// askForIn is askFor for a task of its own on a ranking of its own.
func (f *goBackFleet) askForIn(tiers map[string]int, name string, models ...string) string {
	f.t.Helper()
	ctx, choice := f.atLeastIn(f.t.Context(), tiers, nil, models...)
	return f.send(ctx, name, choice)
}

func TestGoBack_AfterHalfAnHour(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "small", "")
		assert.Equal(t, "none", f.look())
		assert.Equal(t, "none", f.after(29*time.Minute, "big", "small", "").look())
		assert.Equal(t, "a:small ready", f.after(2*time.Minute, "big", "small", "").look(), "since it was loaded")

		// The request for it, and what the host says then.
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		assert.Equal(t, "a:small loading", f.look())
		_, err := f.selector.Select(modelCtx(t, "big"), f.endpoints[:1])
		require.NoError(t, err)
		assert.False(t, f.selector.IsNeeded(f.endpoint("a")), "too late")
		assert.Equal(t, "none", f.after(5*time.Second, "small", "small", "").look())
	})
}

// askFor is a request that may only go to one host.
func (f *goBackFleet) askFor(name string, models ...string) string {
	f.t.Helper()
	return f.askForIn(testTiers, name, models...)
}

// send is a request that has ended when it returns.
func (f *goBackFleet) send(ctx context.Context, name string, choice *domain.ModelChoice) string {
	f.t.Helper()
	ctx, end := context.WithCancel(ctx)
	defer synctest.Wait()
	defer end()
	endpoint, err := f.selector.Select(ctx, []*domain.Endpoint{f.endpoint(name)})
	require.NoError(f.t, err)
	model, _ := choice.Model(endpoint.URLString)
	return endpoint.Name + ":" + model
}

func TestGoBack_WhatCountsAsNeed(t *testing.T) {
	byName := func(f *goBackFleet) { f.send(modelCtx(f.t, "big"), "a", domain.NewModelChoice(nil, nil)) }
	// What the handler and the retry handler have left of a general request, for its pictures, its
	// length or whatever else the small ones cannot do.
	only := func(models ...string) func(f *goBackFleet) {
		return func(f *goBackFleet) {
			ctx, choice := f.atLeast(f.t.Context(), nil, wantSmall...)
			choice.Limit(f.endpoint("a").URLString, models)
			choice.AllowLoading(2)
			assert.Equal(f.t, "a:big", f.send(ctx, "a", choice))
		}
	}
	fromOlla := func(models ...string) func(f *goBackFleet) {
		return func(f *goBackFleet) {
			_, enough := f.atLeast(f.t.Context(), nil, models...)
			ctx := domain.WithRequestTask(modelCtx(f.t, "big"), &domain.RequestTask{Enough: enough})
			f.send(ctx, "a", domain.NewModelChoice(nil, nil))
		}
	}
	named := func(models ...string) func(f *goBackFleet) {
		return func(f *goBackFleet) {
			ctx, choice := f.byName(f.t.Context(), nil, models...)
			better := choice.NamedFirst().Better()
			assert.Equal(f.t, "a:big", f.send(constants.WithModelChoice(ctx, better), "a", better))
		}
	}
	long := func(d time.Duration, models ...string) func(f *goBackFleet) {
		return func(f *goBackFleet) {
			ctx, _ := f.atLeast(f.t.Context(), nil, models...)
			ctx, end := context.WithTimeout(ctx, d)
			f.t.Cleanup(end)
			_, err := f.selector.Select(ctx, []*domain.Endpoint{f.endpoint("a")})
			require.NoError(f.t, err)
			f.after(0, "big", "small", "small")
		}
	}
	others := func(model string, ago time.Duration) func(f *goBackFleet) {
		return func(f *goBackFleet) { f.models.NoteOthers(f.endpoint("a").URLString, model, time.Now().Add(-ago)) }
	}
	// A general request of ours, after which the host has gone on for so long.
	idle := func(after time.Duration) func(f *goBackFleet) {
		return func(f *goBackFleet) {
			f.askFor("a", wantSmall...)
			f.running("a", 1)
			f.selector.DecrementConnections(f.endpoint("a"))
			f.models.NoteIdle(f.endpoint("a").URLString, time.Now().Add(after))
		}
	}
	for name, tt := range map[string]struct {
		ask  func(f *goBackFleet)
		want string
	}{
		"nothing":                             {func(*goBackFleet) {}, "a:small ready"},
		"a call by name":                      {byName, "none"},
		"a task that needs it":                {func(f *goBackFleet) { f.askFor("a", wantBig...) }, "none"},
		"a task that needs more than default": {func(f *goBackFleet) { f.askFor("a", wantMid...) }, "none"},
		"a general chat":                      {func(f *goBackFleet) { f.askFor("a", wantSmall...) }, "a:small ready"},
		"a general one that it cannot do":     {only("mid", "big"), "none"},
		"one that only the better one can do": {only("big"), "none"},
		"one that it can do beside it":        {only("small", "big"), "a:small ready"},
		"through a link, for a general task":  {fromOlla(wantSmall...), "a:small ready"},
		"through a link, for one that does":   {fromOlla(wantMid...), "none"},
		"the default one by name":             {named(wantSmall...), "a:small ready"},
		"a name that is better than it":       {named(wantMid...), "none"},
		"somebody else":                       {others("", 0), "none"},
		"somebody else, with that model":      {others("big", 0), "none"},
		"somebody else, with one that left":   {others("small", 0), "a:small ready"},
		"somebody else, a while ago":          {others("", 11*time.Minute), "none"},
		"the host was busy with ours":         {idle(time.Second), "a:small ready"},
		"the host was busy with others":       {idle(time.Minute), "none"},
		"a server that others use":            {func(f *goBackFleet) { f.models.NoteUse(f.endpoint("a").URLString, []string{"big"}) }, "none"},
		"an answer that takes long":           {long(10*time.Minute, wantBig...), "none"},
		"a general one that takes long":       {long(10*time.Minute, wantSmall...), "a:small ready"},
	} {
		t.Run(name, func(t *testing.T) {
			inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
				f.report("big", "small", "small")
				f.after(20*time.Minute, "big", "small", "small")
				tt.ask(f)
				f.after(11*time.Minute, "big", "small", "small")
				assert.Equal(t, tt.want, f.look())
				if tt.want == "none" {
					assert.Equal(t, "a:small ready", f.after(30*time.Minute, "big", "small", "small").look(), "and half an hour after that")
				}
			})
		})
	}
}

// A host lists the other names of its model as loaded too, and the ranking does not have them.
func TestGoBack_OtherNamesOfTheModel(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.endpoint("a").Availability = domain.NewAvailability(nil, false, 0)
		f.endpoint("a").Availability.SetInstalled([]domain.InstalledModel{{Name: "big", Aliases: []string{"house"}}, {Name: "small"}})
		look := func(d time.Duration) string {
			time.Sleep(d)
			f.models.SetLoaded(f.endpoint("a").URLString, []string{"big", "house"}, time.Now())
			return f.look(f.endpoint("a"))
		}
		assert.Equal(t, "none", look(0))
		assert.Equal(t, "a:small ready", look(31*time.Minute))
		f.send(modelCtx(t, "house"), "a", domain.NewModelChoice(nil, nil))
		assert.Equal(t, "none", look(29*time.Minute))
		assert.Equal(t, "a:small ready", look(2*time.Minute))
	})
}

func TestGoBack_WhoIsLeftAlone(t *testing.T) {
	due := []string{"big", "big", "big"}
	for name, tt := range map[string]struct {
		change func(f *goBackFleet)
		loaded []string
		want   string
	}{
		"nothing loaded":         {loaded: []string{"", "", ""}, want: "none"},
		"the default model":      {loaded: []string{"small", "small", "small"}, want: "none"},
		"better than it":         {loaded: []string{"", "mid", ""}, want: "b:small ready"},
		"a model without a rank": {loaded: []string{"other", "", ""}, want: "none"},
		"held": {loaded: due, want: "b:small ready", change: func(f *goBackFleet) {
			f.endpoint("a").Availability = domain.NewAvailability(func() []domain.Hold { return []domain.Hold{{}} }, false, 0)
		}},
		"only used when loaded": {loaded: due, want: "b:small ready", change: func(f *goBackFleet) {
			f.endpoint("a").Availability = domain.NewAvailability(nil, true, 0)
		}},
		"behind a link": {loaded: due, want: "b:small ready", change: func(f *goBackFleet) { f.endpoint("a").Peer = true }},
		"kept beside the others": {loaded: due, want: "none", change: func(f *goBackFleet) {
			f.models.alongside["big"] = struct{}{}
			f.report(due...)
		}},
		"its load has just failed": {loaded: due, want: "b:small ready", change: func(f *goBackFleet) { f.selector.GoBackFailed(f.endpoint("a")) }},
		"not wanted":               {loaded: due, want: "none", change: func(f *goBackFleet) { f.models.SetRanking(testTiers, 0, 0) }},
		"another ranking":          {loaded: due, want: "none", change: func(f *goBackFleet) { f.models.SetRanking(testTiers, 30*time.Minute, 0) }},
	} {
		t.Run(name, func(t *testing.T) {
			inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
				f.report(tt.loaded...)
				f.after(31*time.Minute, tt.loaded...)
				if tt.change != nil {
					tt.change(f)
				}
				assert.Equal(t, tt.want, f.look())
			})
		})
	}
}

func TestGoBack_OneAfterTheOther(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("", "big", "")
		f.after(time.Minute, "big", "big", "")
		f.after(31*time.Minute, "big", "big", "")
		assert.Equal(t, "b:small ready", f.look(), "the one that has waited longest")
		assert.Equal(t, "b:small", f.askFor("b", wantSmall...))
		assert.Equal(t, "b:small loading", f.look())
		f.running("a", 1)
		assert.Equal(t, "a:big", f.askFor("a", wantSmall...), "meanwhile the other goes on")
		f.selector.DecrementConnections(f.endpoint("a"))
		assert.Equal(t, "a:small ready", f.after(5*time.Second, "big", "small", "").look())

		f.selector.GoBackFailed(f.endpoint("a"))
		assert.Equal(t, "none", f.look())
		f.after(29*time.Minute, "big", "small", "")
		assert.Equal(t, "none", f.look(), "it still has the better one, which counts as just loaded")
		f.after(2*time.Minute, "big", "small", "")
		assert.Equal(t, "a:small ready", f.look())
	})
}

// Running answers go on, and what would do with the default model goes past the better one.
func TestGoBack_WaitsForWhatIsRunning(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "small", "")
		f.after(31*time.Minute, "big", "small", "")
		f.running("a", 1)
		f.endpoint("b").MaxActive = 1
		assert.Equal(t, "a:big", f.askFor("a", wantSmall...), "nothing changes before its turn")
		assert.Equal(t, "a:small waiting", f.look())
		assert.Equal(t, "b:small", f.ask(t, t.Context(), nil, wantSmall...))
		f.running("b", 1)
		assert.Equal(t, "c:small", f.ask(t, t.Context(), nil, wantSmall...), "rather loads it than uses the better one")

		f.selector.DecrementConnections(f.endpoint("a"))
		assert.Equal(t, "a:small ready", f.look())
	})
}

// A chat that was there a moment ago is no reason to wait, and goes on with the default model.
func TestGoBack_DoesNotAskForSwapProtect(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "", "")
		for range 31 {
			ctx, choice := f.atLeast(chatCtx(t, "any"), nil, wantSmall...)
			assert.Equal(t, "a:big", f.send(ctx, "a", choice))
			f.after(time.Minute, "big", "", "")
		}
		assert.Equal(t, "a:small ready", f.look())
		ctx, choice := f.atLeast(t.Context(), nil, wantSmall...)
		choice.Keep("big")
		assert.False(t, f.selector.mayStay(ctx, f.endpoint("a")))
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
	})
}

func TestGoBack_ACallByNameEndsIt(t *testing.T) {
	for _, running := range []int{0, 2} {
		inBubble(t, func(t *testing.T) {
			g := newGate(t, queueConfig(), false, 2, 2, 2)
			f := &goBackFleet{swapFleet: g.swapFleet, t: t}
			g.models.SetRanking(testTiers, 30*time.Minute, 0)
			g.report("big", "", "")
			f.after(31*time.Minute, "big", "", "")
			f.running("a", running)
			require.NotEqual(t, "none", f.look())
			assert.False(t, f.selector.IsNeeded(f.endpoint("a")))

			// It counts from when it asks, also while it has no place yet.
			ctx, _ := f.atLeast(t.Context(), nil, wantBig...)
			place, err := g.Admit(ctx, &domain.Ticket{NoWait: true}, f.endpoints[:1])
			assert.Equal(t, running == 0, err == nil)
			assert.True(t, f.selector.IsNeeded(f.endpoint("a")))
			assert.Equal(t, "none", f.look())
			if err == nil {
				place.Release()
			}
		})
	}
}

// Another Olla would go on sending what goes past the better model here.
func TestGoBack_IsSeenByLinkedOnes(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		loaded := func() bool {
			a := f.endpoint("a")
			report := f.selector.Fleet(t.Context(), []*domain.Endpoint{a}, []FleetOffer{{ID: "big", Kind: domain.FleetKindModel, Candidates: map[string][]string{a.URLString: {"big"}}}})
			require.Len(t, report.Models, 1)
			return *report.Models[0].Loaded
		}
		f.report("big", "", "")
		f.after(31*time.Minute, "big", "", "")
		assert.True(t, loaded())
		f.look()
		assert.False(t, loaded())
	})
}

func TestGoBack_TheStatusSaysWhen(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "small", "")
		began := time.Now()
		f.after(10*time.Minute, "big", "small", "").look()
		status := f.selector.ModelsOn(f.endpoint("a"))
		require.Len(t, status, 1)
		require.NotNil(t, status[0].GoesBackAt)
		assert.Equal(t, began.Add(30*time.Minute), *status[0].GoesBackAt)
		assert.Equal(t, "small", status[0].GoesBackTo)
		assert.Nil(t, f.selector.ModelsOn(f.endpoint("b"))[0].GoesBackAt)
	})
}

// Once its load has begun, somebody else may still have the host load something for them.
func TestGoBack_GivesUpForOthers(t *testing.T) {
	for name, tt := range map[string]struct {
		use    string
		loaded string
		want   bool
	}{
		"nobody":                       {loaded: "big"},
		"nothing loaded for now":       {},
		"done":                         {loaded: "small"},
		"the better one is used again": {loaded: "big", use: "big", want: true},
		"another one is there":         {loaded: "mid", want: true},
	} {
		t.Run(name, func(t *testing.T) {
			inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
				a := f.endpoint("a")
				f.report("big", "small", "")
				require.Equal(t, "a:small ready", f.after(31*time.Minute, "big", "small", "").look())
				f.running("a", 1)
				assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
				f.after(3*time.Second, tt.loaded, "small", "")
				f.models.NoteOthers(a.URLString, cmp.Or(tt.use, "nothing"), time.Now())
				assert.Equal(t, tt.want, f.selector.IsNeeded(a))
			})
		})
	}
}

// Should a need ever be overlooked, the host does not go back and forth every half hour.
func TestGoBack_WaitsLongerAfterAReturn(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		// How long until its turn comes, to the minute.
		untilTurn := func() int {
			f.report("big", "small", "small")
			for minutes := range 600 {
				if f.look() == "a:small ready" {
					return minutes
				}
				f.after(time.Minute, "big", "small", "small")
			}
			return -1
		}
		goBack := func() {
			assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
			f.after(time.Minute, "small", "small", "small")
			f.look()
		}
		for _, want := range []int{30, 60, 120, 240, 240} {
			assert.Equal(t, want, untilTurn())
			goBack()
			f.after(20*time.Minute, "small", "small", "small")
		}
		assert.Equal(t, 240, untilTurn())
		goBack()
		f.after(4*time.Hour+time.Minute, "small", "small", "small").look()
		assert.Equal(t, 30, untilTurn(), "it has stayed, so all is well again")

		goBack()
		f.models.Forget(f.endpoint("a").URLString)
		assert.Equal(t, 30, untilTurn(), "it was away, which proves nothing")

		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		f.after(time.Minute, "", "small", "small")
		f.selector.GoBackFailed(f.endpoint("a"))
		f.after(domain.FailedLoadPause, "", "small", "small")
		assert.Equal(t, 60, untilTurn(), "a load that failed has cost a load as well, if the better one is wanted again")

		// Somebody has had the better one loaded again before the host was seen with the other.
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		f.selector.GoBackFailed(f.endpoint("a"))
		f.look()
		minutes := 0
		for ; f.look() != "a:small ready"; minutes++ {
			f.after(time.Minute, "big", "small", "small")
		}
		assert.Equal(t, 120, minutes)
	})
}

// It counts for the other way to get there as well, when a request for less takes the host.
func TestLevels_DowngradeWaitsLongerAfterAReturn(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		for _, want := range []string{"a:small", "a:big", "a:small", "a:big", "a:big", "a:big", "a:small"} {
			f.report("big", "", "")
			f.after(31*time.Minute, "big", "", "")
			got := f.askFor("a", wantSmall...)
			assert.Equal(t, want, got)
			if got == "a:small" {
				f.after(time.Minute, "small", "", "")
			}
		}
	})
}

// However long the loads take, the better model is back soon if it is back soon after they ended.
func TestGoBack_TheLoadDoesNotCount(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "small", "small")
		require.Equal(t, "a:small ready", f.after(31*time.Minute, "big", "small", "small").look())
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		f.running("a", 1) // the one that waits for it
		f.after(15*time.Minute, "", "small", "small")
		f.after(time.Minute, "small", "small", "small")
		f.after(20*time.Minute, "big", "small", "small")
		assert.Equal(t, time.Hour, f.models.waitOf(f.models.host(f.endpoint("a").URLString)))
	})
}

// A host whose turn waits for a long answer does not keep the others from theirs, and neither does
// one that is held, whatever it was loading.
func TestGoBack_OneDoesNotHoldUpTheOthers(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "small", "small")
		f.after(31*time.Minute, "big", "small", "small")
		f.running("a", 1)
		require.Equal(t, "a:small waiting", f.look())
		f.report("big", "big", "big")
		f.after(31*time.Minute, "big", "big", "big")
		f.running("b", 1)
		assert.Equal(t, "c:small ready", f.look())
		f.running("c", 1)
		f.look()
		assert.Equal(t, "a:big", f.askFor("a", wantBig...))
		assert.Equal(t, "b:big", f.askFor("b", wantSmall...), "only those whose turn had come send others away")
	})
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		var held atomic.Bool
		f.endpoint("a").Availability = domain.NewAvailability(func() []domain.Hold {
			if held.Load() {
				return []domain.Hold{{Note: "held"}}
			}
			return nil
		}, false, 0)
		f.report("big", "", "")
		f.after(10*time.Minute, "big", "big", "")
		f.after(21*time.Minute, "big", "big", "")
		require.Equal(t, "a:small ready", f.look())
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		f.after(10*time.Second, "", "big", "")
		assert.Equal(t, "a:small loading", f.look(), "one loads at a time")
		held.Store(true)
		f.after(10*time.Second, "", "big", "")
		f.running("a", 1) // its request
		assert.Equal(t, "none", f.look())
		f.after(10*time.Minute, "", "big", "")
		assert.Equal(t, "b:small ready", f.look())
	})
}

// Requests do not go on having the model loaded that was given up.
func TestGoBack_GivenUpIsNotWaitedFor(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.report("big", "small", "small")
		require.Equal(t, "a:small ready", f.after(31*time.Minute, "big", "small", "small").look())
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		f.after(5*time.Second, "big", "small", "small")
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...), "it may not have begun yet")
		f.selector.GoBackFailed(f.endpoint("a"))
		assert.Equal(t, "a:big", f.askFor("a", wantSmall...))

		f.after(61*time.Minute, "big", "small", "small")
		ctx, _ := f.atLeast(t.Context(), nil, wantSmall...)
		assert.Equal(t, GoingBackNone, f.selector.GoBack(ctx, f.endpoints, f.endpoint("a")).State, "its last request has not ended yet")
		require.Equal(t, "a:small ready", f.look())
		assert.Equal(t, "a:small", f.askFor("a", wantSmall...))
		f.after(time.Second, "big", "small", "small")
		f.models.NoteOthers(f.endpoint("a").URLString, "big", time.Now())
		f.selector.ForgetLoad(f.endpoint("a"), "Small")
		assert.Equal(t, "a:big", f.askFor("a", wantSmall...))
	})
}

// A host goes to the best of what requests needed lately, and not to the default model when a
// better one was asked for. The asks come before the half hour is up, so that the host is left with
// the better model because nothing has needed it, and not because a request took its place.
func TestGoBack_WhatWasNeededLately(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		// (a) Both were asked for, and the better of them is the one to go to, in one load.
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "a", needSmall...)
		f.askForIn(recentTiers, "a", needMid...)
		f.after(11*time.Minute, "big", "", "")
		assert.Equal(t, "a:mid ready", f.lookFor(recentTiers, needTiny, nil))
		assert.Equal(t, "a:mid", f.askForIn(recentTiers, "a", needMid...), "in one load")
	})
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		// (b) Only the one beside the default was asked for.
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "a", needSmall...)
		assert.Equal(t, "a:small ready", f.after(11*time.Minute, "big", "", "").lookFor(recentTiers, needTiny, nil))
	})
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		// (c) What was asked for has gone out of the window, so the default model is the one.
		f.report("big", "", "")
		f.after(11*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "b", needMid...)
		f.report("big", "mid", "")
		f.running("b", 2) // full, so that it is no reason to pass mid over here
		assert.Equal(t, "a:tiny ready", f.after(20*time.Minute, "big", "mid", "").lookFor(recentTiers, needTiny, nil))
	})
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		// (d) The same through a link, where the task says what would do.
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		_, enough := f.atLeastIn(t.Context(), recentTiers, nil, needSmall...)
		f.send(domain.WithRequestTask(modelCtx(t, "big"), &domain.RequestTask{Enough: enough}), "a", domain.NewModelChoice(nil, nil))
		assert.Equal(t, "a:small ready", f.after(11*time.Minute, "big", "", "").lookFor(recentTiers, needTiny, nil))
	})
}

// (e) A model that another of our own hosts has with a place free is not loaded here as well.
func TestGoBack_NotTwiceOver(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "b", needMid...)
		f.askForIn(recentTiers, "a", needSmall...)
		f.report("big", "mid", "")
		assert.Equal(t, "a:small ready", f.after(11*time.Minute, "big", "mid", "").lookFor(recentTiers, needTiny, nil), "b has mid with a place free")
	})
}

// (f) A host with nothing loaded stays empty, and (g) a held one is left alone.
func TestGoBack_WhoStaysAsItIs(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		f.report("", "big", "")
		f.after(20*time.Minute, "", "big", "")
		f.askForIn(recentTiers, "b", needMid...)
		assert.Equal(t, "b:mid ready", f.after(11*time.Minute, "", "big", "").lookFor(recentTiers, needTiny, nil))
		assert.Equal(t, []string{"", "big", ""}, heldBy(f.swapFleet), "c was left empty")
	})
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		f.endpoint("a").Availability = domain.NewAvailability(func() []domain.Hold { return []domain.Hold{{}} }, false, 0)
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "a", needMid...)
		assert.Equal(t, "none", f.after(11*time.Minute, "big", "", "").lookFor(recentTiers, needTiny, nil))
	})
}

// (h) With recent_need 0 nothing is looked back for, and the default model is the one to go to.
func TestGoBack_WithoutLookingBack(t *testing.T) {
	inRecentFleet(t, 0, func(t *testing.T, f *goBackFleet) {
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "b", needMid...)
		f.report("big", "mid", "")
		f.running("b", 2)
		assert.Equal(t, "a:tiny ready", f.after(11*time.Minute, "big", "mid", "").lookFor(recentTiers, needTiny, nil))
	})
}

// (i) A model the host could not load is passed over for the next one down.
func TestGoBack_PassesOverWhatItCannotLoad(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		f.endpoint("a").Availability = domain.NewAvailability(nil, false, 0)
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "b", needMid...)
		f.askForIn(recentTiers, "a", needSmall...)
		f.report("big", "mid", "")
		f.running("b", 2) // full, so that only what a itself cannot do passes mid over
		f.after(11*time.Minute, "big", "mid", "")
		f.endpoint("a").Availability.DeclineLoad("mid") // it has not long since, which is what counts
		assert.Equal(t, "a:small ready", f.lookFor(recentTiers, needTiny, nil))
	})
}

// (i2) A model that this host could never be asked for is not aimed for, though another host was
// asked for it and so noted the need. The record of what was needed is for the whole fleet, while
// what a host may be asked for is its own.
func TestGoBack_WhatItCouldNeverBeAskedFor(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		// The hosts do not carry the same models: a can have big or small, b big or mid.
		a, b := f.endpoint("a"), f.endpoint("b")
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		// b is asked for a task of its own, for mid, which a could never have.
		ask, choice := f.atLeastEach(t.Context(), recentTiers, map[string][]string{b.URLString: {"big", "mid"}})
		assert.Equal(t, "b:mid", f.send(ask, "b", choice), "b was asked for mid, which a could not have")
		// The timer asks for the models a can have.
		ask, _ = f.atLeastEach(t.Context(), recentTiers, map[string][]string{a.URLString: {"big", "small"}})
		assert.Equal(t, "a:small ready", f.after(11*time.Minute, "big", "", "").lookIn(ask, nil))
	})
}

// (j) A need for the better model before the load begins puts it off for the whole time again.
func TestGoBack_ANeedBeforeTheLoadPutsItOff(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		f.report("big", "", "")
		f.after(31*time.Minute, "big", "", "")
		require.NotEqual(t, "none", f.lookFor(recentTiers, needTiny, nil))
		assert.Equal(t, "a:big", f.askForIn(recentTiers, "a", needBig...))
		assert.Equal(t, "none", f.lookFor(recentTiers, needTiny, nil))
		assert.Equal(t, "a:tiny ready", f.after(30*time.Minute, "big", "", "").lookFor(recentTiers, needTiny, nil))
	})
}

// Two models of one tier were both needed: which of them the host goes to is settled by their
// names, so that it does not change from one turn to the next.
func TestGoBack_TwoOfOneTier(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		f := newSwapFleet()
		f.models.SetRanking(map[string]int{"big": 0, "mid": 1, "mid2": 1, "small": 2}, 30*time.Minute, 15*time.Minute)
		g := &goBackFleet{swapFleet: f, t: t}
		tiers := map[string]int{"big": 0, "mid": 1, "mid2": 1, "small": 2}
		g.report("big", "", "")
		g.after(20*time.Minute, "big", "", "")
		g.askForIn(tiers, "b", "mid2", "big")
		g.askForIn(tiers, "b", "mid", "big")
		g.after(11*time.Minute, "big", "", "")
		assert.Equal(t, "a:mid ready", g.lookFor(tiers, []string{"small", "mid", "mid2", "big"}, nil))
	})
}

// Rule 6: what the target would do for goes past the better model while the host is leaving it, as
// it does for the default model, and the host loads the target and nothing else beside it.
func TestGoBack_WhatGoesPastGoesToTheTarget(t *testing.T) {
	inRecentFleet(t, 15*time.Minute, func(t *testing.T, f *goBackFleet) {
		f.report("big", "", "")
		f.after(20*time.Minute, "big", "", "")
		f.askForIn(recentTiers, "a", needMid...)
		f.after(11*time.Minute, "big", "", "")
		require.Equal(t, "a:mid ready", f.lookFor(recentTiers, needTiny, nil), "mid is what it is on its way to")
		assert.Equal(t, "a:mid", f.askForIn(recentTiers, "a", needTiny...), "the task that mid would do for")
		assert.Equal(t, "a:mid", f.askForIn(recentTiers, "a", needMid...), "the task that needs mid")
		assert.Equal(t, "a:mid loading", f.lookFor(recentTiers, needTiny, nil), "one load, and of the target")
	})
}

// An instance that is only tried beside the live one has the same hosts, and must not change what
// they have loaded.
func TestGoBack_NotInATrial(t *testing.T) {
	inGoBackFleet(t, func(t *testing.T, f *goBackFleet) {
		f.endpoint("a").Availability = domain.NewAvailability(nil, false, 0).WithoutLoads()
		f.report("big", "", "")
		assert.Equal(t, "none", f.after(31*time.Minute, "big", "", "").look())
		assert.Equal(t, "a:big", f.askFor("a", wantSmall...), "nor does anybody wait for it")
	})
}
