package domain

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// Maybe is a number that may not be known, which is not the same as 0. In JSON an unknown
// one is left out, given the option omitzero.
type Maybe[T int64 | float64] struct {
	Value T
	Known bool
}

// Known wraps a number that is known.
func Known[T int64 | float64](value T) Maybe[T] { return Maybe[T]{Value: value, Known: true} }

// IsZero reports whether the number is unknown.
func (m Maybe[T]) IsZero() bool { return !m.Known }

// MarshalJSON writes the plain number, or null.
func (m Maybe[T]) MarshalJSON() ([]byte, error) {
	if !m.Known {
		return []byte("null"), nil
	}
	return json.Marshal(m.Value)
}

// UnmarshalJSON reads a plain number. Anything else is unknown, so that one odd field does
// not cost the rest of a report.
func (m *Maybe[T]) UnmarshalJSON(data []byte) error {
	var value *T
	if json.Unmarshal(data, &value) == nil && value != nil {
		*m = Known(*value)
	}
	return nil
}

// RequestEnd says how a request ended.
type RequestEnd string

const (
	EndAnswer     RequestEnd = "answer"
	EndToolCall   RequestEnd = "tool_call"
	EndTokenLimit RequestEnd = "token_limit"
	EndError      RequestEnd = "error"
	EndClientGone RequestEnd = "client_gone"
	// EndUnknown is for an answer that arrived but does not say why it stopped.
	EndUnknown RequestEnd = "unknown"
	// EndRefused is for a request that Olla turned away. The log of requests has none of those.
	EndRefused RequestEnd = "refused"
)

// Completed reports whether the model came to an end of its own, so that the request's
// times and tokens say something about it.
func (e RequestEnd) Completed() bool {
	return e == EndAnswer || e == EndToolCall || e == EndTokenLimit
}

// AnswerFacts is what an answer says about itself.
type AnswerFacts struct {
	End RequestEnd // empty until the answer says it
	// Prompt includes Cached, and Output includes Thinking.
	Prompt   Maybe[int64]
	Cached   Maybe[int64]
	Output   Maybe[int64]
	Thinking Maybe[int64]
	// ReadS and WriteS are the backend's own measurements.
	ReadS  Maybe[float64]
	WriteS Maybe[float64]
}

// RequestAbout is what is known of a request before it is sent anywhere.
type RequestAbout struct {
	Started time.Time
	ID      string
	Client  string
	Task    string // the task or alias that was asked for, if any
	Model   string // the model that was asked for
	// Rank is what a host is told that does not limit it, if the request has one.
	Rank Maybe[int64]
}

// RequestProgress follows one request through all its attempts. A nil one ignores every
// call, so that requests which are not followed need no special case.
type RequestProgress struct {
	sent       time.Time // the last attempt
	firstToken time.Time
	rank       *SentRank
	waitFor    *WaitFor
	host       string
	behind     string // the machine that answered behind a peer, empty until its answer says so
	model      string
	hostID     string
	// answerError is what the answer said went wrong. It is kept out of the snapshot, since a
	// record of requests is never any text of one.
	answerError string
	about       RequestAbout
	answer      AnswerFacts
	attempts    int
	hostStatus  int
	mu          sync.Mutex
	faultless   bool // the answer says the host is not at fault for this request
	stream      bool
	mayPause    bool
	wentAhead   bool
	inLine      bool // in a peer's queue, as far as is known here
}

// RequestSnapshot is a RequestProgress at one moment.
type RequestSnapshot struct {
	Sent       time.Time // zero while the request waits for a place
	FirstToken time.Time // zero until then, and for an answer in one piece
	RequestAbout
	Host string
	// Behind names the machine that answered, when the request went to a peer that says which
	// of its hosts it was. Empty while that is not known, and then Host stands for it.
	Behind string
	// HostID names the last attempt to the host; empty for hosts that do not use it.
	HostID string
	// Rank is what the host was told, or nil if nothing.
	Rank *SentRank
	// WaitFor is set while that is what keeps the request waiting.
	WaitFor  *WaitFor
	Answer   AnswerFacts
	Attempts int
	// HostStatus is what the host answered with, 0 before that.
	HostStatus int
	Stream     bool
	// InLine is set while the request waits at the peer it was sent to.
	InLine bool
	// MayPause is set when the host may let the answer wait for a more important request.
	MayPause bool
	// WentAhead is set once the request was sent to a full host, ahead of others.
	WentAhead bool
}

// NewRequestProgress begins to follow a request.
func NewRequestProgress(about RequestAbout) *RequestProgress {
	return &RequestProgress{about: about, model: about.Model}
}

type requestProgressKey struct{}

// WithRequestProgress carries progress to where the request is sent and answered.
func WithRequestProgress(ctx context.Context, progress *RequestProgress) context.Context {
	return context.WithValue(ctx, requestProgressKey{}, progress)
}

// RequestProgressFrom returns the request's progress, or nil.
func RequestProgressFrom(ctx context.Context) *RequestProgress {
	progress, _ := ctx.Value(requestProgressKey{}).(*RequestProgress)
	return progress
}

// Attempt notes that the request is now sent to endpoint, as model there. The record keeps the
// spelling endpoint has for that model, not the name a client asked for. What an earlier
// attempt found is dropped.
func (p *RequestProgress) Attempt(endpoint *Endpoint, model string) {
	if p == nil {
		return
	}
	var hostID string
	if endpoint.IsSaguaro() {
		hostID = attemptID(p.about.ID)
	}
	// What a peer sends the request to is not known here.
	mayPause := endpoint.Peer || endpoint.Availability.RanksRunning()
	name := endpoint.Availability.ModelNames().Of(model)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts++
	p.waitFor = nil
	p.mayPause, p.inLine = mayPause, false
	p.sent, p.firstToken = time.Now(), time.Time{}
	p.host, p.model, p.hostID = endpoint.Name, name, hostID
	// Which machine answered is what the last attempt's answer said, not the next one's.
	p.behind = ""
	p.answer, p.stream, p.hostStatus = AnswerFacts{}, false, 0
	p.rank = nil
}

