package domain

// States of a request, as a Saguaro calls them.
const (
	HostQueued  = "queued" // nothing read yet
	HostReading = "reading"
	HostWriting = "writing"
	HostPaused  = "paused" // started, and waiting to go on
)

// HostRequest is what a Saguaro says about one request in GET /requests. Numbers that it
// leaves out are not known.
type HostRequest struct {
	ID         string         `json:"id"`
	Model      string         `json:"model"`
	State      string         `json:"state"`
	ReusedFrom string         `json:"reused_from"`
	Finish     string         `json:"finish"`
	Prompt     Maybe[int64]   `json:"prompt_tokens"`
	Reused     Maybe[int64]   `json:"reused"` // the part of the prompt that was not read again
	Output     Maybe[int64]   `json:"output_tokens"`
	TPS        Maybe[float64] `json:"tok_s"` // of the last seconds while live, then of the whole answer without its pauses
	PausedS    Maybe[float64] `json:"paused_s"`
	ReadS      Maybe[float64] `json:"read_s"`  // without the queue and the pauses, except those that PausedS does not count
	WriteS     Maybe[float64] `json:"write_s"` // as well
	// WaitS is the time in the host's queue, and FirstTokenS the time from its arrival there to
	// the first token.
	WaitS       Maybe[float64] `json:"wait_s"`
	FirstTokenS Maybe[float64] `json:"first_token_s"`
	// Others is how many requests ran beside it on average.
	Others Maybe[float64] `json:"others_running"`
	Rank   Maybe[int64]   `json:"rank"`
	Stream bool           `json:"stream"`
}

// maxUnexplained is how much of the time until the first token may be missing in the other
// times. They come from one clock and add up whatever the host's speed, so this only leaves room
// for rounding and for what lies between the steps.
const maxUnexplained = 5

// ReadingContradictsTime reports whether the numbers for reading cannot be right: all of the
// prompt was reused, and yet much of the time until the first token is not accounted for. Some
// versions of Saguaro report only the last step of a request that they answer in several.
func (r *HostRequest) ReadingContradictsTime() bool {
	return r.Prompt.Known && r.Reused.Known && r.Reused.Value >= r.Prompt.Value &&
		r.FirstTokenS.Value-r.WaitS.Value-r.ReadS.Value-max(0, r.PausedS.Value) > maxUnexplained
}

// HostRequests is one report of a host.
type HostRequests struct {
	Live  []HostRequest `json:"live"`
	Ended []HostRequest `json:"ended"`
}

// EndOf translates the reasons that the APIs and hosts give for the end of an answer. It
// returns EndUnknown for one that says nothing about it.
func EndOf(reason string) RequestEnd {
	switch reason {
	case "tool_calls", "function_call", "tool_use":
		return EndToolCall
	case "length", "max_tokens", "model_context_window_exceeded":
		return EndTokenLimit
	case "error":
		return EndError
	case "", "cancelled", "abort":
		return EndUnknown
	}
	return EndAnswer
}
