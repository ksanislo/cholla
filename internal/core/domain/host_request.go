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
	ReadS      Maybe[float64] `json:"read_s"`  // without the queue and the pauses
	WriteS     Maybe[float64] `json:"write_s"` // as well
	// Others is how many requests ran beside it on average.
	Others Maybe[float64] `json:"others_running"`
	Rank   Maybe[int64]   `json:"rank"`
	Stream bool           `json:"stream"`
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
