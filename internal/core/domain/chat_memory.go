package domain

import "context"

// ChatPrompt is what a host said of the prompt of one request of a conversation: how much of
// that request there was, and how many tokens the whole prompt took there. A later request of
// the same conversation is measured from it rather than guessed anew.
type ChatPrompt struct {
	// Model is the model that answered it, as the request asked for it.
	Model string
	// Client is who asked, so that two clients that happen to share a key never take one
	// another's number.
	Client string
	// Bytes is what the request's body counted for, encoded data apart.
	Bytes int64
	// Tokens is the whole prompt, the cached part included.
	Tokens int64
}

// ChatMemory remembers a ChatPrompt for each conversation. It is kept with the pins of the
// sticky sessions, under their keys and with their bounds and lifetime, so that a
// conversation which is forgotten there is forgotten here as well.
type ChatMemory interface {
	// PromptOf returns what the conversation of the request in ctx said the last time, for
	// model, and whether that number may be used for this request at all.
	PromptOf(ctx context.Context, model string) (ChatPrompt, bool)
	// NotePrompt remembers prompt for the conversation of the request in ctx.
	NotePrompt(ctx context.Context, prompt ChatPrompt)
	// ForgetPrompt drops what is remembered of the conversation, as after a host said the
	// request was too long for it.
	ForgetPrompt(ctx context.Context)
	// Pinned says whether the conversation of the request in ctx is one that is kept, so
	// that a number noted for it will be found by its next turn.
	Pinned(ctx context.Context) bool
}

type chatMemoryKey struct{}

// WithChatMemory carries the memory to the places that judge how long a request is.
func WithChatMemory(ctx context.Context, memory ChatMemory) context.Context {
	return context.WithValue(ctx, chatMemoryKey{}, memory)
}

// ChatMemoryFrom returns the memory for this request, or nil when there is none.
func ChatMemoryFrom(ctx context.Context) ChatMemory {
	memory, _ := ctx.Value(chatMemoryKey{}).(ChatMemory)
	return memory
}
