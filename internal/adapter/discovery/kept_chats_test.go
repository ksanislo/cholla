package discovery

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestPollSaguaro_Chats(t *testing.T) {
	const tag = "00000000000000ab"
	capacity := func(more string) string {
		return `{"format":1,"state":"ready","model":"M","slots":{"total":2,"busy":0}` + more + `}`
	}
	fake := &fakeSaguaro{bodies: map[string]string{
		"/health": `{"status":"ok","model":"M"}`, "/v1/models": saguaroModels,
		"/capacity": capacity(`,"chats_rev":1`),
		"/chats":    `{"complete":true,"chats_rev":1,"chats":[{"tag":"00000000000000AB","model":"M","tokens":5,"at":4,"idle_s":3,"where":"ram"},{"tag":"../x"},{"tag":""}]}`,
	}}
	poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
	set := func(path, body string) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.bodies[path] = body
	}
	asked := func() int {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.asked["GET /chats"]
	}
	poll := func() (domain.KeptChat, bool) {
		poller.pollAll(t.Context())
		return endpoint.Availability.Chat(tag)
	}

	chat, ok := poll()
	require.True(t, ok)
	assert.Equal(t, int64(5), chat.Tokens)
	assert.Equal(t, domain.ChatInRAM, chat.Where)
	assert.Equal(t, int64(4), chat.Position)
	assert.InDelta(t, 3, time.Since(chat.LastUsed).Seconds(), 2)
	tokens, _ := endpoint.Availability.ChatTokens(time.Hour)
	assert.Equal(t, int64(5), tokens, "the entries without a proper tag are left out")
	poll()
	assert.Equal(t, 1, asked(), "not read at every poll")
	known, _ := poller.chatRevs.Load(endpoint.URLString)
	last, ok := known.(chatsRead)
	require.True(t, ok)
	last.at = last.at.Add(-chatsReread)
	poller.chatRevs.Store(endpoint.URLString, last)
	set("/chats", `{"complete":true,"chats_rev":1,"chats":[{"tag":"`+tag+`","model":"M","tokens":6,"at":6,"idle_s":0,"where":"card"}]}`)
	chat, _ = poll()
	assert.Equal(t, int64(6), chat.Tokens, "a turn changes the list, but not its revision")

	set("/capacity", capacity(`,"chats_rev":1,"started_at":99`))
	set("/chats", `[{"tag":"`+tag+`","model":"M","tokens":7,"at":7,"where":"card"}]`)
	chat, _ = poll()
	assert.Equal(t, int64(7), chat.Tokens, "a restart counts from the beginning, and a bare list will do")
	assert.True(t, chat.LastUsed.IsZero(), "a position says nothing about when")
	assert.Equal(t, 3, asked())

	set("/capacity", capacity(`,"chats_rev":2`))
	set("/chats", `{"chats":3}`)
	_, ok = poll()
	assert.False(t, ok)
	poll()
	assert.Equal(t, 4, asked(), "nonsense is not asked for again")

	set("/capacity", capacity(""))
	poll()
	assert.Equal(t, 4, asked())
	assert.False(t, endpoint.Availability.KeepsChats())
}

func TestParseChats_Bounded(t *testing.T) {
	body := []byte("[")
	for range maxKeptChats + 5 {
		body = append(body, `{"tag":"0000000000000001"},`...)
	}
	body = append(body[:len(body)-1], ']')
	list, rev, err := parseChats(body, time.Now())
	require.NoError(t, err)
	assert.Nil(t, rev)
	assert.False(t, list.Complete)
}
