package core

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	fieldTemplateArgs = "chat_template_kwargs"
	fieldThinking     = "thinking"
)

// anthropicFields are the fields of a task that go into a request to the Anthropic API.
// Servers may refuse others there. The template arguments are not part of that API, but
// local servers read them on both.
var anthropicFields = map[string]bool{
	"temperature": true, "top_p": true, "top_k": true, "max_tokens": true, "metadata": true,
	"stop_sequences": true, fieldThinking: true, "output_config": true, fieldTemplateArgs: true,
}

// anthropicOnly are those that mean nothing in OpenAI's chat API.
var anthropicOnly = map[string]bool{"stop_sequences": true, fieldThinking: true, "output_config": true}

// sameField pairs two names of OpenAI's for one thing, of which a request may have only one.
var sameField = map[string]string{"max_tokens": "max_completion_tokens", "max_completion_tokens": "max_tokens"}

// addRequestFields puts a task's fields into body, for a request to path that model will
// answer. It leaves everything else as it is, byte for byte, and returns body itself when
// there is nothing to add or path is not a chat.
func addRequestFields(body []byte, path, model string, fields *domain.RequestFields) []byte {
	path = strings.TrimSuffix(path, "/")
	anthropic := strings.HasSuffix(path, "/v1/messages")
	if !anthropic && !strings.HasSuffix(path, "/chat/completions") {
		return body
	}
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) || !util.ValidJSON(body) {
		return body
	}

	// The last of a repeated field is the one that parsers use.
	sent := make(map[string]json.RawMessage)
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		sent[key.String()] = json.RawMessage(value.Raw)
		return true
	})
	nameFor := func(name string) (string, bool) {
		if anthropic {
			return name, anthropicFields[name]
		}
		if other := sameField[name]; other != "" && !isSet(sent[name]) && isSet(sent[other]) {
			name = other
		}
		return name, !anthropicOnly[name]
	}

	wanted := make(map[string]json.RawMessage)
	overlay := func(values map[string]json.RawMessage) {
		for given, value := range values {
			if name, ok := nameFor(given); ok {
				wanted[name] = mergeJSON(wanted[name], value)
			}
		}
	}
	overlay(fields.Set)
	overlay(fields.ForModel(model))
	if anthropic && isSet(sent[fieldThinking]) {
		// The client has said whether to think, in this API's own way.
		delete(wanted, fieldTemplateArgs)
	}
	for name, value := range wanted {
		wanted[name] = mergeJSON(value, sent[name])
	}
	for given, value := range fields.Force {
		if name, ok := nameFor(given); ok {
			if _, begun := wanted[name]; !begun {
				wanted[name] = sent[name]
			}
			wanted[name] = mergeJSON(wanted[name], value)
		}
	}
	return spliceFields(body, sent, wanted)
}

// WithModel gives body, a JSON object, the model name, whether it has that field or not.
func WithModel(body []byte, name string) []byte {
	raw, err := json.Marshal(name)
	if err != nil {
		return body
	}
	sent := make(map[string]json.RawMessage)
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		sent[key.String()] = json.RawMessage(value.Raw)
		return true
	})
	return spliceFields(body, sent, map[string]json.RawMessage{"model": raw})
}

func isSet(value json.RawMessage) bool {
	return len(value) > 0 && string(value) != "null"
}

// mergeJSON lays over on top of base. Objects are merged, anything else is replaced, and
// null counts as not there because many clients send it for what was not chosen.
func mergeJSON(base, over json.RawMessage) json.RawMessage {
	if !isSet(over) {
		return base
	}
	if !isSet(base) || base[0] != '{' || over[0] != '{' {
		return over
	}
	var into, from map[string]json.RawMessage
	if json.Unmarshal(base, &into) != nil || json.Unmarshal(over, &from) != nil {
		return over
	}
	for name, value := range from {
		into[name] = mergeJSON(into[name], value)
	}
	merged, err := json.Marshal(into)
	if err != nil {
		return over
	}
	return merged
}

// spliceFields replaces the fields of body whose value changes, repeats included, and puts
// new ones first.
func spliceFields(body []byte, sent, wanted map[string]json.RawMessage) []byte {
	maps.DeleteFunc(wanted, func(name string, value json.RawMessage) bool { return bytes.Equal(value, sent[name]) })
	if len(wanted) == 0 {
		return body
	}

	var added [][]byte
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		if _, there := sent[name]; there {
			continue
		}
		if key, err := json.Marshal(name); err == nil {
			added = append(added, slices.Concat(key, []byte(":"), wanted[name]))
		}
	}
	open := bytes.IndexByte(body, '{') + 1
	out := make([]byte, 0, len(body)+256)
	out = append(append(out, body[:open]...), bytes.Join(added, []byte(","))...)
	if len(added) > 0 && len(sent) > 0 {
		out = append(out, ',')
	}
	done := open
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		if replacement, ok := wanted[key.String()]; ok {
			out = append(append(out, body[done:value.Index]...), replacement...)
			done = value.Index + len(value.Raw)
		}
		return true
	})
	return append(out, body[done:]...)
}
