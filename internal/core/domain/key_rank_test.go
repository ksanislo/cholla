package domain

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestRankLimit(t *testing.T) {
	t.Parallel()
	e := &Endpoint{Name: "a", Availability: NewAvailability(nil, false, 0)}
	with := func(name string, credential ClientCredential) *Client {
		return &Client{Name: name, Keychain: map[string]ClientCredential{"a": credential}}
	}
	own, shared, rotated := with("own", ClientCredential{Key: "k-1"}), with("shared", ClientCredential{Shared: true}), with("own", ClientCredential{Key: "k-2"})
	want := func(what string, client *Client, limit int) {
		t.Helper()
		if got := e.RankLimit(client); got != limit {
			t.Errorf("%s: %d, want %d", what, got, limit)
		}
	}
	note := func(client *Client, sent, used int64, news bool) {
		t.Helper()
		if got := NewSentRank(e, client, int(sent)).Note(Known(used)); got != news {
			t.Errorf("sent %d and used %d: %t", sent, used, got)
		}
	}
	want("nothing is known", own, MaxRank)
	note(own, 9, 5, true)
	note(own, 9, 5, false) // said once
	want("its key is limited", own, 5)
	want("no other key is", shared, MaxRank)
	want("nor a new one", rotated, MaxRank)
	note(own, 3, 3, false)
	note(own, 5, 5, false)
	want("one within the limit says nothing about it", own, 5)
	note(own, 9, 9, false)
	want("it has been raised", own, MaxRank)
	note(own, 9, 5, true)

	note(shared, 8, 4, true)
	want("the endpoint's own key", nil, 4)
	e.Availability.ForgetRankLimits()
	want("another key of the endpoint", nil, MaxRank)
	if NewSentRank(e, own, 9).Note(Maybe[int64]{}) || (*SentRank)(nil).Note(Known[int64](1)) {
		t.Error("nothing was said")
	}

	e.ForwardClientKey = true
	if NewSentRank(e, nil, 9) != nil {
		t.Error("every request may have another key")
	}
}

func TestRankLimit_OlderRequestSaysNothingNew(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := &Endpoint{Name: "a", Availability: NewAvailability(nil, false, 0)}
		old := NewSentRank(e, nil, 9)
		if !old.Note(Known[int64](5)) {
			t.Fatal("the limit is news")
		}
		time.Sleep(time.Minute)
		NewSentRank(e, nil, 9).Note(Known[int64](9)) // it has been raised, and old still runs
		for range 3 {
			if old.Note(Known[int64](5)) {
				t.Error("warned about a limit that is gone")
			}
		}
		if got := e.RankLimit(nil); got != MaxRank {
			t.Errorf("limit %d from before it was raised", got)
		}
		time.Sleep(time.Minute)
		if !NewSentRank(e, nil, 9).Note(Known[int64](4)) || e.RankLimit(nil) != 4 {
			t.Error("a new limit is news")
		}
	})
}

func TestRankLimit_IsForgotten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := &Endpoint{Name: "a", Availability: NewAvailability(nil, false, 0)}
		NewSentRank(e, nil, 9).Note(Known[int64](5))
		time.Sleep(rankLimitAge - time.Second)
		if got := e.RankLimit(nil); got != 5 {
			t.Errorf("limit %d, and nothing says that it is gone", got)
		}
		time.Sleep(time.Second)
		if got := e.RankLimit(nil); got != MaxRank {
			t.Errorf("limit %d, so nobody will find out that it has been raised", got)
		}
		if NewSentRank(e, nil, 9).Note(Known[int64](5)) {
			t.Error("warned again about the same limit")
		}
		if got := e.RankLimit(nil); got != 5 {
			t.Errorf("limit %d after it was met again", got)
		}
	})
}
