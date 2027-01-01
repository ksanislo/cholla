package domain

import (
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Where a backend keeps a chat. A file is the slowest to come back from.
const (
	ChatOnCard = "card"
	ChatInRAM  = "ram"
	ChatOnFile = "file"
)

// KeptChat is a conversation that a backend can continue without reading all of it again.
type KeptChat struct {
	// LastUsed is when it was last part of a request, zero if not known.
	LastUsed time.Time
	Tag      string
	Model    string
	Where    string
	// Tokens is all of the chat, which may have gone another way since the turn that Tag
	// names, and Position is how far that turn's prompt went, 0 if not known.
	Tokens   int64
	Position int64
}

// Usable is how many tokens of the conversation the backend need not read again.
func (c *KeptChat) Usable() int64 {
	if c.Position > 0 && c.Position < c.Tokens {
		return c.Position
	}
	return c.Tokens
}

// ChatList is what a backend says it keeps. It is not changed once it is set.
type ChatList struct {
	// AsOf is when the backend was asked, or was last known to have lost and gained no chat.
	AsOf time.Time
	// read is when it was asked. Its chats may have got new names since.
	read  time.Time
	byTag map[string]KeptChat
	// Complete is false when a chat that is not listed may be there all the same.
	Complete bool
}

// NewChatList makes a list of chats, which must have a tag each.
func NewChatList(chats []KeptChat, complete bool, asOf time.Time) *ChatList {
	list := &ChatList{byTag: make(map[string]KeptChat, len(chats)), Complete: complete, AsOf: asOf, read: asOf}
	for _, chat := range chats {
		// A session ID may stand for several chats. The one that is worth most counts.
		if other, twice := list.byTag[chat.Tag]; !twice || chat.inMemory() >= other.inMemory() {
			list.byTag[chat.Tag] = chat
		}
	}
	return list
}

func (c *KeptChat) inMemory() int64 {
	if c.Where == ChatOnFile {
		return -1
	}
	return c.Usable()
}

// ChatTag turns a key of a conversation into the short name that backends get to know it by.
// It is the same after a restart, and does not give away what the key was made of.
func ChatTag(key string) string {
	h := fnv.New64a()
	h.Write([]byte(key)) //nolint:errcheck // never fails
	tag := strconv.FormatUint(h.Sum64(), 16)
	return strings.Repeat("0", 16-len(tag)) + tag
}

// SetChats records which chats the backend keeps; nil means that it does not say.
func (a *Availability) SetChats(list *ChatList) {
	if a != nil {
		a.chats.Store(list)
	}
}

// AwaitChats notes that nobody has asked the backend since the start which chats it keeps.
func (a *Availability) AwaitChats() { a.chatsAwaited.Store(true) }

// ChatsAsked notes that somebody has, whatever came of it.
func (a *Availability) ChatsAsked() {
	if a != nil {
		a.chatsAwaited.Store(false)
	}
}

// ChatsAwaited reports whether nobody has asked yet.
func (a *Availability) ChatsAwaited() bool { return a != nil && a.chatsAwaited.Load() }

// ConfirmChats says that no chat was added or dropped until asOf.
func (a *Availability) ConfirmChats(asOf time.Time) {
	if a == nil {
		return
	}
	if list := a.chats.Load(); list != nil {
		same := *list
		same.AsOf = asOf
		a.chats.Store(&same)
	}
}

func (a *Availability) chatList() *ChatList {
	if a == nil {
		return nil
	}
	if list := a.chats.Load(); list != nil && time.Since(list.AsOf) <= backendMaxAge {
		return list
	}
	return nil
}

// KeepsChats reports whether the backend says which chats it keeps.
func (a *Availability) KeepsChats() bool { return a.chatList() != nil }

// SameModel reports whether two names stand for one model here.
func (a *Availability) SameModel(x, y string) bool { return a.canonicalOf(x) == a.canonicalOf(y) }

// Chat returns the chat with tag, if the backend says that it keeps it.
func (a *Availability) Chat(tag string) (chat KeptChat, ok bool) {
	if list := a.chatList(); list != nil {
		chat, ok = list.byTag[tag]
	}
	return chat, ok
}

// chatListed is how long after a request the backend may take to list its chat.
const chatListed = 2 * time.Second

// HasDropped reports whether the backend is certain not to have a chat any more whose last
// request ended at the given time. It is false when that is not known.
func (a *Availability) HasDropped(tags []string, ended time.Time) bool {
	list := a.chatList()
	if list == nil {
		// Without a list only a restart tells.
		state := a.backendState(backendMaxAge)
		return state != nil && state.StartedAt.After(ended)
	}
	return list.Complete && len(tags) > 0 && list.read.After(ended.Add(chatListed)) &&
		!slices.ContainsFunc(tags, func(tag string) bool { _, ok := list.byTag[tag]; return ok })
}

// ChatTokens adds up the chats used within recent that a load would push out of the memory
// they are in. known is false if the backend does not say.
func (a *Availability) ChatTokens(recent time.Duration) (tokens int64, known bool) {
	list := a.chatList()
	if list == nil {
		return 0, false
	}
	// A chat may be listed under two tags.
	type same struct {
		at     time.Time
		model  string
		tokens int64
	}
	counted := make(map[same]struct{}, len(list.byTag))
	for _, chat := range list.byTag {
		if chat.Where == ChatOnFile || chat.LastUsed.IsZero() || time.Since(chat.LastUsed) > recent {
			continue
		}
		one := same{chat.LastUsed, chat.Model, chat.Tokens}
		if _, dup := counted[one]; !dup {
			counted[one] = struct{}{}
			tokens += chat.Tokens
		}
	}
	return tokens, true
}
