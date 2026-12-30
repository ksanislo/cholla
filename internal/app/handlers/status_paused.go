package handlers

import (
	"context"
	"hash"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/pkg/format"
)

// PausedStatus is why an endpoint takes no new requests although it may be healthy.
type PausedStatus struct {
	// Paused is "held", or what the backend says it is doing, such as "loading".
	Paused string `json:"paused,omitempty"`
	// ComingModel is the model that the backend is loading meanwhile.
	ComingModel string       `json:"coming_model,omitempty"`
	Holds       []HoldStatus `json:"holds,omitempty"`
}

// HoldStatus describes one hold. It is there to find a forgotten one, so it shows the age.
type HoldStatus struct {
	Since *time.Time `json:"since,omitempty"`
	Age   string     `json:"age,omitempty"`
	Path  string     `json:"path,omitempty"`
	Note  string     `json:"note,omitempty"`
}

// pausedStatus leaves out the holds themselves for a client: their paths and text are the
// operator's own.
func pausedStatus(ctx context.Context, endpoint *domain.Endpoint) PausedStatus {
	status := PausedStatus{Paused: endpoint.Availability.Paused()}
	if domain.ClientFrom(ctx) != nil {
		return status
	}
	status.ComingModel = endpoint.Availability.Coming()
	for _, hold := range endpoint.Availability.Holds() {
		shown := HoldStatus{Path: hold.Path, Note: hold.Note}
		if !hold.Since.IsZero() {
			since := hold.Since
			shown.Since, shown.Age = &since, format.TimeAgo(since)
		}
		status.Holds = append(status.Holds, shown)
	}
	return status
}

// hashPausedStatus skips the age, which changes without anything having happened.
func hashPausedStatus(h hash.Hash, status *PausedStatus) {
	hashEtagString(h, status.Paused)
	hashEtagString(h, status.ComingModel)
	for i := range status.Holds {
		hold := &status.Holds[i]
		hashEtagString(h, hold.Path)
		hashEtagString(h, hold.Note)
		if hold.Since != nil {
			hashEtagInt64(h, hold.Since.UnixNano())
		}
	}
}
