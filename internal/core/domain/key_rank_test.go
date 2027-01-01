package domain

import "testing"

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
