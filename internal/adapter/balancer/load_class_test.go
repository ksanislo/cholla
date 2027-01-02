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
