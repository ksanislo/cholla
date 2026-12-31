package balancer

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

func account(client *domain.Client) *domain.Client {
	domain.NewClientAccount(client)
	return client
}

func TestMembersChanged_WhoWaits(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := newGate(t, queueConfig(), false, 1)
		both := map[string]domain.ClientCredential{"a": {}, "b": {}}
		gone := account(&domain.Client{Name: "gone", Keychain: both})
		stays := account(&domain.Client{Name: "stays", Keychain: both})
		loses := account(&domain.Client{Name: "loses", Keychain: both})
		running := g.take(as(modelCtx(t, "m"), gone), "a")
		errs := make(map[string]chan error)
		for _, client := range []*domain.Client{gone, stays, loses} {
			result := make(chan error, 1)
			errs[client.Name] = result
			go func() {
				place, err := g.admit(as(modelCtx(t, "m"), client))
				if err == nil {
					place.Release()
				}
				result <- err
			}()
			synctest.Wait()
		}
		gone.Account().Revoke()
		loses.Account().Update(&domain.Client{Name: "loses", Keychain: map[string]domain.ClientCredential{"other": {}}})
		stays.Account().Update(&domain.Client{Name: "stays", MaxConcurrent: 1, Keychain: both})
		g.MembersChanged()
		synctest.Wait()
		for name, status := range map[string]int{"gone": http.StatusUnauthorized, "loses": http.StatusServiceUnavailable} {
			select {
			case err := <-errs[name]:
				if refusal, ok := err.(*domain.AdmissionError); !ok || refusal.Status != status { //nolint:errorlint // it is not wrapped here
					t.Errorf("%s: %v, want a %d", name, err, status)
				}
			default:
				t.Errorf("%s still waits", name)
			}
		}
		select {
		case err := <-errs["stays"]:
			t.Fatalf("stays: %v", err)
		default:
		}
		if load := g.clients["gone"]; load == nil || load.total != 1 {
			t.Error("the running request of a removed client still counts")
		}
		running.Release()
		if err := <-errs["stays"]; err != nil {
			t.Errorf("stays: %v", err)
		}
		g.MembersChanged()
		if g.clients["gone"] != nil {
			t.Error("nothing is left of a removed client")
		}
		g.refused(as(modelCtx(t, "m"), gone), http.StatusUnauthorized)
	})
}

// A changed limit counts at once, not only when the client's next request comes. The requests in
// line at a peer count for it, too.
func TestMembersChanged_Limits(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		g := lineGate(t, queueConfig(), false, "b")
		defer g.Close()
		client := &domain.Client{Name: "k", MaxConcurrent: 1}
		ctx := as(modelCtx(t, "m"), client)
		account(client)
		away := g.inLine(ctx, &domain.Ticket{})
		g.set("a", false)
		g.set("b", true)
		here := g.waitAll(0, ctx)
		time.Sleep(aMoment)
		if len(here) > 0 {
			t.Fatal("more than its limit")
		}
		client.Account().Update(&domain.Client{Name: "k", MaxConcurrent: 2, Keychain: client.Keychain})
		away.Began() // or the place on a would be kept for it
		g.MembersChanged()
		synctest.Wait()
		if len(here) != 1 {
			t.Error("still waits by the old limit")
		}
		away.Release()
		g.assertIdle()
	})
}
