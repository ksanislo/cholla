package core

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	// maxAnswerLine and maxAnswerBody bound what is held of an answer to read its numbers.
	// Those of a larger one stay unknown.
	maxAnswerLine = 1 << 20
	maxAnswerBody = 8 << 20

	// maxPeerAnswerName bounds the names that another gateway's answer gives about the
	// machine that answered and the model that answered there. It is meant to be read with
	// the bounds the peer's own report keeps to: cleanNote in discovery cuts a host name at
	// 120 runes and domain.MaxFleetHosts keeps at most 64 hosts, so a name past those can
	// never match the report, and the machine stays unknown however it is spelled here.
	maxPeerAnswerName = 128

	// maxAnswerError is how much of what an answer says went wrong is kept, in bytes. Only the
	// log of a host that fails several chats reads it, and it cuts to 200 characters.
	maxAnswerError = 512
)

// answerReader reads the numbers that an answer carries about itself while it passes
// through. It changes nothing, and keeps none of the text.
//
// A part is looked at when the next one is asked for, by which time the client has it, so
// that the first token is not held up.
type answerReader struct {
	io.ReadCloser
	progress *domain.RequestProgress
	at       time.Time // when the part in held came
	held     []byte    // not looked at yet: the last part, after an unfinished line
	facts    answerFacts
	stream   bool
	skipping bool // in the middle of a line that is too long
	lost     bool // the answer is larger than maxAnswerBody
}

// WatchAnswer notes in the request's progress what the answer in resp says about itself, and
// what a peer says about the machine that answered. It does nothing for a request that is not
// followed.
func WatchAnswer(ctx context.Context, resp *http.Response, endpoint *domain.Endpoint) {
	progress := domain.RequestProgressFrom(ctx)
	if progress == nil {
		return
	}
	kind := strings.ToLower(resp.Header.Get(constants.HeaderContentType))
	stream := strings.HasPrefix(kind, constants.ContentTypeEventStream) || strings.HasPrefix(kind, constants.ContentTypeNDJSON)
	progress.Answering(resp.StatusCode, stream)
	notePeerAnswer(progress, endpoint, resp)
	encoding := resp.Header.Get(constants.HeaderContentEncoding)
	if !stream && !strings.Contains(kind, "json") || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return
	}
	resp.Body = &answerReader{ReadCloser: resp.Body, progress: progress, stream: stream}
}

// notePeerAnswer keeps what the answer of a linked gateway says about the machine that
// answered and the model that answered there. Our own client gets the gateway's name in those
// headers, so only the record of the request keeps the machine.
func notePeerAnswer(progress *domain.RequestProgress, endpoint *domain.Endpoint, resp *http.Response) {
	if endpoint == nil || !endpoint.Peer {
		return
	}
	host := resp.Header.Get(constants.HeaderXOllaEndpoint)
	if !peerNameText(host) || !endpoint.Availability.KnowsPeerHost(host) {
		// The gateway does not say which machine answered, or does not let us see it.
		host = ""
	}
	// The model is the one that answered, and an answer that failed had none, so its name
	// is not taken: the record keeps the model that was asked for. The record takes the
	// name as the gateway spells it, when it lists a name for it.
	var model string
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if said := resp.Header.Get(constants.HeaderXOllaModel); peerNameText(said) {
			model = endpoint.Availability.PeerNames(host).Of(said)
		}
	}
	if host != "" || model != "" {
		progress.NotePeerAnswer(host, model)
	}
}

// peerNameText reports whether text from another gateway may stand as a name in a record: it
// is bounded, and control characters are refused rather than cleaned, since a name that needs
// cleaning was not meant to be shown.
func peerNameText(text string) bool {
	if text == "" || len(text) > maxPeerAnswerName {
		return false
	}
	return !strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) })
}

func (a *answerReader) Read(p []byte) (int, error) {
	if a.stream {
		a.readLines()
	}
	n, err := a.ReadCloser.Read(p)
	if n > 0 {
		a.at = time.Now()
		if a.stream || len(a.held)+n <= maxAnswerBody {
			a.held = append(a.held, p[:n]...)
		} else {
			a.held, a.lost = nil, true
		}
	}
	if err != nil {
		a.finish()
	}
	return n, err
}

// finish looks at what is left. There may be no newline after the last line.
func (a *answerReader) finish() {
	if a.stream {
		a.readLines()
		if !a.skipping {
			a.readLine(a.held)
		}
	} else if !a.lost && util.ValidJSON(a.held) {
		a.readObject(a.held)
	}
	a.held = nil
}

