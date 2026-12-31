package discovery

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	// maxCards and maxThinkingLevels bound what is kept of a host's lists.
	maxCards          = 16
	maxThinkingLevels = 10
	maxReportedNames  = 64

	// clockTolerance is how far a host's clock may seem off before its times are moved. The
	// Date header has whole seconds only.
	clockTolerance = 2 * time.Second

	maxReportedSeconds = 365 * 24 * 3600
)

// optional is a field that must not cost the rest of the answer when it has another form
// than expected, as in another version of the host.
type optional[T any] struct{ value *T }

func (o *optional[T]) UnmarshalJSON(data []byte) error {
	var value *T
	if json.Unmarshal(data, &value) == nil {
		o.value = value
	}
	return nil
}

func (o optional[T]) or(missing T) T {
	if o.value == nil {
		return missing
	}
	return *o.value
}

type reportedError struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	At      float64 `json:"at"`
}

type reportedAbilities struct {
	Images   optional[bool]     `json:"images"`
	Video    optional[bool]     `json:"video"`
	Tools    optional[bool]     `json:"tools"`
	Thinking optional[string]   `json:"thinking"`
	Levels   optional[[]string] `json:"thinking_levels"`
}

// reportedTraits are the fields that GET /capacity and the entries of the model list share.
type reportedTraits struct {
	Images        optional[bool]              `json:"images"`
	Abilities     optional[reportedAbilities] `json:"abilities"`
	Error         optional[reportedError]     `json:"error"`
	Quant         optional[string]            `json:"quant"`
	Family        optional[string]            `json:"family"`
	Size          optional[float64]           `json:"size_bytes"`
	ReadTPS       optional[float64]           `json:"read_tps"`
	WriteTPS      optional[float64]           `json:"write_tps"`
	BytesPerToken optional[float64]           `json:"bytes_per_token"`
	Params        paramCount                  `json:"params"`
	ParamsActive  paramCount                  `json:"params_active"`
}

// traits leaves out the error, which in a capacity report may be about another model.
func (r *reportedTraits) traits() domain.ModelTraits {
	abilities := r.Abilities.or(reportedAbilities{})
	traits := domain.ModelTraits{
		Images: abilities.Images.value, Video: abilities.Video.value, Tools: abilities.Tools.value,
		Quant: cleanNote(r.Quant.or("")), Family: cleanNote(r.Family.or("")),
		Params: cleanNote(string(r.Params)), ActiveParams: cleanNote(string(r.ParamsActive)),
		Size:    int64(max(0, r.Size.or(0))),
		ReadTPS: max(0, r.ReadTPS.or(0)), WriteTPS: max(0, r.WriteTPS.or(0)),
	}
	if traits.Images == nil {
		traits.Images = r.Images.value
	}
	// Outside this range it is no ratio of bytes to tokens, and requests are judged by it.
	if ratio := r.BytesPerToken.or(0); ratio >= 1 && ratio <= 16 {
		traits.BytesPerToken = ratio
	}
	switch thinking := abilities.Thinking.or(""); thinking {
	case domain.ThinkingAlways, "switchable", "none":
		traits.Thinking = thinking
	}
	for _, level := range abilities.Levels.or(nil) {
		if level = cleanNote(level); level != "" && len(traits.ThinkingLevels) < maxThinkingLevels {
			traits.ThinkingLevels = append(traits.ThinkingLevels, level)
		}
	}
	return traits
}

func (r *reportedTraits) loadError(clock hostClock) *domain.LoadError {
	failed := r.Error.value
	if failed == nil {
		return nil
	}
	return &domain.LoadError{Code: cleanNote(failed.Code), Message: cleanNote(failed.Message), At: clock.time(failed.At)}
}

// hostClock is how far this machine's clock is ahead of a host's.
type hostClock time.Duration

func clockOf(header http.Header) hostClock {
	date, err := http.ParseTime(header.Get("Date"))
	if err != nil {
		return 0
	}
	if ahead := time.Since(date); ahead.Abs() > clockTolerance {
		return hostClock(ahead)
	}
	return 0
}

// time turns a host's Unix seconds into a time here. It is zero for anything that is none.
func (c hostClock) time(seconds float64) time.Time {
	if !(seconds > 0) || seconds > math.MaxUint32 {
		return time.Time{}
	}
	at := time.UnixMilli(int64(seconds * 1000)).Add(time.Duration(c))
	if now := time.Now(); at.After(now) {
		return now // it is about something that has happened
	}
	return at
}

func reportedDuration(seconds float64) time.Duration {
	if !(seconds > 0) {
		return 0
	}
	return time.Duration(min(seconds, maxReportedSeconds) * float64(time.Second))
}

