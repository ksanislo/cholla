package domain

import "sync"

// keyRanks remembers, by key, the highest rank that a backend has let it have, if that is less
// than it was sent. Backends limit the rank of a key without an error, and a request would
// count on going ahead of others that it then has to wait for.
type keyRanks struct{ byKey sync.Map }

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
		if limit, known := e.Availability.keyRanks.byKey.Load(key); known {
			return limit.(int) //nolint:forcetypeassert,errcheck // only SentRank.Note stores here
		}
	}
	return MaxRank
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
	sent := &SentRank{said: endpoint.Availability, key: key, Rank: rank}
	if client != nil {
		sent.Client = client.Name
	}
	return sent
}

// Note takes in the rank that the backend really uses for the request. It returns true if that
// shows a limit that was not known.
func (s *SentRank) Note(used Maybe[int64]) bool {
	if s == nil || !used.Known || used.Value < 0 {
		return false
	}
	known, limited := s.said.keyRanks.byKey.Load(s.key)
	if int(used.Value) < s.Rank {
		s.said.keyRanks.byKey.Store(s.key, int(used.Value))
		return known != any(int(used.Value))
	}
	if limited && s.Rank > known.(int) { //nolint:forcetypeassert,errcheck // see RankLimit
		s.said.keyRanks.byKey.Delete(s.key) // it has been raised
	}
	return false
}

// LoweredRank is a request that its host gave a lower rank than it was sent with.
type LoweredRank struct {
	Client     string
	Sent, Used int
}
