package util

import (
	"bytes"
	"encoding/json"
	"errors"
)

// MaxJSONDepth is how deeply arrays and objects may be nested in JSON from outside. Requests
// have a few dozen levels at most. Go ends the whole process when a recursion runs out of
// stack, and walking a value costs a pass over it for every level.
const MaxJSONDepth = 512

// MaxJSONWalk is how many levels the code that looks through a request goes down. Every level
// costs another pass over all that lies below it, which for a long body nested up to
// MaxJSONDepth took half a minute. Chats have about ten levels.
const MaxJSONWalk = 16

// ErrJSONTooDeep is the answer to a request that is nested more deeply.
var ErrJSONTooDeep = errors.New("the request body has more than 512 levels of nested arrays and objects")

// ValidJSON reports whether data is JSON that is safe to walk recursively. Use it instead of
// gjson.ValidBytes, which recurses as deeply as the data asks for.
func ValidJSON(data []byte) bool {
	return !JSONTooDeep(data) && json.Valid(data)
}

// JSONTooDeep reports whether data is nested more deeply than MaxJSONDepth. It says nothing
// about data that is not JSON, so whoever walks unchecked data has to count levels as well.
func JSONTooDeep(data []byte) bool {
	// Most requests have fewer brackets than that in all, and counting them is a lot faster
	// than following the strings.
	if bytes.Count(data, []byte("["))+bytes.Count(data, []byte("{")) <= MaxJSONDepth {
		return false
	}
	if start := bytes.TrimLeft(data, " \t\r\n"); len(start) == 0 || (start[0] != '{' && start[0] != '[') {
		return false
	}
	depth := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '[', '{':
			depth++
			if depth > MaxJSONDepth {
				return true
			}
		case ']', '}':
			depth--
		case '"':
			i = stringEnd(data, i+1)
		}
	}
	return false
}

// stringEnd returns the index of the quote that ends the string beginning at start, or the
// length of data if there is none.
func stringEnd(data []byte, start int) int {
	for i := start; ; i++ {
		next := bytes.IndexByte(data[i:], '"')
		if next < 0 {
			return len(data)
		}
		i += next
		escapes := 0
		for i-escapes > start && data[i-escapes-1] == '\\' {
			escapes++
		}
		if escapes%2 == 0 {
			return i
		}
	}
}