func (a *answerReader) readLines() {
	rest := a.held
	for {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		if !found {
			break
		}
		if !a.skipping {
			a.readLine(line)
		}
		a.skipping, rest = false, after
	}
	if len(rest) > maxAnswerLine {
		a.skipping, rest = true, nil
	}
	if a.skipping {
		rest = nil
	}
	a.held = append(a.held[:0], rest...)
}

func (a *answerReader) readLine(line []byte) {
	line = bytes.TrimSpace(line)
	line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(line) > 0 && line[0] == '{' && util.ValidJSON(line) {
		a.readObject(line)
	}
}

func (a *answerReader) readObject(object []byte) {
	wrote, news := a.facts.read(gjson.ParseBytes(object))
	if wrote && a.stream {
		a.progress.NoteFirstToken(a.at)
	}
	if text := a.facts.ErrText(); text != "" {
		a.progress.NoteAnswerError(text)
	}
	if news {
		a.progress.NoteAnswer(a.facts.summary())
	}
}

// answerFacts collects the numbers of an answer in any of the APIs, which come in several
// events of a stream.
type answerFacts struct {
	domain.AnswerFacts
	// Anthropic counts the cached part of a prompt apart, in two fields.
	input, cacheRead, cacheWrite domain.Maybe[int64]
	calledTool                   bool
	// errText is what the answer said went wrong, cut short. It stays out of the facts, which
	// go into the record of the request, and is only for the log of a failing host.
	errText string
}

// ErrText is the text of the error the answer carries, or "" while it carries none.
func (f *answerFacts) ErrText() string { return f.errText }

// noteError remembers what an event says went wrong, the first time.
func (f *answerFacts) noteError(event gjson.Result) {
	if f.errText != "" {
		return
	}
	for _, field := range []string{"error.message", "message", "error"} {
		if text := event.Get(field); text.Type == gjson.String && text.Str != "" {
			f.errText = cutRunes(text.Str, maxAnswerError)
			return
		}
	}
}

// cutRunes cuts text to at most limit runes, without splitting one.
func cutRunes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

// summary returns the facts with those added that follow from several events.
func (f *answerFacts) summary() domain.AnswerFacts {
	facts := f.AnswerFacts
	if f.input.Known {
		facts.Prompt = domain.Known(f.input.Value + f.cacheRead.Value + f.cacheWrite.Value)
		facts.Cached = f.cacheRead
	}
	if facts.Prompt.Value <= 0 {
		// A placeholder: there is no request without a prompt.
		facts.Prompt = domain.Maybe[int64]{}
		facts.Cached = domain.Maybe[int64]{}
	}
	if facts.End == domain.EndAnswer && f.calledTool {
		// Some backends call it a normal stop.
		facts.End = domain.EndToolCall
	}
	return facts
}

// read takes in one event, or a whole answer. wrote is true if it has any of the model's
// output, and news if it may have changed the facts.
func (f *answerFacts) read(event gjson.Result) (wrote, news bool) {
	kind := event.Get("type").String()
	if failed := event.Get("error"); kind == "error" || kind == "response.failed" || (failed.Exists() && failed.Type != gjson.Null) {
		f.End = domain.EndError
		f.noteError(event)
		return false, true
	}
	wrote = f.readOutput(event, kind)

	before := *f
	f.readUsage(event, kind)
	f.readTimings(event)
	f.readEnd(event)
	return wrote, *f != before
}

// readOutput reports whether the event has output, and notes tool calls.
func (f *answerFacts) readOutput(event gjson.Result, kind string) (wrote bool) {
	has := func(in gjson.Result, names ...string) bool {
		for _, name := range names {
			// A list is the content in parts, of which there may be none yet.
			if value := in.Get(name); (value.Type == gjson.String && value.Str != "") || value.Get("#").Int() > 0 {
				return true
			}
		}
		return false
	}
	tool := func(in gjson.Result, name string) bool {
		if calls := in.Get(name); calls.IsObject() || calls.Get("#").Int() > 0 {
			f.calledTool = true
			return true
		}
		return false
	}
	switch {
	case kind == "content_block_start":
		if event.Get("content_block.type").String() == "tool_use" {
			f.calledTool, wrote = true, true
		}
	case kind == "content_block_delta":
		wrote = has(event, "delta.text", "delta.thinking", "delta.partial_json")
	case strings.HasPrefix(kind, "response.") && strings.HasSuffix(kind, ".delta"):
		wrote = has(event, "delta")
	}
	event.Get("choices").ForEach(func(_, choice gjson.Result) bool {
		part := choice.Get("delta")
		if !part.Exists() {
			part = choice.Get("message")
		}
		wrote = has(part, "content", "reasoning_content", "reasoning", "thinking") || has(choice, "text") || wrote
		wrote = tool(part, "tool_calls") || tool(part, "function_call") || wrote
		return true
	})
	// Ollama
	wrote = has(event, "message.content", "message.thinking", "thinking") || wrote
	if event.Get("response").Type == gjson.String {
		wrote = has(event, "response") || wrote
	}
	return tool(event.Get("message"), "tool_calls") || wrote
}

