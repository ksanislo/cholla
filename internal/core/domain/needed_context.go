package domain

import (
	"context"
	"strconv"
)

type neededContextKey struct{}

// WithNeededContext marks a request that came from another Olla for a task, which promises
// that requests may be tokens long. Only the model is asked for here, and not every host that
// has it may have that much room.
func WithNeededContext(ctx context.Context, tokens int64) context.Context {
	return context.WithValue(ctx, neededContextKey{}, tokens)
}

// NeededContext returns what WithNeededContext was given, or 0.
func NeededContext(ctx context.Context) int64 {
	tokens, _ := ctx.Value(neededContextKey{}).(int64)
	return tokens
}

// ParseNeededContext reads the header, and returns 0 for one that says nothing useful.
func ParseNeededContext(header string) int64 {
	tokens, err := strconv.ParseInt(header, 10, 64)
	if err != nil {
		return 0
	}
	return max(0, tokens)
}
