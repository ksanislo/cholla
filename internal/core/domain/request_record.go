package domain

import "time"

// RequestRecord is a request that was sent to a host and has ended: numbers and names, never any of its text.
//
// WaitS, ReadS, WriteS and PausedS add up to TotalS where all of them are known.
type RequestRecord struct {
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	ID      string    `json:"id"`
	// Model is the model that answered, and Task the task or alias that was asked for.
	Model string `json:"model,omitempty"`
	Host  string `json:"host,omitempty"`
	// Behind names the machine that answered, when the request went to a linked gateway
	// that says which of its hosts it was. Host then keeps the name of the gateway.
	Behind string     `json:"behind,omitempty"`
	Client string     `json:"client,omitempty"`
	Task   string     `json:"task,omitempty"`
	Chat   string     `json:"chat,omitempty"`
	End    RequestEnd `json:"end"`
	// Refusal says in one word why Olla turned the request away, after a host had declined it.
	Refusal string `json:"refusal,omitempty"`
	// CachedFrom says where the host had the cached part: card, ram or file.
	CachedFrom string `json:"cached_from,omitempty"`
	// WaitS is the time until a host began with the request.
	WaitS Maybe[float64] `json:"wait_s,omitzero"`
	// LineS is the part of WaitS before the request was sent to the host that got it last:
	// waiting for a place here or at a peer, and what earlier attempts took.
	LineS          Maybe[float64] `json:"line_s,omitzero"`
	ReadS          Maybe[float64] `json:"read_s,omitzero"`
	WriteS         Maybe[float64] `json:"write_s,omitzero"`
	PausedS        Maybe[float64] `json:"paused_s,omitzero"`
	WriteTPS       Maybe[float64] `json:"write_tps,omitzero"`
	PromptTokens   Maybe[int64]   `json:"prompt_tokens,omitzero"`
	CachedTokens   Maybe[int64]   `json:"cached_tokens,omitzero"`
	OutputTokens   Maybe[int64]   `json:"output_tokens,omitzero"`
	ThinkingTokens Maybe[int64]   `json:"thinking_tokens,omitzero"`
	Rank           Maybe[int64]   `json:"rank,omitzero"`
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
	// WentAhead is set if it was sent to a full host, where another one made way for it.
	WentAhead bool `json:"went_ahead,omitempty"`
	Stream    bool `json:"stream"`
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
	// Refused says in one word why Olla turned the request away, if it did.
	Refused string
	Status  int // of the answer, 0 if there was none
	// HostStatus is what the host answered with, 0 if it did not. RequestLog sets it.
	HostStatus int
	Failed     bool
	ClientGone bool
	// ViaOlla is set for a request from another Olla. That one counts it if no host here gets
	// it, and may try it here again.
	ViaOlla bool
}

// End combines the outcome with what the answer said of its own end.
func (o RequestOutcome) End(answer RequestEnd) RequestEnd {
	switch {
	case o.ClientGone && o.HostStatus >= 400:
		// It may leave as soon as it has the error. Status does not count: with the client
		// gone that may be an error of ours, which nobody reads.
		return EndError
	case o.ClientGone && answer == "":
		return EndClientGone
	case o.ClientGone:
		// It may leave as soon as it has seen the end.
		return answer
	case o.Failed || o.Status == 0 || o.Status >= 400:
		return EndError
	case answer == "":
		return EndUnknown
	}
	return answer
}
