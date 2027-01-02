package stats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// One model stands in one name: the record takes the spelling of the host that answers, be it
// the name it lists itself or one of the names it takes for it. A name that no host knows stays
// as it was asked for, and what was asked for as a task stands in the task column only.
func TestRequestLog_RecordedName(t *testing.T) {
	t.Parallel()
	log := NewRequestLog()
	host := host("s")
	host.Availability = domain.NewAvailability(nil, false, 0)
	host.Availability.SetInstalled([]domain.InstalledModel{{Name: "Qwen4-35B-A3B-UD-Q4_K_XL", Aliases: []string{"qwen4"}}})

	record := func(id string, about domain.RequestAbout, asked string) domain.RequestRecord {
		about.ID, about.Started = id, time.Now()
		progress := log.Begin(about, domain.StickyAffinity{})
		progress.Attempt(host, asked)
		log.Finish(progress, answered)
		for _, got := range log.Recent(nil, 10) {
			if got.ID == id {
				return got
			}
		}
		require.FailNow(t, "no record of "+id)
		return domain.RequestRecord{}
	}

	for _, tt := range []struct{ name, asked, want string }{
		{"another case of a listed name", "qwen4-35b-a3b-ud-q4_k_xl", "Qwen4-35B-A3B-UD-Q4_K_XL"},
		{"the listed name itself", "Qwen4-35B-A3B-UD-Q4_K_XL", "Qwen4-35B-A3B-UD-Q4_K_XL"},
		{"a name the host takes for it", "qwen4", "Qwen4-35B-A3B-UD-Q4_K_XL"},
		{"a name no host knows", "another-model", "another-model"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := record(tt.name, domain.RequestAbout{Model: tt.asked}, tt.asked)
			assert.Equal(t, tt.want, got.Model)
			assert.Equal(t, "s", got.Host)
		})
	}

	t.Run("a task stays in the task column", func(t *testing.T) {
		t.Parallel()
		got := record("a task", domain.RequestAbout{Model: "chat", Task: "chat"}, "qwen4-35b-a3b-ud-q4_k_xl")
		assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", got.Model)
		assert.Equal(t, "chat", got.Task)
	})
}
