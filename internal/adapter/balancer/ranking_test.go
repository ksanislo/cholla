package balancer

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// The ranking of these tests: big, then mid and mid2 as equals, then small.
var testTiers = map[string]int{"big": 0, "mid": 1, "mid2": 1, "small": 2}

func newRankedFleet(downgradeAfter time.Duration) *swapFleet {
	f := newSwapFleet()
	f.models.SetRanking(testTiers, downgradeAfter, 0)
	return f
}

// atLeast is a request for a task whose named model comes first in models.
func (f *swapFleet) atLeast(ctx context.Context, change func(*domain.ModelLevels), models ...string) (context.Context, *domain.ModelChoice) {
	return f.atLeastIn(ctx, testTiers, change, models...)
}

// atLeastIn is atLeast for a ranking of its own.
func (f *swapFleet) atLeastIn(ctx context.Context, tiers map[string]int, change func(*domain.ModelLevels), models ...string) (context.Context, *domain.ModelChoice) {
	levels := &domain.ModelLevels{Level: map[string]int{}, Floor: tiers[models[0]]}
	candidates := make(map[string][]string)
	for _, model := range models {
		levels.Level[model] = levels.Floor - tiers[model]
	}
	for _, endpoint := range f.endpoints {
		candidates[endpoint.URLString] = models
	}
	if change != nil {
		change(levels)
	}
	choice := domain.NewModelChoice(candidates, nil).WithLevels(levels)
	return constants.WithModelChoice(ctx, choice), choice
}

// atLeastEach is atLeastIn where every host has models of its own, as the hosts do when they do
// not carry the same ones. The last of each list is the one that host would load.
func (f *swapFleet) atLeastEach(ctx context.Context, tiers map[string]int, byHost map[string][]string) (context.Context, *domain.ModelChoice) {
	floor := 0
	candidates := make(map[string][]string, len(byHost))
	for url, models := range byHost {
		candidates[url] = models
		for _, model := range models {
			floor = max(floor, tiers[model])
		}
	}
	levels := &domain.ModelLevels{Level: map[string]int{}, Floor: floor}
	for _, models := range candidates {
		for _, model := range models {
			levels.Level[model] = floor - tiers[model]
		}
	}
	choice := domain.NewModelChoice(candidates, nil).WithLevels(levels)
	return constants.WithModelChoice(ctx, choice), choice
}

var (
	wantMid   = []string{"mid", "mid2", "big"}
	wantSmall = []string{"small", "mid", "mid2", "big"}
	wantBig   = []string{"big"}
)

func (f *swapFleet) ask(t *testing.T, ctx context.Context, change func(*domain.ModelLevels), models ...string) string {
	t.Helper()
	ctx, end := context.WithCancel(ctx)
	defer end()
	ctx, choice := f.atLeast(ctx, change, models...)
	endpoint, err := f.selector.Select(ctx, f.endpoints)
	if err != nil {
		return err.Error()
	}
	model, _ := choice.Model(endpoint.URLString)
	return endpoint.Name + ":" + model
}

func (f *swapFleet) running(name string, n int) {
	for _, endpoint := range f.endpoints {
		for i := 0; endpoint.Name == name && i < n; i++ {
			f.selector.IncrementConnections(endpoint)
		}
	}
}