func (f *answerFacts) readUsage(event gjson.Result, kind string) {
	set := func(to *domain.Maybe[int64], from gjson.Result, names ...string) {
		for _, name := range names {
			if value := from.Get(name); value.Type == gjson.Number && value.Int() >= 0 {
				*to = domain.Known(value.Int())
				return
			}
		}
	}
	usage := event.Get("usage")
	switch {
	case kind == "message_start":
		usage = event.Get("message.usage")
	case !usage.IsObject():
		usage = event.Get("response.usage")
	}
	if usage.Get("input_tokens_details").Exists() || strings.HasPrefix(kind, "response.") || event.Get("object").String() == "response" {
		// The Responses API uses Anthropic's names, but counts like OpenAI.
		set(&f.Prompt, usage, "input_tokens")
		set(&f.Cached, usage, "input_tokens_details.cached_tokens")
	} else {
		set(&f.input, usage, "input_tokens")
		set(&f.cacheRead, usage, "cache_read_input_tokens")
		set(&f.cacheWrite, usage, "cache_creation_input_tokens")
	}
	set(&f.Prompt, usage, "prompt_tokens")
	set(&f.Cached, usage, "prompt_tokens_details.cached_tokens")
	if kind != "message_start" { // which has a placeholder
		set(&f.Output, usage, "completion_tokens", "output_tokens")
	}
	set(&f.Thinking, usage, "completion_tokens_details.reasoning_tokens", "output_tokens_details.reasoning_tokens", "output_tokens_details.thinking_tokens")

	// Ollama
	set(&f.Prompt, event, "prompt_eval_count")
	set(&f.Output, event, "eval_count")
}

// readTimings reads the backend's own times: llama.cpp's timings, or those of Ollama.
func (f *answerFacts) readTimings(event gjson.Result) {
	set := func(to *domain.Maybe[float64], from gjson.Result, perSecond float64) {
		if from.Type == gjson.Number && from.Float() >= 0 {
			*to = domain.Known(from.Float() / perSecond)
		}
	}
	const millis, nanos = 1e3, 1e9
	set(&f.ReadS, event.Get("prompt_eval_duration"), nanos)
	set(&f.WriteS, event.Get("eval_duration"), nanos)

	timings := event.Get("timings")
	if !timings.IsObject() {
		return
	}
	set(&f.ReadS, timings.Get("prompt_ms"), millis)
	set(&f.WriteS, timings.Get("predicted_ms"), millis)
	if written := timings.Get("predicted_n"); written.Exists() && !f.Output.Known {
		f.Output = domain.Known(written.Int())
	}
	// Without cache_n, prompt_n may or may not be all of the prompt.
	if cached, read := timings.Get("cache_n"), timings.Get("prompt_n"); cached.Exists() && read.Exists() {
		if !f.Cached.Known {
			f.Cached = domain.Known(cached.Int())
		}
		if !f.Prompt.Known {
			f.Prompt = domain.Known(cached.Int() + read.Int())
		}
	}
}

func (f *answerFacts) readEnd(event gjson.Result) {
	if f.End == domain.EndError {
		return
	}
	for _, reason := range []string{
		event.Get("choices.#.finish_reason|0").String(), event.Get("delta.stop_reason").String(), event.Get("stop_reason").String(),
		event.Get("done_reason").String(),
	} {
		if reason != "" {
			f.End = domain.EndOf(reason)
			return
		}
	}
	// The Responses API
	answer := event
	if nested := event.Get("response"); nested.IsObject() {
		answer = nested
	}
	if answer.Get("object").String() != "response" {
		return
	}
	switch answer.Get("status").String() {
	case "completed":
		f.End = domain.EndAnswer
		if answer.Get(`output.#(type=="function_call")`).Exists() {
			f.End = domain.EndToolCall
		}
	case "incomplete":
		f.End = domain.EndUnknown
		if answer.Get("incomplete_details.reason").String() == "max_output_tokens" {
			f.End = domain.EndTokenLimit
		}
	case "failed":
		f.End = domain.EndError
	}
}
