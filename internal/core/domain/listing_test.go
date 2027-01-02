package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Two listed names that differ only by case fold to no spelling, so that neither stands in
// for the other: there is no way to tell which one a name in another case was meant for.
func TestModelNames_NamesThatDifferOnlyByCase(t *testing.T) {
	t.Parallel()
	a := NewAvailability(nil, false, 0)
	a.SetInstalled([]InstalledModel{{Name: "Qwen4"}, {Name: "qwen4"}, {Name: "Small"}})
	names := a.ModelNames()
	for _, said := range []string{"Qwen4", "qwen4", "QWEN4"} {
		assert.Equal(t, said, names.Of(said), "the names stay as they were asked")
	}
	assert.Equal(t, "Small", names.Of("small"), "the rest of the listing folds as before")
}

// The table is folded when the listing is set, so a later listing replaces it whole.
func TestModelNames_FollowsTheListing(t *testing.T) {
	t.Parallel()
	a := NewAvailability(nil, false, 0)
	assert.Equal(t, "anything", a.ModelNames().Of("anything"), "nothing has been listed")
	a.SetInstalled([]InstalledModel{{Name: "Big", Aliases: []string{"big-one"}}})
	assert.Equal(t, "Big", a.ModelNames().Of("big-one"))
	a.SetInstalled([]InstalledModel{{Name: "Small"}})
	assert.Equal(t, "Small", a.ModelNames().Of("small"))
	assert.Equal(t, "big-one", a.ModelNames().Of("big-one"), "the earlier listing is gone")
	a.SetInstalled(nil)
	assert.Equal(t, "small", a.ModelNames().Of("small"), "nothing is listed any more")
}
