package handlers

import (
	"context"
	"hash"
	"strconv"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/pkg/format"
)

// PausedStatus is why an endpoint takes no new requests although it may be healthy.
type PausedStatus struct {
	// Host is what the backend says about itself and its machine.
	Host *HostStatus `json:"host,omitempty"`
	// Paused is "held", or what the backend says it is doing, such as "loading".
	Paused string `json:"paused,omitempty"`
	// ComingModel is the model that the backend is loading meanwhile.
	ComingModel string       `json:"coming_model,omitempty"`
	Holds       []HoldStatus `json:"holds,omitempty"`
	// InstalledModels are those that the backend could load. The loaded ones are not in here.
	InstalledModels []InstalledModelStatus `json:"installed_models,omitempty"`
}

// InstalledModelStatus is a model that a request may make the endpoint load. What the
// backend does not say is left out.
type InstalledModelStatus struct {
	Images *bool  `json:"images,omitempty"`
	Model  string `json:"model"`
	Quant  string `json:"quant,omitempty"`
	ModelAbilities
	Context int64   `json:"context,omitempty"`
	Slots   int64   `json:"slots,omitempty"`
	LoadS   float64 `json:"load_s,omitempty"`
	// LoadFailed is set for a while after a failed load, during which it is not tried again.
	LoadFailed bool `json:"load_failed,omitempty"`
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
	status.ComingModel, status.Host = endpoint.Availability.Coming(), hostStatus(endpoint)
	for _, model := range endpoint.Availability.NotLoaded() {
		status.InstalledModels = append(status.InstalledModels, InstalledModelStatus{
			ModelAbilities: abilitiesOf(&model.ModelTraits),
			Model:          model.Name, Images: model.Images, Quant: model.Quant, Context: model.Context, Slots: model.Slots,
			LoadS: model.LoadTime.Seconds(), LoadFailed: model.LoadFailed,
		})
	}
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
	hashHostStatus(h, status.Host)
	for i := range status.InstalledModels {
		model := &status.InstalledModels[i]
		hashReport(h, model.ModelAbilities)
		hashEtagString(h, model.Model)
		hashEtagString(h, model.Quant)
		hashEtagInt64(h, model.Context)
		hashEtagInt64(h, model.Slots)
		hashEtagString(h, strconv.FormatBool(model.LoadFailed)+strconv.FormatBool(model.Images == nil || *model.Images))
	}
	for i := range status.Holds {
		hold := &status.Holds[i]
		hashEtagString(h, hold.Path)
		hashEtagString(h, hold.Note)
		if hold.Since != nil {
			hashEtagInt64(h, hold.Since.UnixNano())
		}
	}
}
