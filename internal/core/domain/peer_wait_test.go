package domain

import (
	"strings"
	"testing"
	"time"
)

func TestParsePeerWait(t *testing.T) {
	sent := PeerWait{ID: "abc", Longest: 20 * time.Second}
	if got, ok := ParsePeerWait(sent.String()); !ok || got != sent {
		t.Errorf("got %+v, %v", got, ok)
	}
	for _, header := range []string{"", "20s", "20s; id=", "0s; id=a", "1ms; id=a", "-5s; id=a", "x; id=a", "20s; a", "20s; id=" + strings.Repeat("a", 65)} {
		if got, ok := ParsePeerWait(header); ok {
			t.Errorf("%q gives %+v", header, got)
		}
	}
}
