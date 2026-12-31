package domain

import "time"

// RequestRecord is a request that has ended: numbers and names, never any of its text.
//
// WaitS, ReadS, WriteS and PausedS add up to TotalS where all of them are known.
type RequestRecord struct {
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	ID      string    `json:"id"`
	// Model is the model that answered, and Task the task or alias that was asked for.
	Model  string     `json:"model,omitempty"`
	Host   string     `json:"host,omitempty"` // empty if no host ever got it
	Client string     `json:"client,omitempty"`
	Task   string     `json:"task,omitempty"`
	Chat   string     `json:"chat,omitempty"`
	End    RequestEnd `json:"end"`
	// CachedFrom says where the host had the cached part: card, ram or file.
	CachedFrom string `json:"cached_from,omitempty"`
	// WaitS is the time until a host began with the request.
	WaitS          Maybe[float64] `json:"wait_s,omitzero"`
	ReadS          Maybe[float64] `json:"read_s,omitzero"`
	WriteS         Maybe[float64] `json:"write_s,omitzero"`
	PausedS        Maybe[float64] `json:"paused_s,omitzero"`
	WriteTPS       Maybe[float64] `json:"write_tps,omitzero"`
	PromptTokens   Maybe[int64]   `json:"prompt_tokens,omitzero"`
	CachedTokens   Maybe[int64]   `json:"cached_tokens,omitzero"`
	OutputTokens   Maybe[int64]   `json:"output_tokens,omitzero"`
	ThinkingTokens Maybe[int64]   `json:"thinking_tokens,omitzero"`
	// OthersRunning is how many requests ran beside it on the host, on average.
	OthersRunning Maybe[float64] `json:"others_running,omitzero"`
	TotalS        float64        `json:"total_s"`
	Attempts      int            `json:"attempts"`
	// ReadMayWait is set when the host did not say how long it read. ReadS is then the time
	// from sending to the first token, in which the request may have waited there as well.
	ReadMayWait bool `json:"read_may_wait,omitempty"`
	// WriteMayPause is set when the host may have paused the answer and did not say so. WriteS
	// is then the time from the first token to the end, pauses included.
	WriteMayPause bool `json:"write_may_pause,omitempty"`
	Stream        bool `json:"stream"`
}

// UncachedTokens is the part of the prompt that the host had to read.
func (r *RequestRecord) UncachedTokens() Maybe[int64] {
	if !r.PromptTokens.Known || !r.CachedTokens.Known {
		return Maybe[int64]{}
	}
	return Known(max(0, r.PromptTokens.Value-r.CachedTokens.Value))
}

// RequestOutcome is what the client got.
type RequestOutcome struct {
	Status     int // of the answer, 0 if there was none
	Failed     bool
	ClientGone bool
	// Answering says that Status is the host's. RequestLog sets it.
	Answering bool
}

// End combines the outcome with what the answer said of its own end.
func (o RequestOutcome) End(answer RequestEnd) RequestEnd {
	switch {
	case o.ClientGone && o.Answering && o.Status >= 400:
		// It may leave as soon as it has the error, but an error that nobody sent is ours,
		// for a client that left while it waited.
		return EndError
	case o.ClientGone && answer == "":
		return EndClientGone
	case o.ClientGone && o.Status < 400:
		// It may leave as soon as it has seen the end.
		return answer
	case o.Failed || o.Status == 0 || o.Status >= 400:
		return EndError
	case answer == "":
		return EndUnknown
	}
	return answer
}
