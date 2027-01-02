package balancer

import (
	"slices"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// opensAt is the first fill, in per mille of the places of the normal endpoints, at which the
// taken-th place of an endpoint of the class opens. The normal ones have 1000 places, so that
// a mark which is not a whole number has one to land on.
func opensAt(class domain.LoadClass, places, taken int64) int64 {
	self := joinView{endpoint: &domain.Endpoint{LoadClass: class}, fill: newFill(taken, places, 0), usable: true}
	others := func(used int64) joinView {
		return joinView{endpoint: &domain.Endpoint{LoadClass: domain.ClassNormal}, fill: newFill(used, 1000, 0), usable: true}
	}
	for opens := range 1001 {
		if mayJoin(self, []joinView{others(int64(opens)), self}) {
			return int64(opens)
		}
	}
	return -1
}

// Each class that waits opens its places one at a time, at its own marks. Those of the
// front-loaded are the mirror of those of the rear-loaded: with n places the k-th opens at
// 50 / 2^(n-k) per cent of the normal ones, the first at 0 and the last at 50.
func TestLoadClass_WhenEachPlaceOpens(t *testing.T) {
	for _, tt := range []struct {
		class domain.LoadClass
		want  map[int][]int64 // by the number of places
	}{
		{domain.ClassFrontLoaded, map[int][]int64{
			1: {0},
			2: {0, 500},
			3: {0, 250, 500},
			4: {0, 125, 250, 500},
			8: {0, 8, 16, 32, 63, 125, 250, 500},
		}},
		{domain.ClassRearLoaded, map[int][]int64{
			1: {500},
			2: {500, 1000},
			3: {500, 750, 1000},
			4: {500, 750, 875, 1000},
			8: {500, 750, 875, 938, 969, 985, 993, 1000},
		}},
		{domain.ClassAllLast, map[int][]int64{
			1: {1000},
			2: {1000, 1000},
			3: {1000, 1000, 1000},
			4: {1000, 1000, 1000, 1000},
			8: {1000, 1000, 1000, 1000, 1000, 1000, 1000, 1000},
		}},
	} {
		for places, marks := range tt.want {
			for taken, want := range marks {
				if got := opensAt(tt.class, int64(places), int64(taken)); got != want {
					t.Errorf("%s, %d places, %d taken: opens at %d of 1000, want %d", tt.class, places, taken, got, want)
				}
			}
		}
	}
}

// The two classes that take new chats at once are never held back, not even when every other
// endpoint is full.
func TestLoadClass_NeverHeldBack(t *testing.T) {
	for _, class := range []domain.LoadClass{domain.ClassAllFirst, domain.ClassNormal} {
		full := joinView{endpoint: &domain.Endpoint{LoadClass: domain.ClassAllFirst}, fill: newFill(100, 100, 0), usable: true}
		self := joinView{endpoint: &domain.Endpoint{LoadClass: class}, fill: newFill(0, 4, 0), usable: true}
		if held := heldBack([]joinView{full, self}); len(held) != 0 {
			t.Errorf("%s is held back: %v", class, held)
		}
	}
}

// classFleet is a row of endpoints, one of each class given, with the same places each.
func classFleet(t *testing.T, places int, classes ...domain.LoadClass) *gate {
	t.Helper()
	names := []string{"a", "b", "c", "d", "e"}
	models := NewLoadedModels(2, 10*time.Minute)
	f := &swapFleet{models: models, selector: NewPrioritySelector(NewTestStatsCollector(), WithLoadedModels(models))}
	for i, class := range classes {
		endpoint := createPriorityEndpoint(names[i], 9001+i, domain.StatusHealthy, 100)
		endpoint.MaxActive, endpoint.LoadClass = places, class
		endpoint.LoadedModelsURLString = endpoint.URLString + "/running"
		f.endpoints = append(f.endpoints, endpoint)
	}
	loaded := make([]string, len(f.endpoints))
	for i := range loaded {
		loaded[i] = "m"
	}
	f.report(loaded...)
	WithQueue()(f.selector)
	WithReservedSlots(3)(f.selector)
	g := &gate{swapFleet: f, t: t, down: map[string]bool{}}
	g.Admission = NewAdmission(f.selector, f.selector, nil, queueConfig(), func() []*domain.Endpoint {
		return slices.Clone(g.endpoints)
	}, nil)
	return g
}

// markFleet is a main endpoint of priority 100 and a marked one of priority 50 behind it, both
// with m loaded unless the test says otherwise. The test sets the marked one as a class or as
// the join_at_percent the class stands in for; the two must behave alike.
func markFleet(t *testing.T, mainLimit, markLimit int, sticky bool, set func(*domain.Endpoint)) *gate {
	t.Helper()
	models := NewLoadedModels(2, 10*time.Minute)
	f := &swapFleet{models: models, selector: NewPrioritySelector(NewTestStatsCollector(), WithLoadedModels(models))}
	main := createPriorityEndpoint("main", 9001, domain.StatusHealthy, 100)
	main.MaxActive = mainLimit
	main.LoadedModelsURLString = main.URLString + "/running"
	mark := createPriorityEndpoint("mark", 9002, domain.StatusHealthy, 50)
	mark.MaxActive = markLimit
	mark.LoadedModelsURLString = mark.URLString + "/running"
	set(mark)
	f.endpoints = []*domain.Endpoint{main, mark}
	f.report("m", "m")
	WithQueue()(f.selector)
	WithReservedSlots(3)(f.selector)
	var selector domain.EndpointSelector = f.selector
	var wrapper *StickySessionWrapper
	if sticky {
		wrapper = NewStickySessionWrapper(f.selector, defaultStickyConfig())
		selector = wrapper
	}
	g := &gate{swapFleet: f, t: t, down: map[string]bool{}}
	g.Admission = NewAdmission(selector, f.selector, wrapper, queueConfig(), func() []*domain.Endpoint {
		return slices.Clone(g.endpoints)
	}, nil)
	if sticky {
		g.sticky.cfg.ReturnToPriority = true
	}
	return g
}

// A class opens its places, is held back, sends a chat back and is loaded ahead exactly as the
// join_at_percent it stands in for would, so the word and the number are interchangeable.
func TestLoadClass_BehavesAsTheNumber(t *testing.T) {
	for _, tt := range []struct {
		name   string
		class  domain.LoadClass
		number int
	}{
		{"rear-loaded as join_at_percent 50", domain.ClassRearLoaded, 50},
		{"all-last as join_at_percent 100", domain.ClassAllLast, 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				byClass := func(e *domain.Endpoint) { e.LoadClass = tt.class }
				byNumber := func(e *domain.Endpoint) { e.JoinAtPercent = tt.number }
				ways := [2]func(*domain.Endpoint){byClass, byNumber}
				words := [2]string{"the class", "the number"}

				// Selecting: each free place of the marked endpoint opens at the same fill of
				// the main one, which is the mark the class and the number share.
				for taken := range int64(2) {
					for used := range int64(17) {
						var got [2]bool
						for i, set := range ways {
							mark := &domain.Endpoint{Name: "mark", Priority: 50}
							set(mark)
							self := joinView{endpoint: mark, fill: newFill(taken, 2, 0), usable: true}
							views := []joinView{
								{endpoint: &domain.Endpoint{Name: "main", Priority: 100}, fill: newFill(used, 16, 0), usable: true},
								self,
							}
							got[i] = mayJoin(self, views)
						}
						if got[0] != got[1] {
							t.Errorf("with %d taken and %d of 16 on main: %s opens it %t, %s %t", taken, used, words[0], got[0], words[1], got[1])
						}
					}
				}

				// Holding back: the marked endpoint is held until the main one is as full as
				// the mark says, and not before.
				for _, used := range []int64{0, 4, 8, 12, 16} {
					var got [2]bool
					for i, set := range ways {
						mark := &domain.Endpoint{Name: "mark", Priority: 50}
						set(mark)
						views := []joinView{
							{endpoint: &domain.Endpoint{Name: "main", Priority: 100}, fill: newFill(used, 16, 0), usable: true},
							{endpoint: mark, fill: newFill(0, 2, 0), usable: true},
						}
						got[i] = slices.ContainsFunc(heldBack(views), func(e *domain.Endpoint) bool { return e.Name == "mark" })
					}
					if got[0] != got[1] {
						t.Errorf("with %d of 16 on main: %s held it back %t, %s %t", used, words[0], got[0], words[1], got[1])
					}
				}

				// Going back: a chat pinned on the marked endpoint returns to the main one at
				// the same fill of it, as the mark less the margin allows.
				for _, running := range []int{0, 3, 6, 7, 12, 14, 15, 16} {
					var got [2]string
					for i, set := range ways {
						g := markFleet(t, 16, 2, true, set)
						g.report("", "m") // only the marked one has m, so the chat begins there
						ctx := session(modelCtx(t, "m"), "k")
						ask := func() string {
							place, err := g.Admit(ctx, &domain.Ticket{NoWait: true, PromptTokens: 100_000}, g.endpoints)
							if err != nil {
								t.Fatal(err)
							}
							place.Release()
							return place.Endpoint.Name
						}
						if began := ask(); began != "mark" {
							t.Fatalf("the chat began on %s, want mark", began)
						}
						g.report("m", "m") // now the main one has m too
						g.running("main", running)
						got[i] = ask()
					}
					if got[0] != got[1] {
						t.Errorf("with %d on main: %s sent the chat back to %s, %s to %s", running, words[0], got[0], words[1], got[1])
					}
				}

				// Loading ahead: the empty marked endpoint is asked to load at the same fill of
				// the main one.
				l := NewLoadedModels(2, 10*time.Minute)
				l.LoadEmptyAt(50)
				for _, used := range []int64{0, 4, 8, 12, 16} {
					var got [2]bool
					for i, set := range ways {
						mark := &domain.Endpoint{Name: "mark", Priority: 50}
						set(mark)
						main := &domain.Endpoint{Name: "main", Priority: 100}
						views := []joinView{{endpoint: main, fill: newFill(used, 16, 0), usable: true}}
						got[i] = l.dueToLoad(mark, main, views)
					}
					if got[0] != got[1] {
						t.Errorf("with %d of 16 on main: %s is due to load %t, %s %t", used, words[0], got[0], words[1], got[1])
					}
				}
			})
		})
	}
}

