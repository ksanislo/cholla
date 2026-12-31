package handlers

import (
	"encoding/json"
	"hash"
	"math"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/version"
)

// ModelAbilities is what a host says about running a model, beyond its places. What it does
// not say is left out.
type ModelAbilities struct {
	Video *bool `json:"video,omitempty"`
	Tools *bool `json:"tools,omitempty"`
	// Error is why the host last failed to load the model.
	Error          *LoadErrorStatus `json:"error,omitempty"`
	Thinking       string           `json:"thinking,omitempty"`
	ThinkingLevels []string         `json:"thinking_levels,omitempty"`
	// ReadTPS and WriteTPS are tokens per second for one chat.
	ReadTPS  float64 `json:"read_tps,omitempty"`
	WriteTPS float64 `json:"write_tps,omitempty"`
}

// LoadErrorStatus is a load that failed.
type LoadErrorStatus struct {
	At      *time.Time `json:"at,omitempty"`
	Code    string     `json:"code,omitempty"`
	Message string     `json:"message,omitempty"`
}

// HostStatus is what a host says about itself.
type HostStatus struct {
	// Program is what runs there, and Version which one, where it says so.
	Program   string           `json:"program,omitempty"`
	Version   string           `json:"version,omitempty"`
	StartedAt *time.Time       `json:"started_at,omitempty"`
	Error     *LoadErrorStatus `json:"error,omitempty"`
	Load      *LoadStatus      `json:"load,omitempty"`
	Blocked   *BlockedStatus   `json:"blocked,omitempty"`
	Hardware  *domain.Hardware `json:"hardware,omitempty"`
	// PriorityRange is the range of ranks that also count for running answers there.
	PriorityRange []int `json:"priority_range,omitempty"`
	// VersionDiffers is set for a linked gateway whose version differs from this one's in
	// the first two numbers. It is only a hint for the operator, nothing is refused for it.
	VersionDiffers bool `json:"version_differs,omitempty"`
}

// LoadStatus is a load that is under way.
type LoadStatus struct {
	Since *time.Time `json:"since,omitempty"`
	Share *float64   `json:"share,omitempty"`
	ETAS  float64    `json:"eta_s,omitempty"`
}

// BlockedStatus is why a host cannot load anything.
type BlockedStatus struct {
	Since  *time.Time `json:"since,omitempty"`
	Reason string     `json:"reason,omitempty"`
}

func abilitiesOf(traits *domain.ModelTraits) ModelAbilities {
	return ModelAbilities{
		Video: traits.Video, Tools: traits.Tools, Error: loadErrorStatus(traits.Error),
		Thinking: traits.Thinking, ThinkingLevels: traits.ThinkingLevels,
		ReadTPS: oneDecimal(traits.ReadTPS), WriteTPS: oneDecimal(traits.WriteTPS),
	}
}

func oneDecimal(value float64) float64 { return math.Round(value*10) / 10 }

func loadErrorStatus(failed *domain.LoadError) *LoadErrorStatus {
	if failed == nil {
		return nil
	}
	return &LoadErrorStatus{At: timeOrNil(failed.At), Code: failed.Code, Message: failed.Message}
}

func timeOrNil(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// hostStatus returns nil when the host says nothing of the kind.
func hostStatus(endpoint *domain.Endpoint) *HostStatus {
	status := HostStatus{Version: endpoint.Availability.Version()}
	switch {
	case status.Version == "":
	case endpoint.Peer:
		status.Program, status.VersionDiffers = version.Name, version.Differs(status.Version, version.Version)
	default:
		status.Program = "Saguaro"
	}
	report := endpoint.Availability.Report()
	if report == nil {
		if status.Version == "" {
			return nil
		}
		return &status
	}
	status.StartedAt, status.Error = timeOrNil(report.StartedAt), loadErrorStatus(report.Error)
	status.Hardware, status.PriorityRange = report.Hardware, report.PriorityRange
	if load := report.Load; load != nil {
		status.Load = &LoadStatus{Since: timeOrNil(load.Since), ETAS: load.ETA.Seconds(), Share: load.Share}
	}
	if blocked := report.Blocked; blocked != nil {
		status.Blocked = &BlockedStatus{Since: timeOrNil(blocked.Since), Reason: blocked.Reason}
	}
	if status.Version == "" && status.StartedAt == nil && status.Error == nil && status.Load == nil && status.Blocked == nil && status.Hardware == nil && status.PriorityRange == nil {
		return nil
	}
	return &status
}

// hashReport adds what a page shows of a host's words to its ETag.
func hashReport(h hash.Hash, said any) {
	if text, err := json.Marshal(said); err == nil {
		hashEtagString(h, string(text))
	}
}

// hashHostStatus leaves out changes of memory that nobody would notice, and times that move
// with the clocks.
func hashHostStatus(h hash.Hash, status *HostStatus) {
	if status == nil {
		hashEtagString(h, "")
		return
	}
	coarse := *status
	coarse.StartedAt = nil
	if status.Hardware != nil {
		const step = 256 << 20
		hardware := domain.Hardware{RAMTotal: status.Hardware.RAMTotal, RAMAvailable: status.Hardware.RAMAvailable / step}
		for _, card := range status.Hardware.Cards {
			card.Used /= step
			if card.Other != nil {
				card.Other = new(*card.Other / step)
			}
			hardware.Cards = append(hardware.Cards, card)
		}
		coarse.Hardware = &hardware
	}
	hashReport(h, coarse)
}
