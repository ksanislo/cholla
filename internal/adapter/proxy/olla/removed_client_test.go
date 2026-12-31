package olla

import (
	"testing"

	"github.com/thushan/olla/internal/core/domain"
)

// A probe whose client is removed says nothing about the host. The next request has to be let
// through to try it, not wait until the breaker's time is up again.
func TestStillAllowed_RemovedClientEndsTheProbe(t *testing.T) {
	client := &domain.Client{Name: "alice", Keychain: map[string]domain.ClientCredential{"a": {}}}
	domain.NewClientAccount(client)
	client.Account().Revoke()
	cb := openCircuitBreaker(1)
	open, attempt := cb.IsOpen(HalfOpenStaleness)
	if open || attempt == 0 {
		t.Fatal("the first request after the pause is a probe")
	}
	if stillAllowed(domain.WithClient(t.Context(), client), &domain.Endpoint{Name: "a"}, cb, attempt) == nil {
		t.Fatal("a removed client is refused")
	}
	if open, _ = cb.IsOpen(HalfOpenStaleness); open {
		t.Error("the breaker has opened again")
	}
}
