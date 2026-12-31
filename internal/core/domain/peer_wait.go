package domain

import (
	"context"
	"strings"
	"time"
)

const (
	// PeerWaitLongest is the longest that a request handed to a peer waits there before the
	// peer gives it back. Like FleetWait it is well below the time after which proxies in
	// between give up, since one that did would leave it unknown whether a host has begun.
	PeerWaitLongest = FleetWait

	// PeerWaitShortest is the least that is worth sending a request for.
	PeerWaitShortest = time.Second

	// maxPeerWaitID is plenty for the names that Olla makes.
	maxPeerWaitID = 64
)

// PeerWait goes with a request that an Olla without a place for it hands to a peer, to wait
// in the peer's queue. Without it a full peer refuses a request at once.
type PeerWait struct {
	// ID is the same at each try, so that the peer gives the request its old turn again.
	ID      string
	Longest time.Duration
}

// String is the form of the header.
func (p PeerWait) String() string { return p.Longest.String() + "; id=" + p.ID }

// ParsePeerWait reads the header. ok is false if it does not ask for a wait.
func ParsePeerWait(header string) (wait PeerWait, ok bool) {
	longest, id, _ := strings.Cut(header, ";")
	id, named := strings.CutPrefix(strings.TrimSpace(id), "id=")
	d, err := time.ParseDuration(strings.TrimSpace(longest))
	if err != nil || d < PeerWaitShortest || !named || id == "" || len(id) > maxPeerWaitID {
		return PeerWait{}, false
	}
	return PeerWait{ID: id, Longest: d}, true
}

type peerWaitContextKey struct{}

// WithPeerWait marks a request that is to wait at a peer: on its way there, and at the peer.
func WithPeerWait(ctx context.Context, wait PeerWait) context.Context {
	return context.WithValue(ctx, peerWaitContextKey{}, wait)
}

// PassesThrough reports whether another Olla forwarded the request and does the waiting
// for a place itself.
func PassesThrough(ctx context.Context) bool {
	_, waits := PeerWaitFrom(ctx)
	return IsViaOlla(ctx) && !waits
}

// PeerWaitFrom returns the wait that was asked for, if any.
func PeerWaitFrom(ctx context.Context) (wait PeerWait, ok bool) {
	wait, ok = ctx.Value(peerWaitContextKey{}).(PeerWait)
	return wait, ok
}
