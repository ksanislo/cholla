package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	// maxKeptChats bounds what is remembered of a host's list, which begins with the chats
	// used last.
	maxKeptChats = 1000
	chatsPath    = "/chats?limit=1000"

	chatTagLength = 16

	// chatsReread is how old the list may get while no chat is added or dropped. How long the
	// chats are, when they were used and what they are called changes without notice.
	chatsReread = 30 * time.Second
)

// chatRev names one state of a host's list. Its count begins again with the process.
type chatRev struct {
	started float64
	rev     int64
}

type chatsRead struct {
	at time.Time
	chatRev
}

type reportedChats struct {
	Rev      optional[int64] `json:"chats_rev"`
	Complete optional[bool]  `json:"complete"`
	Chats    []reportedChat  `json:"chats"`
}

type reportedChat struct {
	IdleS *float64 `json:"idle_s"`
	// At is a number of tokens, not a time: where the prompt of the tag's turn ended.
	At     optional[int64] `json:"at"`
	Tag    string          `json:"tag"`
	Model  string          `json:"model"`
	Where  string          `json:"where"`
	Tokens int64           `json:"tokens"`
}

// pollChats reads which chats a host keeps, when its capacity report says that there is
// something new, and now and then. asOf is when that report was asked for.
func (p *LoadedModelsPoller) pollChats(ctx context.Context, endpoint *domain.Endpoint, capacity *saguaroCapacity, asOf time.Time) {
	if capacity.ChatsRev.value == nil {
		endpoint.Availability.SetChats(nil)
		p.chatRevs.Delete(endpoint.URLString)
		return
	}
	current := chatRev{started: capacity.StartedAt.or(0), rev: *capacity.ChatsRev.value}
	known, _ := p.chatRevs.Load(endpoint.URLString)
	if last, ok := known.(chatsRead); ok && last.chatRev == current && asOf.Sub(last.at) < chatsReread {
		endpoint.Availability.ConfirmChats(asOf)
		return
	}
	asked := time.Now()
	got, err := p.getURL(ctx, endpoint, strings.TrimSuffix(util.ResolveURLPath(endpoint.URLString, "/"), "/")+chatsPath)
	if err != nil {
		return // the last list ages, and the next poll asks again
	}
	if got.status == http.StatusOK {
		if list, rev, parseErr := parseChats(got.body, asked); parseErr == nil {
			endpoint.Availability.SetChats(list)
			if rev != nil {
				current.rev = *rev
			}
			p.chatRevs.Store(endpoint.URLString, chatsRead{asked, current})
			return
		} else {
			p.logger.Debug("Cannot read the list of kept chats", "endpoint", endpoint.Name, "error", parseErr)
		}
	}
	// Not asked again at every poll.
	endpoint.Availability.SetChats(nil)
	p.chatRevs.Store(endpoint.URLString, chatsRead{asked, current})
}

// parseChats also takes the bare list. An entry without a usable tag is left out.
func parseChats(body []byte, asOf time.Time) (list *domain.ChatList, rev *int64, err error) {
	var answer reportedChats
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		err = json.Unmarshal(body, &answer.Chats)
	} else {
		err = json.Unmarshal(body, &answer)
	}
	if err != nil {
		return nil, nil, err
	}
	complete := answer.Complete.or(false)
	if len(answer.Chats) > maxKeptChats {
		answer.Chats, complete = answer.Chats[:maxKeptChats], false
	}
	chats := make([]domain.KeptChat, 0, len(answer.Chats))
	for _, chat := range answer.Chats {
		tag := strings.ToLower(chat.Tag)
		if len(tag) != chatTagLength || strings.Trim(tag, "0123456789abcdef") != "" {
			continue
		}
		kept := domain.KeptChat{Tag: tag, Model: cleanNote(chat.Model), Where: chat.Where, Tokens: max(0, chat.Tokens), Position: max(0, chat.At.or(0))}
		if chat.IdleS != nil && *chat.IdleS >= 0 {
			kept.LastUsed = asOf.Add(-reportedDuration(*chat.IdleS))
		}
		chats = append(chats, kept)
	}
	return domain.NewChatList(chats, complete, asOf), answer.Rev.value, nil
}
