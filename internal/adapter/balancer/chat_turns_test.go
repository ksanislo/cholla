package balancer

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// turn is the request of a chat whose history so far is known under each of before.
func turn(ctx context.Context, key string, before ...string) context.Context {
	return constants.WithStickyAffinity(ctx, domain.StickyAffinity{
		Key: key, Source: StickySourceConversation, Lookup: append([]string{}, before...), Tags: []string{key},
	})
}

func ofClient(ctx context.Context, name string) context.Context {
	return domain.WithClient(ctx, &domain.Client{Name: name, Keychain: map[string]domain.ClientCredential{"a": {}, "b": {}}})
}

// What a chat had of a model that cannot answer it any more is no reason for it to wait. With
// other recent chats there, it goes elsewhere or waits, and says so.
func TestChatTurns_AreNotInTheirOwnWay(t *testing.T) {
	const protect, wait = 10 * time.Minute, 20 * time.Minute // the defaults
	unnamed := func(ctx context.Context) context.Context {
		return constants.WithStickyAffinity(ctx, domain.StickyAffinity{Key: "address", Source: "ip"})
	}
	for name, tt := range map[string]struct {
		others func(g *gate, use func(ctx context.Context))
		last   func(ctx context.Context) context.Context // of the chat, which then needs the big model
		limits []int
		loaded []string
		want   string
		waits  time.Duration
		saysIt bool
	}{
		"alone": {want: "a"},
		"the same words in another client's chat": {
			others: func(g *gate, use func(context.Context)) { use(turn(ofClient(g.t.Context(), "bob"), "one")) },
			want:   "a", waits: protect, saysIt: true,
		},
		"another chat": {
			others: func(g *gate, use func(context.Context)) { use(turn(ofClient(g.t.Context(), "alice"), "x")) },
			want:   "a", waits: protect, saysIt: true,
		},
		"somebody who cannot be told apart": {
			others: func(g *gate, use func(context.Context)) { use(unnamed(ofClient(g.t.Context(), "alice"))) },
			want:   "a", waits: protect, saysIt: true,
		},
		"others who use the host directly": {
			others: func(g *gate, _ func(context.Context)) {
				g.models.NoteUse(g.endpoint("a").URLString, []string{"small"})
			},
			want: "a", waits: protect, saysIt: true,
		},
		"another chat, and a host that nobody uses": {
			others: func(g *gate, use func(context.Context)) { use(turn(ofClient(g.t.Context(), "alice"), "x")) },
			limits: []int{2, 2}, loaded: []string{"small", "small"}, want: "b",
		},
		"only known by its client": {last: unnamed, want: "a", waits: protect, saysIt: true},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				cfg := queueConfig()
				cfg.MaxWait = wait
				limits, loaded := tt.limits, tt.loaded
				if limits == nil {
					limits, loaded = []int{2}, []string{"small"}
				}
				g := newGate(t, cfg, true, limits...)
				g.models.swapProtect = protect
				g.models.SetRanking(testTiers, time.Hour)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				g.report(loaded...)
				go func() {
					for ctx.Err() == nil {
						time.Sleep(time.Second)
						g.report(loaded...)
					}
				}()
				use := func(ctx context.Context) {
					ctx, end := context.WithCancel(ctx)
					defer end()
					ctx, _ = g.atLeast(ctx, nil, wantSmall...)
					place := g.take(ctx, "a")
					place.Release()
				}
				alice := ofClient(t.Context(), "alice")
				use(turn(alice, "one"))
				use(turn(alice, "two", "one"))
				if tt.others != nil {
					tt.others(g, use)
				}

				progress := domain.NewRequestProgress(domain.RequestAbout{})
				last := turn(alice, "three", "two", "one")
				if tt.last != nil {
					last = tt.last(alice)
				}
				last, _ = g.atLeast(domain.WithRequestProgress(last, progress), nil, wantBig...)
				began := time.Now()
				seen := make(chan *domain.WaitFor, 1)
				go func() {
					time.Sleep(time.Minute)
					seen <- progress.Snapshot().WaitFor
				}()
				place, err := g.admit(last)
				require.NoError(t, err)
				assert.Equal(t, tt.want, place.Endpoint.Name)
				assert.InDelta(t, tt.waits.Seconds(), time.Since(began).Seconds(), 2)
				place.Release()
				said := <-seen
				if !tt.saysIt {
					assert.Nil(t, said)
					return
				}
				require.NotNil(t, said)
				assert.Equal(t, [2]string{"a", "small"}, [2]string{said.Host, said.Model})
				assert.InDelta(t, protect.Seconds(), said.Until.Sub(began).Seconds(), 2)
			})
		})
	}
}

