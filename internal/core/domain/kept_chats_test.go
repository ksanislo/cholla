package domain

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestKeptChats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := NewAvailability(nil, false, 0)
		if (*Availability)(nil).KeepsChats() || a.KeepsChats() {
			t.Fatal("nothing is known yet")
		}
		ended := time.Now()
		chat := KeptChat{Tag: "0000000000000001", Model: "m", Where: ChatOnCard, Tokens: 100, LastUsed: ended}
		twin, filed, old := chat, chat, chat
		twin.Tag, filed.Tag, old.Tag = "2", "3", "4"
		filed.Where, old.LastUsed = ChatOnFile, ended.Add(-2*time.Hour)
		a.SetChats(NewChatList([]KeptChat{chat, twin, filed, old}, true, ended))
		if tokens, known := a.ChatTokens(time.Hour); tokens != 100 || !known {
			t.Errorf("%d tokens, %t: a chat with two names counts once, files and old ones do not", tokens, known)
		}
		if a.HasDropped([]string{"gone"}, ended) {
			t.Error("the list is not newer than the turn")
		}
		time.Sleep(5 * time.Second)
		a.ConfirmChats(time.Now())
		if a.HasDropped([]string{"gone"}, ended) {
			t.Error("a turn may have given a chat that is still there a new name")
		}
		a.SetChats(NewChatList([]KeptChat{chat, twin, filed, old}, true, time.Now()))
		if !a.HasDropped([]string{"gone"}, ended) || a.HasDropped([]string{"gone", "3"}, ended) || a.HasDropped(nil, ended) {
			t.Error("dropped means that no name is listed")
		}
		a.SetChats(NewChatList(nil, false, time.Now()))
		if a.HasDropped([]string{"gone"}, ended) {
			t.Error("a list with gaps proves nothing")
		}
		time.Sleep(time.Minute)
		if a.KeepsChats() {
			t.Error("the list is too old")
		}
		a.SetBackend(BackendState{At: time.Now(), StartedAt: ended.Add(time.Second)})
		if !a.HasDropped([]string{"x"}, ended) || a.HasDropped([]string{"x"}, time.Now()) {
			t.Error("a restart ends all chats before it")
		}
	})
}

func TestChatTag(t *testing.T) {
	// Backends keep these names across restarts, so the value itself must not change.
	if got := ChatTag("conv:1"); len(got) != 16 || got != ChatTag("conv:1") || got == ChatTag("conv:2") {
		t.Error(got)
	}
	if got := ChatTag(""); got != "cbf29ce484222325" {
		t.Error(got)
	}
}
