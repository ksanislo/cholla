package domain

import "time"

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
	Hardware  *Hardware        `json:"hardware,omitempty"`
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

// LoadedModelStatus is a model that an endpoint has in memory.
type LoadedModelStatus struct {
	LoadedSince *time.Time `json:"loaded_since,omitempty"`
	// LastNeeded is when a request last needed this tier. One that a lower tier would have
	// served as well does not count.
	LastNeeded *time.Time `json:"last_needed,omitempty"`
	// GoesBackAt is when the default model, GoesBackTo, takes its place if nothing needs it by then.
	GoesBackAt   *time.Time `json:"goes_back_at,omitempty"`
	GoesBackTo   string     `json:"goes_back_to,omitempty"`
	Model        string     `json:"model"`
	Tier         string     `json:"tier,omitempty"`
	Quant        string     `json:"quant,omitempty"`
	InUse        bool       `json:"in_use"`
	Downgradable bool       `json:"downgradable"`
}
