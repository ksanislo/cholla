package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestAvailability_KnowsPeerHost(t *testing.T) {
	t.Parallel()
	said := &PeerHosts{At: time.Now(), Revision: "r1", Hosts: []FleetHost{{Name: "box-a"}, {Name: "box-b"}}}
	endpoint := &Endpoint{Name: "north", Peer: true, Availability: NewAvailability(nil, false, 0)}
	assert.False(t, endpoint.Availability.KnowsPeerHost("box-a"), "nothing has been asked yet")
	endpoint.Availability.SetPeerHosts(said)
	assert.True(t, endpoint.Availability.KnowsPeerHost("box-a"))
	assert.True(t, endpoint.Availability.KnowsPeerHost("box-b"))
	assert.False(t, endpoint.Availability.KnowsPeerHost("box-c"))
	assert.False(t, endpoint.Availability.KnowsPeerHost("north"), "the gateway itself is no host behind it")
	assert.False(t, endpoint.Availability.KnowsPeerHost(""), "nothing to ask about")
	endpoint.Availability.SetPeerHosts(nil)
	assert.False(t, endpoint.Availability.KnowsPeerHost("box-a"), "the peer says nothing any more")
	plain := &Endpoint{Name: "plain"}
	assert.False(t, plain.Availability.KnowsPeerHost("box-a"), "without an Availability")
}