func TestLevels_Choice(t *testing.T) {
	best := func(l *domain.ModelLevels) { l.PreferBest = true }
	loadBetter := func(l *domain.ModelLevels) { l.Loadable = 9 }
	betterOnly := func(l *domain.ModelLevels) { l.Level["big"] = 1 }
	for name, tt := range map[string]struct {
		change  func(*domain.ModelLevels)
		running map[string]int
		loaded  []string
		models  []string
		want    string
	}{
		"nothing loaded: the named model":       {models: wantMid, want: "a:mid"},
		"the nearest loaded level":              {loaded: []string{"big", "mid2", ""}, models: wantMid, want: "b:mid2"},
		"the best loaded one if preferred":      {loaded: []string{"mid", "big", ""}, models: wantMid, change: best, want: "b:big"},
		"equals: loaded ones by priority":       {loaded: []string{"", "mid2", "mid"}, models: wantMid, want: "b:mid2"},
		"a loaded better one saves a load":      {loaded: []string{"", "", "big"}, models: wantSmall, want: "c:big"},
		"full: load on an empty host":           {loaded: []string{"mid", "", ""}, models: wantMid, running: map[string]int{"a": 2}, want: "b:mid"},
		"a worse loaded one does not do":        {loaded: []string{"small", "small", ""}, models: wantMid, want: "c:mid"},
		"nothing idle: share, do not swap":      {loaded: []string{"big", "small", "small"}, models: wantMid, running: map[string]int{"a": 5, "b": 1, "c": 1}, want: "a:big"},
		"has to swap: not a running one":        {loaded: []string{"small", "small", "small"}, models: wantMid, running: map[string]int{"a": 1, "c": 1}, want: "b:mid"},
		"a better model alone is not loaded":    {models: []string{"big"}, change: betterOnly, want: errNothingSuitable().Error()},
		"unless allowed":                        {models: []string{"big"}, change: func(l *domain.ModelLevels) { betterOnly(l); loadBetter(l) }, want: "a:big"},
		"loading better still prefers the name": {models: wantMid, change: loadBetter, want: "a:mid"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRankedFleet(0)
			f.report(tt.loaded...)
			for host, n := range tt.running {
				f.running(host, n)
			}
			if got := f.ask(t, t.Context(), tt.change, tt.models...); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestLevels_ChatKeepsItsModel(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		f := newRankedFleet(time.Minute)
		cfg := defaultStickyConfig()
		cfg.IdleTTLSeconds = 3600
		s := NewStickySessionWrapper(f.selector, cfg)
		say := func(models ...string) string {
			ctx := constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{Key: "chat", Source: "test"})
			ctx, choice := f.atLeast(ctx, nil, models...)
			endpoint, err := s.Select(ctx, f.endpoints)
			if err != nil {
				return err.Error()
			}
			model, _ := choice.Model(endpoint.URLString)
			if pinned := s.PinnedModel(ctx); pinned != model {
				t.Errorf("pinned to %s, answered by %s", pinned, model)
			}
			return endpoint.Name + ":" + model
		}
		f.report("", "big", "")
		if got := say(wantMid...); got != "b:big" {
			t.Fatal(got)
		}
		f.report("mid", "big", "")
		time.Sleep(20 * time.Minute)
		f.report("mid", "big", "")
		if got := say(wantMid...); got != "b:big" {
			t.Errorf("a chat changed to %s although its model is loaded", got)
		}
		f.report("mid", "", "big")
		if got := say(wantMid...); got != "c:big" {
			t.Errorf("went to %s, not to where its model is", got)
		}
		f.report("mid", "", "small")
		if got := say(wantMid...); got != "a:mid" {
			t.Errorf("went to %s when its model was gone", got)
		}
	})
}

// What was needed lately is remembered for as long as recent_need says and no longer, and there is
// no more of it than the bound allows, whatever is asked for.
func TestRecent_StaysWithinItsBound(t *testing.T) {
	tiers := make(map[string]int, maxRecent+10)
	for i := range maxRecent + 10 {
		tiers["m"+strconv.Itoa(i)] = i
	}
	models := NewLoadedModels(2, 10*time.Minute)
	models.SetRanking(tiers, time.Hour, 15*time.Minute)
	now := time.Now()
	for i := range maxRecent + 10 {
		models.noteRecent([]string{"m" + strconv.Itoa(i)}, now.Add(time.Duration(i)*time.Second))
	}
	assert.LessOrEqual(t, len(models.recent), maxRecent)
	assert.NotContains(t, models.recent, "m0", "the oldest is the one gone")
}

// A changed ranking file does not throw away what requests needed lately: a model is still the
// model, whatever the new file says of the others.
func TestRecent_SurvivesANewRanking(t *testing.T) {
	models := NewLoadedModels(2, 10*time.Minute)
	models.SetRanking(map[string]int{"big": 0, "small": 1}, time.Hour, 15*time.Minute)
	models.noteRecent([]string{"small"}, time.Now())
	models.SetRanking(map[string]int{"big": 0, "small": 1, "tiny": 2}, 20*time.Minute, 10*time.Minute)
	assert.Contains(t, models.recent, "small")
}

func TestLevels_Downgrade(t *testing.T) {
	const after = 20 * time.Minute
	inBubble(t, func(t *testing.T) {
		f := newRankedFleet(after)
		f.endpoints = f.endpoints[:1]
		wait := func(d time.Duration) {
			time.Sleep(d)
			f.report(heldBy(f)...)
		}
		expect := func(what, want string, models ...string) {
			t.Helper()
			if got := f.ask(t, t.Context(), nil, models...); got != want {
				t.Errorf("%s: got %s, want %s", what, got, want)
			}
		}
		f.report("big")
		expect("just loaded", "a:big", wantMid...)
		wait(15 * time.Minute)
		expect("needed", "a:big", wantBig...)
		for range 3 {
			wait(6 * time.Minute)
			expect("served by it, which is no need", "a:big", wantMid...)
		}
		status := f.selector.ModelsOn(f.endpoints[0])
		if len(status) != 1 || status[0].Downgradable || status[0].Tier != 0 || time.Since(*status[0].LastNeeded) != 18*time.Minute {
			t.Errorf("status = %+v", status)
		}
		wait(3 * time.Minute)
		if status = f.selector.ModelsOn(f.endpoints[0]); !status[0].Downgradable {
			t.Error("the status does not say that it may be downgraded")
		}

		f.running("a", 1)
		expect("running a request", "a:big", wantMid...)
		f.selector.DecrementConnections(f.endpoints[0])
		expect("not needed for long enough", "a:mid", wantMid...)
		expect("loaded on demand again", "a:big", wantBig...)
		expect("and used by others while it loads", "a:big", wantMid...)
		f.report("big")
		wait(time.Minute)
		expect("no flapping", "a:big", wantMid...)

		wait(after)
		f.models.SetRanking(testTiers, after, 0)
		expect("a new ranking starts the time again", "a:big", wantMid...)
	})
}

