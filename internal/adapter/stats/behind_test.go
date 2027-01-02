package stats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// The machine that answered behind a linked gateway is kept in the record of a request, in
// the live view and in the summaries, and every machine has a line of its own.
func TestBehind(t *testing.T) {
	t.Parallel()
	log := NewRequestLog()

	running := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "now", Model: "m"}, domain.StickyAffinity{})
	running.Attempt(host("north"), "m")
	running.NotePeerAnswer("box-a", "real")
	live := log.Live(nil)
	require.Len(t, live, 1)
	assert.Equal(t, "north", live[0].Host, "the link keeps its place")
	assert.Equal(t, "box-a", live[0].Behind)
	assert.Equal(t, "real", live[0].Model)

	for id, behind := range map[string]string{"one": "box-a", "two": "box-b"} {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: id, Model: "m"}, domain.StickyAffinity{})
		progress.Attempt(host("north"), "m")
		progress.NotePeerAnswer(behind, "real")
		log.Finish(progress, answered)
	}
	plain := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "plain", Model: "m"}, domain.StickyAffinity{})
	plain.Attempt(host("north"), "m")
	log.Finish(plain, answered)

	byID := make(map[string]domain.RequestRecord)
	for _, record := range log.Recent(nil, 10) {
		byID[record.ID] = record
	}
	require.Len(t, byID, 3)
	assert.Equal(t, "box-a", byID["one"].Behind)
	assert.Equal(t, "box-b", byID["two"].Behind)
	assert.Empty(t, byID["plain"].Behind, "one whose answer says nothing")
	for _, record := range byID {
		assert.Equal(t, "north", record.Host)
	}

	got := log.Summaries(nil)
	require.Len(t, got.Models, 3, "every machine behind the link has a line of its own")
	assert.Equal(t, []string{"", "box-a", "box-b"}, []string{got.Models[0].Behind, got.Models[1].Behind, got.Models[2].Behind})
	for _, line := range got.Models {
		assert.Equal(t, "north", line.Host)
		assert.Equal(t, 1, line.Count)
	}
}