// A front-loaded endpoint has no mark of its own, its first place opening at once, so
// load_empty_at_percent is what holds a load ahead for it back. It waits for the normal ones it
// takes its chats from; where another endpoint of its own class or of those before it can answer,
// that is what the load waits for, as with the others.
func TestLoadClass_FrontLoadedWaitsForThePercent(t *testing.T) {
	l := NewLoadedModels(2, 10*time.Minute)
	l.LoadEmptyAt(50)
	front := &domain.Endpoint{Name: "front", Priority: 100, LoadClass: domain.ClassFrontLoaded}
	view := func(class domain.LoadClass, used, places int64) joinView {
		return joinView{endpoint: &domain.Endpoint{Name: class.String(), Priority: 100, LoadClass: class}, fill: newFill(used, places, 0), usable: true}
	}
	for _, tt := range []struct {
		name  string
		views []joinView
		chose int // which of them the request goes to
		want  bool
	}{
		{"the normal ones idle", []joinView{view(domain.ClassNormal, 0, 16)}, 0, false},
		{"the normal ones below half", []joinView{view(domain.ClassNormal, 7, 16)}, 0, false},
		{"the normal ones at half", []joinView{view(domain.ClassNormal, 8, 16)}, 0, true},
		{"another of its own class, idle", []joinView{view(domain.ClassFrontLoaded, 0, 16), view(domain.ClassNormal, 16, 16)}, 0, false},
		{"another of its own class, at half", []joinView{view(domain.ClassFrontLoaded, 8, 16), view(domain.ClassNormal, 16, 16)}, 0, true},
		{"one before it, at half", []joinView{view(domain.ClassAllFirst, 8, 16), view(domain.ClassNormal, 16, 16)}, 1, true},
		{"and the work stops behind it", []joinView{view(domain.ClassAllFirst, 0, 16), view(domain.ClassNormal, 16, 16)}, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := l.dueToLoad(front, tt.views[tt.chose].endpoint, tt.views); got != tt.want {
				t.Errorf("due to load %t, want %t", got, tt.want)
			}
		})
	}
}