// A chat with the better model protects it, for as long as its client or task says.
func TestLevels_DowngradeSparesChats(t *testing.T) {
	short, long := 5*time.Minute, 45*time.Minute
	for name, tt := range map[string]struct {
		client, task *time.Duration
		protected    time.Duration
	}{
		"general": {protected: 10 * time.Minute},
		"client":  {client: &long, protected: long},
		"task":    {client: &long, task: &short, protected: short},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				f := newRankedFleet(time.Minute)
				f.endpoints = f.endpoints[:1]
				f.report("big")
				time.Sleep(2 * time.Minute)
				f.report("big")
				ctx := domain.WithClient(chatCtx(t, "task"), &domain.Client{Name: "c", SwapProtect: tt.client})
				ctx, _ = f.atLeast(ctx, func(l *domain.ModelLevels) { l.SwapProtect = tt.task }, wantBig...)
				ctx, end := context.WithCancel(ctx)
				_, err := f.selector.Select(ctx, f.endpoints)
				end()
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(tt.protected - time.Second)
				f.report("big")
				if got := f.ask(t, t.Context(), nil, wantMid...); got != "a:big" {
					t.Errorf("replaced while protected: %s", got)
				}
				time.Sleep(2 * time.Second)
				if got := f.ask(t, t.Context(), nil, wantMid...); got != "a:mid" {
					t.Errorf("still protected: %s", got)
				}
			})
		})
	}
}

// Waiting comes before taking a model from somebody, and running requests are never cut.
func TestLevels_WaitRatherThanSwap(t *testing.T) {
	for name, tt := range map[string]struct {
		runs     time.Duration
		wantWait time.Duration
		status   int
	}{
		"until the model is idle":   {runs: 9 * time.Minute, wantWait: 9 * time.Minute},
		"and refuse if it never is": {runs: 20 * time.Minute, wantWait: queueConfig().MaxWait, status: 503},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), false, 2)
				g.models.SetRanking(testTiers, 0, 0)
				g.report("small")
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				go func() {
					for ctx.Err() == nil {
						time.Sleep(time.Second)
						g.report("small")
					}
				}()
				small := g.take(modelCtx(t, "small"), "a")
				time.AfterFunc(tt.runs, small.Release)
				start := time.Now()
				mid, _ := g.atLeast(t.Context(), nil, wantMid...)
				place, err := g.Admit(mid, &domain.Ticket{}, g.endpoints)
				if waited := time.Since(start); waited < tt.wantWait || waited > tt.wantWait+2*time.Second {
					t.Errorf("waited %v, want %v", waited, tt.wantWait)
				}
				if err == nil {
					place.Release()
				}
				if refusal, refused := errors.AsType[*domain.AdmissionError](err); refused != (tt.status != 0) || (refused && refusal.Status != tt.status) {
					t.Errorf("err = %v", err)
				}
			})
		})
	}
}

func heldBy(f *swapFleet) []string {
	var held []string
	for _, endpoint := range f.endpoints {
		name := ""
		for model := range maps.Keys(f.models.hosts[endpoint.URLString].models()) {
			name = model
		}
		held = append(held, name)
	}
	return held
}

