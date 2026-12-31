package balancer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// BenchmarkAdmission_DispatchAllFull is one look at a long queue while every host and every
// linked gateway is full. It happens under the queue's lock.
func BenchmarkAdmission_DispatchAllFull(b *testing.B) {
	for _, tt := range []struct{ hosts, peers, waiting int }{{3, 1, 50}, {16, 0, 600}, {16, 2, 600}} {
		b.Run(fmt.Sprintf("hosts=%d/peers=%d/waiting=%d", tt.hosts, tt.peers, tt.waiting), func(b *testing.B) {
			models := NewLoadedModels(2, 10*time.Minute)
			selector := NewPrioritySelector(NewTestStatsCollector(), WithLoadedModels(models), WithQueue())
			var endpoints []*domain.Endpoint
			for i := range tt.hosts + tt.peers {
				endpoint := createPriorityEndpoint(fmt.Sprintf("e%d", i), 9001+i, domain.StatusHealthy, 100)
				endpoint.LoadedModelsURLString = endpoint.URLString + "/running"
				endpoints = append(endpoints, endpoint)
				if i < tt.hosts {
					endpoint.MaxActive = 2
					models.SetLoaded(endpoint.URLString, []string{"m0"}, time.Now())
					selector.IncrementConnections(endpoint)
					selector.IncrementConnections(endpoint)
					continue
				}
				endpoint.Peer = true
				loaded, report := true, domain.FleetReport{Waits: true, Recalls: true, Revision: "1"}
				for j := range 20 {
					report.Models = append(report.Models, domain.FleetModel{ID: fmt.Sprintf("m%d", j), Loaded: &loaded, Places: 2})
				}
				models.SetFleet(endpoint.URLString, &report, time.Now())
			}
			a := NewAdmission(selector, selector, nil, queueConfig(), func() []*domain.Endpoint { return endpoints }, nil)
			ctx, cancel := context.WithCancel(context.WithValue(b.Context(), constants.ContextModelKey, "m0"))
			defer cancel()
			a.mu.Lock()
			a.dispatching = true // only the benchmark looks at the queue
			a.mu.Unlock()
			for range tt.waiting + 2*tt.peers {
				go func() { _, _ = a.Admit(ctx, &domain.Ticket{}, endpoints) }()
			}
			for waiting := 0; waiting < tt.waiting; time.Sleep(time.Millisecond) {
				a.mu.Lock()
				waiting = len(a.waiting)
				a.mu.Unlock()
			}
			for b.Loop() {
				a.mu.Lock()
				a.dispatch(endpoints)
				a.mu.Unlock()
			}
		})
	}
}