// A model that can still answer the chat is kept for it, as ever.
func TestChatTurns_ProtectWhatCanAnswer(t *testing.T) {
	t.Parallel()
	now := time.Now()
	var turns chatTurns
	one := turn(t.Context(), "one")
	turns.note(one, now.Add(time.Minute), now)
	assert.Equal(t, now.Add(time.Minute), turns.until)
	assert.Zero(t, turns.byOthers(turn(t.Context(), "two", "one")))
	assert.NotZero(t, turns.byOthers(one), "it is new, so the other one is another that began the same way")

	// The latest turn stands for the chat, and the longest protection counts.
	turns.note(turn(t.Context(), "two", "one"), now.Add(time.Second), now)
	assert.Len(t, turns.named, 1)
	assert.Equal(t, now.Add(time.Minute), turns.byOthers(turn(t.Context(), "x")))

	// A client that shortens the history is known by the ID of its session.
	compacted := func(key string) context.Context {
		return constants.WithStickyAffinity(t.Context(), domain.StickyAffinity{Key: key, Also: "session", Lookup: []string{"session"}, Tags: []string{"t"}})
	}
	turns = chatTurns{}
	turns.note(compacted("long"), now.Add(time.Minute), now)
	assert.Zero(t, turns.byOthers(compacted("short")))

	// A chat needs the model that it used last.
	turns = chatTurns{}
	turns.note(turn(t.Context(), "x"), now.Add(time.Second), now)
	turns.note(turn(t.Context(), "one"), now.Add(time.Minute), now)
	turns.drop(turn(t.Context(), "two", "one"))
	assert.Equal(t, now.Add(time.Second), turns.until)
	turns.drop(t.Context())
	assert.Equal(t, now.Add(time.Second), turns.until, "nobody knows whose")

	// What is over goes, so that a busy host does not keep thousands.
	turns.note(turn(t.Context(), "later"), now.Add(time.Hour), now.Add(2*time.Minute))
	assert.Len(t, turns.named, 1)
}

// With the chats told apart by what the handlers make of their requests.
func TestChatTurns_ByHistory(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig().Proxy.StickySessions
	require.Equal(t, 10*time.Minute, config.DefaultConfig().Proxy.ModelAffinity.SwapProtect)
	at := func(body string) context.Context {
		return constants.WithStickyAffinity(t.Context(), ComputeStickyAffinity(httptest.NewRequest("POST", "/v1/chat/completions", nil), "any", cfg, []byte(body)))
	}
	now := time.Now()
	var turns chatTurns
	turns.note(at(`{"messages":[{"role":"user","content":"begin"}]}`), now.Add(time.Minute), now)
	picture := `{"messages":[{"role":"user","content":"begin"},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:x"}}]}]}`
	assert.Zero(t, turns.byOthers(at(picture)))
	assert.NotZero(t, turns.byOthers(at(`{"messages":[{"role":"user","content":"other"},{"role":"assistant","content":"ok"},{"role":"user","content":"x"}]}`)))
}

// chatTurnBench is the balancer's view at the moment it weighs a host: a request from a client
// whose chat carries a history of historyLen keys, set against a model that already holds recent
// turns of that many other clients' chats, none of them this request's. Weighing the model means
// looking every one of those recent chats over, which is the cost under test.
func chatTurnBench(b testing.TB, recent, historyLen int) (ctx context.Context, turns *chatTurns, noted string, until, now time.Time) {
	b.Helper()
	now = time.Now()
	request := domain.WithClient(context.Background(), &domain.Client{Name: "alice"})
	lookup := make([]string, historyLen)
	for i := range lookup {
		lookup[i] = "h" + strconv.Itoa(i)
	}
	ctx = constants.WithStickyAffinity(request, domain.StickyAffinity{
		Key: "cur", Source: StickySourceConversation, Lookup: lookup, Tags: []string{"cur"},
	})
	turns = &chatTurns{named: make(map[string]chatTurn, recent)}
	for i := range recent {
		// Filed under another client's prefix, so none of these is the request's own chat.
		turns.named["bob\x00chat"+strconv.Itoa(i)] = chatTurn{until: now.Add(time.Hour)}
	}
	noted = "alice\x00cur" // the key note files this request's own turn under
	until = now.Add(10 * time.Minute)
	return ctx, turns, noted, until, now
}

// chatTurnSizes spans the usual case of a few recent chats to the long histories the old
// one-by-one comparison took milliseconds over.
var chatTurnSizes = []int{1, 2, 5, 10, 100, 1000, 6000}

func BenchmarkChatTurnsNote(b *testing.B) {
	for _, recent := range chatTurnSizes {
		b.Run(fmt.Sprintf("recent=%d", recent), func(b *testing.B) {
			ctx, turns, noted, until, now := chatTurnBench(b, recent, 100)
			b.ReportAllocs()
			for b.Loop() {
				turns.note(ctx, until, now)
				b.StopTimer()
				// note files one turn; take it out again so the next iteration weighs the
				// same recent chats, and do it outside the measured time.
				delete(turns.named, noted)
				b.StartTimer()
			}
		})
	}
}

func BenchmarkChatTurnsByOthers(b *testing.B) {
	for _, recent := range chatTurnSizes {
		b.Run(fmt.Sprintf("recent=%d", recent), func(b *testing.B) {
			ctx, turns, _, _, _ := chatTurnBench(b, recent, 100)
			b.ReportAllocs()
			for b.Loop() {
				// byOthers only reads the turns, so there is nothing to put back.
				turns.byOthers(ctx)
			}
		})
	}
}

func BenchmarkChatTurnsDrop(b *testing.B) {
	for _, recent := range chatTurnSizes {
		b.Run(fmt.Sprintf("recent=%d", recent), func(b *testing.B) {
			ctx, turns, _, _, _ := chatTurnBench(b, recent, 100)
			b.ReportAllocs()
			for b.Loop() {
				// None of the recent chats is this request's, so drop deletes nothing and
				// the map is left as it was.
				turns.drop(ctx)
			}
		})
	}
}
