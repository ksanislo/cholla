package handlers

import (
	"encoding/json"
	"hash"
	"math"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/version"
)

func abilitiesOf(traits *domain.ModelTraits) domain.ModelAbilities {
	return domain.ModelAbilities{
		Video: traits.Video, Tools: traits.Tools, Error: loadErrorStatus(traits.Error),
		Thinking: traits.Thinking, ThinkingLevels: traits.ThinkingLevels,
		ReadTPS: oneDecimal(traits.ReadTPS), WriteTPS: oneDecimal(traits.WriteTPS),
	}
}

func oneDecimal(value float64) float64 { return math.Round(value*10) / 10 }

func loadErrorStatus(failed *domain.LoadError) *domain.LoadErrorStatus {
	if failed == nil {
		return nil
	}
	return &domain.LoadErrorStatus{At: timeOrNil(failed.At), Code: failed.Code, Message: failed.Message}
}

func timeOrNil(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// hostStatus returns nil when the host says nothing of the kind.
func hostStatus(endpoint *domain.Endpoint) *domain.HostStatus {
	status := domain.HostStatus{Version: endpoint.Availability.Version()}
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
		status.Load = &domain.LoadStatus{Since: timeOrNil(load.Since), ETAS: load.ETA.Seconds(), Share: load.Share}
	}
	if blocked := report.Blocked; blocked != nil {
		status.Blocked = &domain.BlockedStatus{Since: timeOrNil(blocked.Since), Reason: blocked.Reason}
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

// hashHostStatus skips what coarseHostStatus leaves out.
func hashHostStatus(h hash.Hash, status *domain.HostStatus) {
	if status == nil {
		hashEtagString(h, "")
		return
	}
	hashReport(h, coarseHostStatus(status))
}

// coarseHostStatus leaves out changes of memory that nobody would notice, and times that move
// with the clocks. status must not be nil.
func coarseHostStatus(status *domain.HostStatus) domain.HostStatus {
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
	return coarse
}