// reportedHost are the fields of GET /capacity about the host rather than its model.
type reportedHost struct {
	Load optional[struct {
		Since float64           `json:"since"`
		ETA   float64           `json:"eta_s"`
		Share optional[float64] `json:"share"`
	}] `json:"load"`
	Blocked optional[struct {
		Reason  string  `json:"reason"`
		Message string  `json:"message"`
		Since   float64 `json:"since"`
	}] `json:"blocked"`
	Hardware optional[struct {
		Cards []struct {
			Name  string            `json:"name"`
			Total float64           `json:"vram_total"`
			Used  float64           `json:"vram_used"`
			Other optional[float64] `json:"vram_other"`
		} `json:"cards"`
		RAMTotal     float64 `json:"ram_total"`
		RAMAvailable float64 `json:"ram_available"`
	}] `json:"hardware"`
	Version       optional[string]  `json:"version"`
	StartedAt     optional[float64] `json:"started_at"`
	PriorityRange optional[[]int]   `json:"priority_range"`
	// ChatsRev changes with the list of kept chats.
	ChatsRev optional[int64] `json:"chats_rev"`
	// UnloadsIn is null for a model that stays, and missing if that is not known.
	UnloadsIn json.RawMessage `json:"unloads_in_s"`
}

// describe adds to state what the host says about itself, apart from its places.
func (c *saguaroCapacity) describe(state *domain.BackendState) {
	state.Error = c.loadError(c.clock)
	state.StartedAt = c.clock.time(c.StartedAt.or(0))
	if load := c.Load.value; load != nil {
		state.Load = &domain.LoadProgress{Since: c.clock.time(load.Since), ETA: reportedDuration(load.ETA)}
		if share := load.Share.value; share != nil && *share >= 0 && *share <= 1 {
			state.Load.Share = share
		}
	}
	if blocked := c.Blocked.value; blocked != nil && c.State != capacityReady {
		state.Blocked = &domain.Blocked{Reason: blockedReason(blocked.Reason, blocked.Message), Since: c.clock.time(blocked.Since)}
	}
	if span := c.PriorityRange.or(nil); len(span) == 2 && span[0] <= span[1] {
		state.PriorityRange = span
	}
	if hardware := c.Hardware.value; hardware != nil {
		state.Hardware = &domain.Hardware{RAMTotal: int64(max(0, hardware.RAMTotal)), RAMAvailable: int64(max(0, hardware.RAMAvailable))}
		for _, card := range hardware.Cards[:min(len(hardware.Cards), maxCards)] {
			kept := domain.Card{Name: cleanNote(card.Name), Total: int64(max(0, card.Total)), Used: int64(max(0, card.Used))}
			if card.Other.value != nil {
				kept.Other = new(int64(max(0, *card.Other.value)))
			}
			state.Hardware.Cards = append(state.Hardware.Cards, kept)
		}
	}

	if state.Paused == capacityFailed && state.Error != nil {
		if state.Coming == "" {
			state.Coming = c.Model
		}
		if at := state.Error.At; !at.IsZero() && time.Since(at) >= domain.FailedLoadPause {
			// It says so until a load works, so somebody has to ask for one.
			state.Paused, state.Coming = "", ""
		}
	}
	// While it loads, the load itself says more. Any other request would need one.
	if state.Blocked != nil && (state.Paused == "" || state.Paused == capacityFailed) {
		state.Paused, state.Coming = domain.PausedBlocked, ""
	}
}

// blockedReason is what people read about why a host cannot load. Since version 10 of the
// contract reason is a code and message the sentence, before that reason was the sentence.
func blockedReason(reason, message string) string {
	if message = cleanNote(message); message != "" {
		return message
	}
	switch reason = cleanNote(reason); {
	case reason == "cards_in_use":
		return "another program is using its cards"
	case reason == "cards_held":
		return "its cards are reserved for a while"
	case !strings.Contains(reason, " "):
		return "it cannot load a model now" // a code that is not known here, or nothing
	}
	return reason
}

// expiry adds when the model will be unloaded, and reports whether the host says that here.
func (c *saguaroCapacity) expiry(state *domain.BackendState) bool {
	if len(c.UnloadsIn) == 0 {
		return false
	}
	var seconds *float64
	if json.Unmarshal(c.UnloadsIn, &seconds) != nil {
		return false
	}
	if seconds == nil {
		state.StaysLoaded = true
	} else {
		state.UnloadsAt = state.At.Add(reportedDuration(*seconds))
	}
	return true
}

// withAliases adds the other names of installed models to a list that has them only inside
// their model's entry, since a request may use any of them.
func withAliases(models []*domain.ModelInfo, installed []domain.InstalledModel) []*domain.ModelInfo {
	byName := make(map[string]*domain.ModelInfo, len(models))
	for _, model := range models {
		byName[strings.ToLower(model.Name)] = model
	}
	for i := range installed {
		model, ok := byName[strings.ToLower(installed[i].Name)]
		if !ok {
			continue
		}
		for _, alias := range installed[i].Aliases {
			if _, listed := byName[strings.ToLower(alias)]; listed {
				continue
			}
			named := *model
			named.Name = alias
			byName[strings.ToLower(alias)] = &named
			models = append(models, &named)
		}
	}
	return models
}
