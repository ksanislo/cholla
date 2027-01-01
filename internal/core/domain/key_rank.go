package domain

import (
	"sync"
	"time"
)

// keyRanks remembers, by key, the highest rank that a backend has let it have, if that is less
// than it was sent. Backends limit the rank of a key without an error, and a request would
// count on going ahead of others that it then has to wait for.
type keyRanks struct{ byKey sync.Map }

// rankLimit is what the request that was sent last has shown.
type rankLimit struct {
	sent time.Time
	rank int // MaxRank if there is no limit any more
}

// rankLimitAge is how long a limit counts after the last request that met it. While its host is
// full, a request that would go ahead there is sent elsewhere because of the limit, and so none
// would ever find out that it has been raised.
const rankLimitAge = time.Hour

// keyOf returns the key that client's requests carry to e, or "" for the endpoint's own. ok is
// false if each request brings its own.
func (e *Endpoint) keyOf(client *Client) (key string, ok bool) {
	if client == nil {
		return "", !e.ForwardClientKey
	}
	credential, _ := client.Credential(e)
	return credential.Key, true
}

// RankLimit is the highest rank that requests of client have here, as far as is known.
func (e *Endpoint) RankLimit(client *Client) int {
	if key, ok := e.keyOf(client); ok && e.Availability != nil {
		if limit, known := e.Availability.keyRanks.of(key); known && time.Since(limit.sent) < rankLimitAge {
			return limit.rank
		}
	}
	return MaxRank
}

func (k *keyRanks) of(key string) (limit rankLimit, known bool) {
	value, _ := k.byKey.Load(key)
	limit, known = value.(rankLimit)
	return limit, known
}

// ForgetRankLimits is for when the endpoint's own key may have changed.
func (a *Availability) ForgetRankLimits() {
	if a != nil {
		a.keyRanks.byKey.Clear()
	}
}

// SentRank is the rank that a backend was told with a request.
type SentRank struct {
	said *Availability
	at   time.Time
	key  string
	// Client is the name of who sent it.
	Client string
	Rank   int
}

// NewSentRank returns nil if what the backend makes of the rank would say nothing about others.
func NewSentRank(endpoint *Endpoint, client *Client, rank int) *SentRank {
	key, ok := endpoint.keyOf(client)
	if !ok || endpoint.Availability == nil {
		return nil
	}
	sent := &SentRank{said: endpoint.Availability, key: key, Rank: rank, at: time.Now()}
	if client != nil {
		sent.Client = client.Name
	}
	return sent
}

// Note takes in the rank that the backend really uses for the request. It returns true if that
// shows a limit that was not known. A request that was sent before the one that the limit is
// known from says nothing new, however long it still runs.
func (s *SentRank) Note(used Maybe[int64]) bool {
	if s == nil || !used.Known || used.Value < 0 {
		return false
	}
	known, limited := s.said.keyRanks.of(s.key)
	if limited && s.at.Before(known.sent) {
		return false
	}
	switch rank := int(used.Value); {
	case rank < s.Rank:
		s.said.keyRanks.byKey.Store(s.key, rankLimit{rank: rank, sent: s.at})
		return !limited || known.rank != rank
	case limited && s.Rank > known.rank: // it has been raised
		s.said.keyRanks.byKey.Store(s.key, rankLimit{rank: MaxRank, sent: s.at})
	}
	return false
}

// LoweredRank is a request that its host gave a lower rank than it was sent with.
type LoweredRank struct {
	Client     string
	Sent, Used int
}