// And so a chat finds the front-loaded endpoint loaded or not, as load_empty_at_percent says,
// rather than every request asking for the load.
func TestLoadClass_FrontLoadedIsLoadedAheadAtThePercent(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := markFleet(t, 16, 2, false, func(e *domain.Endpoint) { e.LoadClass = domain.ClassFrontLoaded })
		g.report("m", "") // only the normal one has m, so the chat begins there
		g.models.LoadEmptyAt(50)
		ctx := modelCtx(t, "m")
		g.running("main", 6)
		g.wantAhead(ctx, "main", "")
		g.running("main", 2)
		g.wantAhead(ctx, "main", "mark")
	})
}

// The one that would take the chat first is the one to load first: the earlier class, then the
// higher priority, and on a tie the one that loads the quicker.
func TestLoadsBefore_GoesByTheClass(t *testing.T) {
	candidate := func(class domain.LoadClass, priority int, loadTime time.Duration) swapCandidate {
		return swapCandidate{endpoint: &domain.Endpoint{Name: class.String(), LoadClass: class, Priority: priority}, loadTime: loadTime}
	}
	for _, tt := range []struct {
		name       string
		x, y       swapCandidate
		wantXFirst bool
	}{
		{"a front-loaded before the normal ones", candidate(domain.ClassFrontLoaded, 100, time.Minute), candidate(domain.ClassNormal, 100, 2*time.Minute), true},
		{"and the normal ones before a rear-loaded", candidate(domain.ClassNormal, 100, time.Minute), candidate(domain.ClassRearLoaded, 100, 2*time.Minute), true},
		{"the class before the priority", candidate(domain.ClassFrontLoaded, 10, time.Hour), candidate(domain.ClassNormal, 90, time.Minute), true},
		{"then the priority", candidate(domain.ClassNormal, 90, time.Hour), candidate(domain.ClassNormal, 10, time.Minute), true},
		{"and last the quicker to load", candidate(domain.ClassNormal, 90, time.Minute), candidate(domain.ClassNormal, 90, 2*time.Minute), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x, y := tt.x, tt.y
			if got := loadsBefore(&x, &y); got != tt.wantXFirst {
				t.Errorf("%s loads before %s: %t", x.endpoint.Name, y.endpoint.Name, got)
			}
			if got := loadsBefore(&y, &x); got == tt.wantXFirst {
				t.Errorf("%s and %s agree on the order", y.endpoint.Name, x.endpoint.Name)
			}
		})
	}
}

