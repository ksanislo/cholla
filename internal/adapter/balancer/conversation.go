package balancer

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	// StickySourceConversation recognises a conversation by the history that chat
	// clients resend every turn, so it needs nothing from the client.
	StickySourceConversation = "conversation"

	// conversationKeyPrefix marks stored keys so a health purge can tell these pins
	// apart from the other sources'.
	conversationKeyPrefix = "conv:"

	conversationRoleAssistant = "assistant"
	conversationRoleUser      = "user"

	fieldType    = "type"
	fieldContent = "content"
	fieldRole    = "role"
	fieldName    = "name"
	fieldText    = "text"
)

// Token tags keep differently shaped content from hashing alike, e.g. a tool
// result and a user message with the same text.
const (
	tagRole byte = iota + 1
	tagText
	tagImage
	tagToolCall
	tagToolResult
	tagID
	tagOther
	tagObject
	tagArray
	tagEnd
	tagScalar
	tagDeep
)

// conversationHasher keeps one running hash over the whole history, so every
// message boundary yields a key without hashing the earlier messages again.
type conversationHasher struct {
	h hash.Hash
	// ids maps call identifiers to their order of first appearance. Some clients
	// regenerate the identifiers between turns, but which call a result answers
	// still matters, so the pairing is hashed and the spelling is not.
	ids map[string]int
}

// conversationAffinity derives the lookup and store keys for a request body, or
// reports false when it holds no resent message list.
//
// The previous turn's request is always this request's history up to just before
// an assistant message, so only those prefixes are looked up. A request with no
// assistant message is a new conversation and has nothing to look up, which is
// what lets new chats that share a system prompt spread across backends.
func conversationAffinity(r *http.Request, body []byte, modelName string) (domain.StickyAffinity, bool) {
	if len(body) == 0 || !util.ValidJSON(body) {
		return domain.StickyAffinity{}, false
	}
	fields := gjson.GetManyBytes(body, "messages", "input", "previous_response_id")
	messages, input, previous := fields[0], fields[1], fields[2]

	c := &conversationHasher{h: sha256.New(), ids: make(map[string]int)}
	c.token(tagOther, modelName)

	list := messages
	if !list.IsArray() {
		// With previous_response_id the history lives on the backend and the body
		// holds only the new items, which cannot identify the conversation.
		// Embeddings requests use input too, but have no turns to keep together.
		if previous.String() != "" || r.URL == nil || !strings.HasSuffix(r.URL.Path, "/responses") {
			return domain.StickyAffinity{}, false
		}
		list = input
	}

	// The Responses API also takes a bare string, which later turns resend as a
	// user message.
	if list.Type == gjson.String && list.Str != "" {
		c.token(tagRole, conversationRoleUser)
		c.text(list.Str)
		return domain.StickyAffinity{Key: c.key(), Source: StickySourceConversation, Lookup: []string{}}, true
	}
	if !list.IsArray() {
		return domain.StickyAffinity{}, false
	}

	// Never nil: an empty list means "new conversation", nil would mean "look up Key".
	lookup := []string{}
	count, hasAssistant := 0, false
	valid := true
	list.ForEach(func(_, msg gjson.Result) bool {
		// A long history takes a while, and nobody needs its key once the client has left.
		if !msg.IsObject() || r.Context().Err() != nil {
			valid = false
			return false
		}
		role := messageRole(msg)
		if role == "" {
			return true
		}
		if role == conversationRoleAssistant {
			if count > 0 {
				lookup = append(lookup, c.key())
			}
			hasAssistant = true
		}
		c.message(role, msg)
		count++
		return true
	})
	if !valid || count == 0 {
		return domain.StickyAffinity{}, false
	}

	full := c.key()
	if hasAssistant {
		// Covers a turn resent unchanged, e.g. "regenerate".
		lookup = append(lookup, full)
	}
	// Deepest first: histories diverge over time, so the longest match is the
	// most specific one.
	slices.Reverse(lookup)
	return domain.StickyAffinity{Key: full, Source: StickySourceConversation, Lookup: lookup}, true
}

// messageRole names who produced an item, or "" for items that must not affect
// the key: system prompts often carry timestamps that change every turn, and
// clients may drop reasoning from the history they resend.
func messageRole(msg gjson.Result) string {
	switch role := msg.Get(fieldRole).String(); role {
	case "system", "developer":
		return ""
	case "":
		// Responses API items carry a type instead of a role.
	default:
		return role
	}
	itemType := msg.Get(fieldType).String()
	switch {
	case itemType == "reasoning":
		return ""
	case strings.HasSuffix(itemType, "_call"):
		return conversationRoleAssistant
	case itemType == "":
		return "unknown"
	default:
		return itemType
	}
}