// Random work on three hosts. Whatever happens, an answer is never below its task's level, a
// better model is only used where it is loaded, and a model makes room only if a request
// could not be served without that and nobody is running on it while another host is idle.
func TestLevels_Random(t *testing.T) {
	const after, step = 3 * time.Minute, 30 * time.Second
	inBubble(t, func(t *testing.T) {
		tasks := [][]string{wantMid, wantSmall, wantBig, {"mid2", "mid", "big"}}
		var downgrades, swaps int
		for seed := range uint64(30) {
			rng := rand.New(rand.NewPCG(seed, 1))
			f := newRankedFleet(after)
			active, ends := map[string]int{}, map[string][]context.CancelFunc{}
			loadedAt, needed := map[string]time.Time{}, map[string]map[int]time.Time{}
			for range 400 {
				time.Sleep(time.Duration(rng.IntN(4)) * step)
				for _, endpoint := range f.endpoints {
					if active[endpoint.Name] > 0 && rng.IntN(2) == 0 {
						active[endpoint.Name]--
						ends[endpoint.Name][0]()
						ends[endpoint.Name] = ends[endpoint.Name][1:]
						f.selector.DecrementConnections(endpoint)
					}
				}
				before := heldBy(f)
				f.report(before...)
				task := tasks[rng.IntN(len(tasks))]
				running, end := context.WithCancel(t.Context())
				ctx, choice := f.atLeast(running, nil, task...)
				endpoint, err := f.selector.Select(ctx, f.endpoints)
				if err != nil {
					end()
					t.Fatal(err)
				}
				ends[endpoint.Name] = append(ends[endpoint.Name], end)
				model, _ := choice.Model(endpoint.URLString)
				host := map[string]int{"a": 0, "b": 1, "c": 2}[endpoint.Name]
				floor := testTiers[task[0]]
				if testTiers[model] > floor {
					t.Fatalf("seed %d: %s answered for %s", seed, model, task[0])
				}
				if before[host] != model {
					if testTiers[model] != floor {
						t.Fatalf("seed %d: loaded %s for %s", seed, model, task[0])
					}
					hot := false
					for i, held := range before {
						if tier, ok := testTiers[held]; ok && tier <= floor && i != host {
							hot = true
						}
					}
					old := before[host]
					downgrade := old != "" && testTiers[old] < testTiers[model]
					switch {
					case downgrade:
						downgrades++
						if active[endpoint.Name] > 0 {
							t.Fatalf("seed %d: downgraded a running %s", seed, old)
						}
						last := loadedAt[endpoint.Name]
						for need, at := range needed[endpoint.Name] {
							if need < testTiers[model] && at.After(last) {
								last = at
							}
						}
						if time.Since(last) < after {
							t.Fatalf("seed %d: downgraded %s after %v", seed, old, time.Since(last))
						}
					case old != "" && active[endpoint.Name] > 0:
						if hot {
							t.Fatalf("seed %d: took the place of a running %s although another host had a suitable model", seed, old)
						}
						for _, other := range f.endpoints {
							if active[other.Name] == 0 {
								t.Fatalf("seed %d: took the place of a running %s while %s was idle", seed, old, other.Name)
							}
						}
					}
					swaps++
					loadedAt[endpoint.Name], needed[endpoint.Name] = time.Now(), map[int]time.Time{}
				}
				needed[endpoint.Name][floor] = time.Now()
				active[endpoint.Name]++
				f.selector.IncrementConnections(endpoint)
			}
		}
		if downgrades < 20 || swaps < 100 {
			t.Errorf("only %d downgrades and %d swaps were tried", downgrades, swaps)
		}
	})
}

func TestPreferHosts(t *testing.T) {
	prefer := func(t *testing.T, hosts ...string) context.Context {
		return domain.WithRequestTask(t.Context(), &domain.RequestTask{Name: "voice", PreferHosts: hosts})
	}
	for name, tt := range map[string]struct {
		running map[string]int
		loaded  []string
		hosts   []string
		want    string
	}{
		"before priority":          {loaded: []string{"small", "small", "small"}, hosts: []string{"C", "b"}, want: "c:small"},
		"the next one when full":   {loaded: []string{"small", "small", "small"}, hosts: []string{"c", "b"}, running: map[string]int{"c": 2}, want: "b:small"},
		"then the rest":            {loaded: []string{"small", "small", "small"}, hosts: []string{"c"}, running: map[string]int{"c": 2}, want: "a:small"},
		"never loads for it":       {loaded: []string{"small", "", "mid"}, hosts: []string{"b", "nowhere"}, want: "a:small"},
		"not over the level":       {loaded: []string{"small", "", "big"}, hosts: []string{"c"}, want: "a:small"},
		"no reason to go over":     {loaded: []string{"small", "small", ""}, hosts: []string{"b"}, running: map[string]int{"a": 2, "b": 3}, want: "c:small"},
		"not listed, not affected": {loaded: []string{"small", "small", "small"}, want: "a:small"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRankedFleet(0)
			f.report(tt.loaded...)
			for host, n := range tt.running {
				f.running(host, n)
			}
			if got := f.ask(t, prefer(t, tt.hosts...), nil, wantSmall...); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}

	// What a peer gets: the task's name with a model that is settled.
	f := newRankedFleet(0)
	f.report("small", "small", "small")
	ctx := context.WithValue(prefer(t, "b"), constants.ContextModelKey, "small")
	if got := f.pick(t, ctx); got != "b" {
		t.Errorf("one certain model went to %s", got)
	}
	if !f.selector.mayStay(ctx, f.endpoints[0]) {
		t.Error("a chat left its host for a preference")
	}
	f.running("a", 2)
	if f.selector.mayStay(ctx, f.endpoints[0]) {
		t.Error("a chat stayed on its full host")
	}
}