// A conversation that has its home somewhere keeps it against the endpoints behind it, and the
// order of the classes says which those are, not the priority on its own.
func TestFiledAmongEquals_GoesByTheClass(t *testing.T) {
	host := func(name string, class domain.LoadClass, priority int) *domain.Endpoint {
		return &domain.Endpoint{Name: name, URLString: "http://" + name, Priority: priority, LoadClass: class}
	}
	for _, tt := range []struct {
		name   string
		picked []*domain.Endpoint
		filed  *domain.Endpoint
		want   []string
	}{
		{"an all-first host keeps its chat against a higher numbered one", []*domain.Endpoint{host("slow", domain.ClassNormal, 150), host("fast", domain.ClassAllFirst, 100)}, host("fast", domain.ClassAllFirst, 100), []string{"fast"}},
		{"a normal one does not, against a higher priority of its class", []*domain.Endpoint{host("slow", domain.ClassNormal, 150), host("plain", domain.ClassNormal, 100)}, host("plain", domain.ClassNormal, 100), []string{"slow", "plain"}},
		{"nor a rear-loaded one against an all-first", []*domain.Endpoint{host("first", domain.ClassAllFirst, 1), host("rear", domain.ClassRearLoaded, 100)}, host("rear", domain.ClassRearLoaded, 100), []string{"first", "rear"}},
		{"its own class and priority leave it the choice", []*domain.Endpoint{host("twin", domain.ClassAllFirst, 100), host("fast", domain.ClassAllFirst, 100)}, host("fast", domain.ClassAllFirst, 100), []string{"fast"}},
		{"an endpoint of its own is left alone", []*domain.Endpoint{host("fast", domain.ClassAllFirst, 100)}, host("fast", domain.ClassAllFirst, 100), []string{"fast"}},
		{"and a chat nobody filed changes nothing", []*domain.Endpoint{host("slow", domain.ClassNormal, 150)}, host("fast", domain.ClassAllFirst, 100), []string{"slow"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range filedAmongEquals(tt.picked, tt.filed.URLString) {
				got = append(got, e.Name)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("%v, want %v", got, tt.want)
			}
		})
	}
}

