package balancer

import (
	"testing"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// A host that is only expected to load the model may take minutes, or never get up. A chat had
// better wait where it is until the host itself says that it has the model.
func TestAdmission_PinnedChatDoesNotMoveToAnExpectedLoad(t *testing.T) {
	for _, tt := range []struct {
		name     string
		loadedAt time.Duration // when b says that it has the model, 0 for never
		want     string
		after    time.Duration
	}{
		{"never loaded", 0, "a", 2 * time.Minute},
		{"loaded in the end", 40 * time.Second, "b", 40 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				g := newGate(t, queueConfig(), true, 1, 2)
				g.sticky.cfg.MaxWaitSeconds = 60
				g.report("m", "")
				ctx, start := modelCtx(t, "m"), time.Now()
				g.take(session(ctx, "chat"), "a").Release()
				busy := g.take(ctx, "a")
				loading := g.take(ctx, "b") // waits there for the load
				go func() {
					for range 125 {
						time.Sleep(time.Second)
						loaded := ""
						if tt.loadedAt > 0 && time.Since(start) >= tt.loadedAt {
							loaded = "m"
						}
						g.report("m", loaded)
					}
				}()
				time.AfterFunc(2*time.Minute, busy.Release)
				place, err := g.Admit(session(ctx, "chat"), &domain.Ticket{}, g.endpoints)
				if err != nil {
					t.Fatal(err)
				}
				if took := time.Since(start).Truncate(time.Second); place.Endpoint.Name != tt.want || took != tt.after {
					t.Errorf("went to %s after %v, want %s after %v", place.Endpoint.Name, took, tt.want, tt.after)
				}
				place.Release()
				loading.Release()
				time.Sleep(2 * time.Minute)
			})
		})
	}
}