func (c *conversationHasher) message(role string, msg gjson.Result) {
	c.token(tagRole, role)

	if !msg.Get(fieldRole).Exists() {
		c.block(msg, 0)
		return
	}

	c.content(msg.Get(fieldContent), 0)
	if refusal := msg.Get("refusal"); refusal.Type == gjson.String {
		c.text(refusal.Str)
	}
	// Ollama carries images beside the content.
	msg.Get("images").ForEach(func(_, image gjson.Result) bool {
		c.token(tagImage, image.String())
		return true
	})
	msg.Get("tool_calls").ForEach(func(_, call gjson.Result) bool {
		fn := call.Get("function")
		if !fn.Exists() {
			c.token(tagToolCall, "")
			c.id(call.Get("id"))
			c.value(call, 0)
			return true
		}
		c.toolCall(call.Get("id"), fn.Get(fieldName), fn.Get("arguments"), 0)
		return true
	})
	if fn := msg.Get("function_call"); fn.IsObject() {
		c.toolCall(gjson.Result{}, fn.Get(fieldName), fn.Get("arguments"), 0)
	}
	c.id(msg.Get("tool_call_id"))
	for _, field := range []string{fieldName, "tool_name"} {
		if v := msg.Get(field); v.Type == gjson.String && v.Str != "" {
			c.token(tagOther, v.Str)
		}
	}
}

// deep hashes what lies util.MaxJSONWalk levels down in a message as it is written, and
// reports whether it did. level counts the arrays and objects around v in the message.
func (c *conversationHasher) deep(v gjson.Result, level int) bool {
	if level < util.MaxJSONWalk || (!v.IsObject() && !v.IsArray()) {
		return false
	}
	c.token(tagDeep, v.Raw)
	return true
}

// content hashes a plain string and a single text block alike, because clients
// switch between the two forms for the same message.
func (c *conversationHasher) content(content gjson.Result, level int) {
	switch {
	case c.deep(content, level):
	case content.Type == gjson.String:
		c.text(content.Str)
	case content.IsArray():
		content.ForEach(func(_, block gjson.Result) bool {
			if block.Type == gjson.String {
				c.text(block.Str)
			} else {
				c.block(block, level+1)
			}
			return true
		})
	case content.IsObject():
		c.block(content, level)
	}
}

func (c *conversationHasher) block(block gjson.Result, level int) {
	if c.deep(block, level) {
		return
	}
	switch blockType := block.Get(fieldType).String(); blockType {
	case "thinking", "redacted_thinking", "reasoning":
		// Clients may drop these from the history they resend.
	case fieldText, "input_text", "output_text":
		c.text(block.Get(fieldText).String())
	case "tool_use":
		c.toolCall(block.Get("id"), block.Get(fieldName), block.Get("input"), level+1)
	case "function_call":
		c.toolCall(block.Get("call_id"), block.Get(fieldName), block.Get("arguments"), level+1)
	case "tool_result":
		c.token(tagToolResult, block.Get("is_error").Raw)
		c.id(block.Get("tool_use_id"))
		c.content(block.Get(fieldContent), level+1)
		c.token(tagEnd, "")
	case "function_call_output":
		c.token(tagToolResult, "")
		c.id(block.Get("call_id"))
		c.content(block.Get("output"), level+1)
		c.token(tagEnd, "")
	default:
		// Images, documents and block types that do not exist yet: hash everything
		// rather than risk treating two different messages as one.
		c.token(tagOther, blockType)
		c.value(block, level)
	}
}

func (c *conversationHasher) toolCall(id, name, args gjson.Result, level int) {
	c.token(tagToolCall, name.String())
	c.id(id)
	c.value(args, level)
}

// value hashes arbitrary JSON independent of whitespace. cache_control is skipped
// because Anthropic clients move it to a newer message each turn.
func (c *conversationHasher) value(v gjson.Result, level int) {
	switch {
	case c.deep(v, level):
	case v.IsObject():
		c.token(tagObject, "")
		v.ForEach(func(key, value gjson.Result) bool {
			if key.Str != "cache_control" {
				c.token(tagOther, key.Str)
				c.value(value, level+1)
			}
			return true
		})
		c.token(tagEnd, "")
	case v.IsArray():
		c.token(tagArray, "")
		v.ForEach(func(_, value gjson.Result) bool {
			c.value(value, level+1)
			return true
		})
		c.token(tagEnd, "")
	case v.Type == gjson.String:
		c.token(tagScalar, v.Str)
	default:
		c.token(tagOther, v.Raw)
	}
}

func (c *conversationHasher) text(s string) {
	// Empty text means the same as none: an assistant message holding only tool
	// calls has null, "" or no content depending on the client.
	if s != "" {
		c.token(tagText, s)
	}
}

func (c *conversationHasher) id(id gjson.Result) {
	s := id.String()
	if s == "" {
		return
	}
	n, seen := c.ids[s]
	if !seen {
		n = len(c.ids)
		c.ids[s] = n
	}
	c.token(tagID, strconv.Itoa(n))
}

// token length-prefixes every value so adjacent values cannot run together.
func (c *conversationHasher) token(tag byte, s string) {
	var head [9]byte
	head[0] = tag
	binary.LittleEndian.PutUint64(head[1:], uint64(len(s)))
	c.h.Write(head[:])
	c.h.Write([]byte(s))
}

func (c *conversationHasher) key() string {
	sum := c.h.Sum(nil)
	return conversationKeyPrefix + hex.EncodeToString(sum[:16])
}