// All five classes at once, two places each: the whole row from an empty fleet to a full one.
//
// a takes both of its chats at once. b opens its first at once, and its second only once c has
// one of its own. Then c fills, and d with it, once the first three are half full. e waits for
// all of them.
func TestLoadClass_AllFiveTogether(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := classFleet(t, 2, domain.ClassAllFirst, domain.ClassFrontLoaded, domain.ClassNormal, domain.ClassRearLoaded, domain.ClassAllLast)
		want := []string{"a", "a", "b", "c", "b", "c", "d", "d", "e", "e"}
		var row []string
		for range 10 {
			place, err := g.Admit(modelCtx(t, "m"), &domain.Ticket{NoWait: true}, g.endpoints)
			if err != nil {
				t.Fatalf("only %d of 10 places went: %v", len(row), err)
			}
			row = append(row, place.Endpoint.Name)
		}
		if !slices.Equal(row, want) {
			t.Errorf("the row: %v, want %v", row, want)
		}
		// The same row when nothing says what is loaded, and without the queue.
		classes := []domain.LoadClass{domain.ClassAllFirst, domain.ClassFrontLoaded, domain.ClassNormal, domain.ClassRearLoaded, domain.ClassAllLast}
		plain := classFleet(t, 2, classes...)
		plain.selector.loadedModels = nil
		for i, want := range want {
			got, err := plain.selector.Select(modelCtx(t, "m"), plain.endpoints)
			if err != nil || got.Name != want {
				t.Fatalf("chat %d without reports: %v, %v, want %s", i+1, got, err, want)
			}
			plain.selector.IncrementConnections(got)
		}
	})
}

// Hosts without a class are all of one class, and there the priority still says which of them
// count: one that stands behind the empty host is no reason to leave it empty.
func TestDueToLoad_ALowerPriorityDoesNotCount(t *testing.T) {
	l := NewLoadedModels(2, 10*time.Minute)
	l.LoadEmptyAt(50)
	view := func(priority int, used, places int64) joinView {
		return joinView{endpoint: &domain.Endpoint{Priority: priority}, fill: newFill(used, places, 0), usable: true}
	}
	main, small := view(100, 3, 6), view(50, 0, 2)
	empty := &domain.Endpoint{Priority: 100}
	if !l.dueToLoad(empty, main.endpoint, []joinView{main, small}) {
		t.Error("the one of its own priority is half full, so it is due")
	}
	if l.dueToLoad(empty, main.endpoint, []joinView{view(100, 2, 6), small}) {
		t.Error("below half it is not")
	}
}