// WaitFor is why a request waits although a host has nothing to do: what that has loaded cannot
// answer the request, and other chats have used it lately and may go on.
type WaitFor struct {
	Until time.Time `json:"until"` // unless one of them goes on
	Host  string    `json:"host"`
	Model string    `json:"model"`
}

// WaitFor notes what the request waits for, nil if it is nothing special.
func (p *RequestProgress) WaitFor(what *WaitFor) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waitFor = what
}

// SendsRank notes which rank the current attempt tells its host.
func (p *RequestProgress) SendsRank(rank *SentRank) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rank = rank
}

// GoAhead notes that the request goes to a full host, where another one makes way for it.
func (p *RequestProgress) GoAhead() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wentAhead = true
}

const (
	maxAttemptPrefix = 40
	attemptIDRandom  = 16
)

// attemptID makes the name under which a host reports one attempt. The request's own ID may
// come from the client, so it is only the readable part, and the rest cannot be guessed:
// otherwise a client could have another's request reported as its own.
func attemptID(requestID string) string {
	readable := strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			return c
		}
		return -1
	}, requestID)
	return readable[:min(len(readable), maxAttemptPrefix)] + "." + attemptMark + rand.Text()[:attemptIDRandom]
}

// attemptMark is in the name of every attempt that this process makes.
var attemptMark = rand.Text()[:6]

// IsOwnAttempt reports whether a host's name for a request is one that this process has given it,
// also if the request has gone elsewhere since.
func IsOwnAttempt(id string) bool {
	_, after, ok := strings.Cut(id, ".")
	return ok && len(after) == len(attemptMark)+attemptIDRandom && strings.HasPrefix(after, attemptMark)
}

// HostID returns the name of the current attempt, or nothing if the host does not use it.
func (p *RequestProgress) HostID() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hostID
}

// Answering notes that the host's answer has begun, as a stream or in one piece.
func (p *RequestProgress) Answering(status int, stream bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stream, p.hostStatus, p.inLine = stream, status, false
}

// JoinLine notes that the current attempt first waits at a peer.
func (p *RequestProgress) JoinLine() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inLine = true
}

// LeaveLine notes that the wait at the peer must be over, although no answer has come.
func (p *RequestProgress) LeaveLine() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inLine = false
}

// NoteQueued notes how long the request waited for a place at the peer it was sent to. It
// counts as sent after that.
func (p *RequestProgress) NoteQueued(waited time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = p.sent.Add(waited)
}

// TakeBack undoes Attempt after a wait at a peer that did not lead to a place.
func (p *RequestProgress) TakeBack() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts--
	p.sent, p.host, p.behind, p.inLine = time.Time{}, "", "", false
}

// NoteFirstToken records when the first token of a stream came. Only the first call counts.
func (p *RequestProgress) NoteFirstToken(at time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.firstToken.IsZero() {
		p.firstToken = at
	}
}

// NoteAnswerError remembers what the answer said went wrong, the first time it says so. It is
// for the log of a host that fails several chats, which needs the text to name the fault.
func (p *RequestProgress) NoteAnswerError(text string) {
	if p == nil || text == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.answerError == "" {
		p.answerError = text
	}
}

// AnswerError is what the answer said went wrong, or "" while it has said nothing.
func (p *RequestProgress) AnswerError() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answerError
}

// NoteFaultless records that the answer says the host is not at fault for this request: its
// engine crashed on it, or its own time for the request has run out. Another host would only
// see the same, so the chat that sent it stays where it is.
func (p *RequestProgress) NoteFaultless() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.faultless = true
}

// Faultless reports whether the last answer said the host is not at fault.
func (p *RequestProgress) Faultless() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.faultless
}

// SaidAny reports whether any of the answer's own text was seen, which is when the first token
// of a stream arrived. An answer that has said that much is half delivered, so what happens to
// it after is not the host's failure of the request.
func (p *RequestProgress) SaidAny() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.firstToken.IsZero()
}

// EndedInError reports whether the answer said it had failed, as an error event of a stream
// does, instead of ending with an answer.
func (p *RequestProgress) EndedInError() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answer.End == EndError
}

// NoteAnswer replaces what the answer has said about itself so far.
func (p *RequestProgress) NoteAnswer(answer AnswerFacts) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = answer
}

// Answer returns what the answer has said about itself so far.
func (p *RequestProgress) Answer() AnswerFacts {
	if p == nil {
		return AnswerFacts{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answer
}

// NotePeerAnswer notes what a peer's answer says about the machine that answered there and
// the model that answered. Both are names from another gateway, so the caller has checked
// them first; an empty one leaves what is known as it is.
func (p *RequestProgress) NotePeerAnswer(host, model string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if host != "" {
		p.behind = host
	}
	if model != "" {
		p.model = model
	}
}

// Snapshot returns the current state.
func (p *RequestProgress) Snapshot() RequestSnapshot {
	if p == nil {
		return RequestSnapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	about := p.about
	about.Model = p.model
	return RequestSnapshot{
		RequestAbout: about, Sent: p.sent, FirstToken: p.firstToken, Host: p.host, Behind: p.behind, HostID: p.hostID, Rank: p.rank,
		Answer: p.answer, Attempts: p.attempts, Stream: p.stream, HostStatus: p.hostStatus, MayPause: p.mayPause, InLine: p.inLine,
		WentAhead: p.wentAhead, WaitFor: p.waitFor,
	}
}
