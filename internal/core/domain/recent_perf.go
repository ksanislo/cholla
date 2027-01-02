package domain

import "time"

// RecentPerf is what one endpoint did over the last few minutes, for the overview. A rate
// that nothing was measured for is absent, because 0 would say "not measured" is a speed of
// zero, which it is not.
type RecentPerf struct {
	// WindowS is the seconds the rates cover: the whole window, or the time since the start
	// where that is less.
	WindowS int `json:"window_s"`
	// Turns is how many requests ended with an answer in the window, of every client.
	Turns int `json:"turns"`
	// TurnsPerMin is Turns over the minutes of the window.
	TurnsPerMin float64 `json:"turns_per_min"`
	// ReadTPS is the uncached prompt tokens per second of the time spent reading them over
	// the window, summed rather than averaged over requests.
	ReadTPS *float64 `json:"read_tps,omitempty"`
	// WriteTPS is the same for what one answer wrote.
	WriteTPS *float64 `json:"write_tps,omitempty"`
	// TotalWriteTPS is what the endpoint wrote in all per second over the window, running
	// answers included, so it says more than WriteTPS where several ran at once.
	TotalWriteTPS *float64 `json:"total_write_tps,omitempty"`
	// Last is the last known read and write speed, howsoever old, for a window with nothing
	// in it.
	Last *RecentLast `json:"last,omitempty"`
}

// RecentLast is the last speed that was measured for an endpoint, and when.
type RecentLast struct {
	ReadTPS  Maybe[float64] `json:"read_tps,omitzero"`
	WriteTPS Maybe[float64] `json:"write_tps,omitzero"`
	At       time.Time      `json:"at"`
}
