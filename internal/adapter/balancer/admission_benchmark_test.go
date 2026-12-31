package balancer

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// BenchmarkAdmission_HandOut measures how long one freed place takes to reach the request
// whose turn it is, with every other place taken and the others going on waiting.
func BenchmarkAdmission_HandOut(b *testing.B) {
	for _, task := range []bool{false, true} {
		for _, hosts := range []int{4, 20} {
			for _, waiting := range []int{10, 100, 600} {
				b.Run(fmt.Sprintf("task=%v/endpoints=%d/waiting=%d", task, hosts, waiting), func(b *testing.B) {
					benchmarkHandOut(b, task, hosts, waiting)
				})
			}
		}
	}
}

// line is a queue in front of full hosts, which only moves when its owner calls dispatch.
type line struct {
	*Admission
	report    func()         // what the hosts say about themselves, which grows old
	request   func() *waiter // a new one, not in the queue yet
	endpoints []*domain.Endpoint
	running   []*domain.Place
}

func newLine(b testing.TB, task bool, hosts, waiting int) *line {
	b.Helper()
	models := NewLoadedModels(2, 10*time.Minute)
	selector := NewPrioritySelector(NewTestStatsCollector(), WithLoadedModels(models), WithQueue())
	endpoints := make([]*domain.Endpoint, hosts)
	report := func() {
		for _, endpoint := range endpoints {
			now := time.Now()
			endpoint.Availability.SetBackend(domain.BackendState{
				At: now, Loaded: []string{"big"}, Slots: map[string]int64{"big": 4}, AllSlots: 4,
				Contexts: map[string]int64{"big": 262144}, ContextUse: &domain.ContextUse{AsOf: now, Total: 1 << 20},
				PriorityRange: []int{0, 9},
			})
			models.SetLoaded(endpoint.URLString, []string{"big"}, now)
		}
	}
	installed := make([]domain.InstalledModel, 0, 3)
	for _, name := range []string{"Big", "Mid", "Small"} {
		installed = append(installed, domain.InstalledModel{Name: name, Aliases: []string{"my-" + name}, Slots: 4, Context: 262144})
	}
	candidates := make(map[string][]string, hosts)
	for i := range endpoints {
		endpoint := createPriorityEndpoint(fmt.Sprintf("host-%d", i), 9001+i, domain.StatusHealthy, 100-i%3)
		endpoint.Type, endpoint.LoadedModelsURLString = domain.ProfileSaguaro, endpoint.URLString+"/running"
		endpoint.Availability = domain.NewAvailability(nil, false, 0)
		endpoint.Availability.SetInstalled(installed)
		endpoints[i], candidates[endpoint.URLString] = endpoint, []string{"Big", "Mid", "Small"}
	}
	report()
	a := NewAdmission(selector, selector, nil, config.QueueConfig{Enabled: true, MaxWait: time.Hour, MaxQueuedBytes: 1 << 40},
		func() []*domain.Endpoint { return endpoints }, nil)
	request := func() *waiter {
		ctx := constants.WithRequestRank(context.WithValue(b.Context(), constants.ContextModelKey, "Big"), domain.RequestRank{Rank: 5})
		if task {
			levels := &domain.ModelLevels{Level: map[string]int{"Big": 0, "Mid": 1, "Small": 2}, Loadable: 2}
			ctx = constants.WithModelChoice(ctx, domain.NewModelChoice(candidates, nil).WithLevels(levels))
		}
		w := &waiter{
			ctx: deepened(ctx, 8), ticket: &domain.Ticket{Tokens: 1000, BodyBytes: 4000}, since: time.Now(), done: make(chan struct{}),
			endpoints: make(map[string]*domain.Endpoint, hosts), rank: 5, load: a.load(nil),
		}
		for _, endpoint := range endpoints {
			w.endpoints[endpoint.URLString] = endpoint
		}
		a.number(w)
		return w
	}
	l := &line{Admission: a, report: report, request: request, endpoints: endpoints}
	for range 4 * hosts {
		w := request()
		a.enqueue(w)
		a.dispatch(endpoints)
		if w.place == nil {
			b.Fatal("no place for the first requests")
		}
		l.running = append(l.running, w.place)
	}
	for range waiting {
		a.enqueue(request())
	}
	return l
}

func benchmarkHandOut(b *testing.B, task bool, hosts, waiting int) {
	l := newLine(b, task, hosts, waiting)
	reported := time.Now()
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		if time.Since(reported) > time.Second {
			l.report()
			reported = time.Now()
		}
		l.running[0].Release()
		first := l.waiting[0]
		b.StartTimer()
		l.dispatch(l.endpoints)
		b.StopTimer()
		if first.place == nil || len(l.waiting) != waiting-1 {
			b.Fatal("the place did not go to the first in line")
		}
		l.running = append(l.running[1:], first.place)
		l.enqueue(l.request())
		b.StartTimer()
	}
}

type benchKey int

// deepened adds values to ctx, as the middleware and the handlers do. They make every lookup
// in it longer.
func deepened(ctx context.Context, more int) context.Context {
	if more == 0 {
		return ctx
	}
	return deepened(context.WithValue(ctx, benchKey(more), more), more-1)
}

// Every change makes the dispatcher look at all that wait, so one that finds everything full
// must not cost much. Allocations stand for the time, which a busy machine would distort.
func TestAdmission_ManyWaitingCostLittle(t *testing.T) {
	const waiting = 100
	for _, task := range []bool{false, true} {
		l := newLine(t, task, 4, waiting)
		each := testing.AllocsPerRun(5, func() { l.dispatch(l.endpoints) }) / waiting
		if len(l.waiting) != waiting || each > 35 {
			t.Errorf("task %t: %d of %d still wait, %.0f allocations for each", task, len(l.waiting), waiting, each)
		}
	}
}

// The dispatcher does not look for a place where an endpoint is surely full, so that has to
// be true for every model.
func TestPrioritySelector_SurelyFull(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	names := []string{"Big", "nick", "mid", "small", "unheard-of", ""}
	full := 0
	for range 20000 {
		p := NewPrioritySelector(NewTestStatsCollector(), WithPriorityBusyThreshold(r.IntN(3)))
		endpoint := createPriorityEndpoint("a", 9001, domain.StatusHealthy, 1)
		endpoint.MaxActive = max(0, r.IntN(6)-2)
		if r.IntN(10) > 0 {
			endpoint.Availability = domain.NewAvailability(nil, false, 0)
			endpoint.Availability.SetInstalled([]domain.InstalledModel{{Name: "Big", Aliases: []string{"nick"}, Slots: int64(r.IntN(4))}})
			for range r.IntN(3) {
				state := domain.BackendState{At: time.Now(), Others: int64(r.IntN(3))}
				if model := names[2+r.IntN(2)]; r.IntN(3) > 0 {
					state.Loaded, state.Slots = []string{model}, map[string]int64{model: int64(r.IntN(4))}
				} else if r.IntN(2) == 0 {
					state.Slots = map[string]int64{}
				}
				endpoint.Availability.SetBackend(state)
			}
		}
		for range r.IntN(5) {
			p.IncrementConnections(endpoint)
		}
		if !p.surelyFull(endpoint) {
			continue
		}
		full++
		for _, name := range names {
			if p.hasRoom(modelCtx(t, name), endpoint) {
				t.Fatalf("there is room for %q, limit %d, running %d", name, p.activeLimit(endpoint, name), p.activeRequests(endpoint))
			}
		}
	}
	if full < 2000 {
		t.Errorf("only %d were full", full)
	}
}
