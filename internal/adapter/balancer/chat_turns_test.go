package balancer

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"slices"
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
				g.models.SetRanking(testTiers, time.Hour, 0)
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

// The keys of one chat are put together once, so that weighing each recent chat against them is a
// single look-up. These check that look-up still says which recent chats are the chat's, in both
// shapes it can take: the keys as they were given, for the few recent chats a set would not pay
// for, and a set of them for the many.
func TestChatKeys_Has(t *testing.T) {
	t.Parallel()
	const client = "alice\x00"
	shapes := map[string]int{
		"the keys as they were given": 1,
		"a set of the keys":           turnsForSet,
	}
	for name, turns := range shapes {
		t.Run(name, func(t *testing.T) {
			t.Run("no lookup means only the chat's own key", func(t *testing.T) {
				keys := newChatKeys(domain.StickyAffinity{Key: "cur", Tags: []string{"cur"}}, client, turns)
				assert.True(t, keys.has("alice\x00cur", chatTurn{}))
				assert.False(t, keys.has("alice\x00other", chatTurn{}))
				assert.False(t, keys.has("bob\x00cur", chatTurn{}))
			})
			t.Run("an empty lookup means no key", func(t *testing.T) {
				keys := newChatKeys(domain.StickyAffinity{Key: "cur", Lookup: []string{}, Tags: []string{"cur"}}, client, turns)
				assert.False(t, keys.has("alice\x00cur", chatTurn{}))
				assert.False(t, keys.has("alice\x00h1", chatTurn{}))
			})
			t.Run("a lookup counts its keys and not the own", func(t *testing.T) {
				keys := newChatKeys(domain.StickyAffinity{Key: "cur", Lookup: []string{"h1", "h2"}, Tags: []string{"cur"}}, client, turns)
				assert.True(t, keys.has("alice\x00h1", chatTurn{}))
				assert.True(t, keys.has("alice\x00h2", chatTurn{}))
				assert.False(t, keys.has("alice\x00cur", chatTurn{}), "the own key does not count once there is a lookup")
				assert.False(t, keys.has("bob\x00h1", chatTurn{}))
			})
			t.Run("the also key is the chat whatever the filed key", func(t *testing.T) {
				keys := newChatKeys(domain.StickyAffinity{Key: "cur", Also: "sess", Lookup: []string{}, Tags: []string{"cur"}}, client, turns)
				turn := chatTurn{also: "alice\x00sess"}
				assert.True(t, keys.has("whatever", turn))
				assert.True(t, keys.has("alice\x00cur", turn))
			})
			t.Run("an empty also never counts", func(t *testing.T) {
				keys := newChatKeys(domain.StickyAffinity{Key: "cur", Lookup: []string{"h1"}, Tags: []string{"cur"}}, client, turns)
				assert.False(t, keys.has("alice\x00zzz", chatTurn{also: "alice\x00sess"}), "the request has no also, so the turn's does not count")
			})
			t.Run("the same words in another client are another chat", func(t *testing.T) {
				affinity := domain.StickyAffinity{Key: "cur", Lookup: []string{"h1"}, Tags: []string{"cur"}}
				alice := newChatKeys(affinity, "alice\x00", turns)
				bob := newChatKeys(affinity, "bob\x00", turns)
				assert.True(t, alice.has("alice\x00h1", chatTurn{}))
				assert.False(t, bob.has("alice\x00h1", chatTurn{}))
				assert.True(t, bob.has("bob\x00h1", chatTurn{}))
				assert.False(t, alice.has("bob\x00h1", chatTurn{}))
			})
		})
	}
}

// note drops what is over, also what belongs to another chat, and files the request's own.
func TestChatTurns_NoteDropsWhatIsOver(t *testing.T) {
	t.Parallel()
	now := time.Now()
	over := now.Add(-time.Minute)
	turns := chatTurns{named: map[string]chatTurn{
		"bob\x00theirs":   {until: over},
		"alice\x00other":  {until: over},
		"alice\x00latest": {until: now.Add(time.Minute)},
	}}
	turns.note(turn(ofClient(t.Context(), "alice"), "cur"), now.Add(10*time.Minute), now)
	assert.NotContains(t, turns.named, "bob\x00theirs", "note drops what is over, also another's")
	assert.NotContains(t, turns.named, "alice\x00other")
	assert.Contains(t, turns.named, "alice\x00latest", "what is still running stays")
	assert.Contains(t, turns.named, "alice\x00cur", "the request's own turn is filed")
}

// With no recent chats there are no turns to weigh a request against, so the guards in byOthers,
// drop and note find an empty set of turns and put no set of the chat's keys together. This walks
// that path through all three.
func TestChatTurns_WithoutRecentChats(t *testing.T) {
	t.Parallel()
	ctx := turn(ofClient(t.Context(), "alice"), "cur")
	now := time.Now()
	var turns chatTurns
	assert.Zero(t, turns.byOthers(ctx), "with no recent chats byOthers has nothing to add")
	turns.drop(ctx)
	assert.Zero(t, turns.until, "drop with no recent chats changes nothing")
	turns.note(ctx, now.Add(time.Minute), now)
	assert.Len(t, turns.named, 1, "note files the request's own turn")
}

// oldIsOf is the comparison this file replaced: every recent chat was walked over every key of
// the request's history, with the client glued on anew for each. It is kept here so that the
// randomised test below can check the new look-up answers exactly as it did.
func oldIsOf(turn chatTurn, key string, affinity domain.StickyAffinity, client string) bool {
	if affinity.Also != "" && turn.also == client+affinity.Also {
		return true
	}
	if affinity.Lookup == nil {
		return key == client+affinity.Key
	}
	return slices.ContainsFunc(affinity.Lookup, func(k string) bool { return key == client+k })
}

// The look-up must answer as the walk it replaced did, for every shape the keys can take: nil,
// empty and long lookups, an Also or none, few words so that hits are frequent, and turns filed
// under this chat's key, another's, or one without any client in front.
func TestChatKeys_AreAsTheOldComparison(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(3, 1)) // fixed, so the cases are the same every run
	clients := []string{"", "alice\x00", "bob\x00", "carol\x00"}
	wordPool := []string{"cur", "h1", "h2", "h3", "sess"}
	pick := func(xs []string) string { return xs[random.IntN(len(xs))] }
	hits, misses := 0, 0
	for range 2000 {
		client, affinity := pick(clients), domain.StickyAffinity{Key: pick(wordPool), Tags: []string{"cur"}}
		switch random.IntN(4) {
		case 0: // no Lookup at all
		case 1:
			affinity.Lookup = []string{}
		case 2:
			affinity.Lookup = make([]string, 1+random.IntN(9))
			for i := range affinity.Lookup {
				affinity.Lookup[i] = pick(wordPool)
			}
		default: // a long one
			affinity.Lookup = make([]string, 10+random.IntN(55))
			for i := range affinity.Lookup {
				affinity.Lookup[i] = pick(wordPool)
			}
		}
		if random.IntN(2) == 0 {
			affinity.Also = pick(wordPool)
		}
		turn := chatTurn{}
		if random.IntN(2) == 0 {
			turn.also = pick(clients) + pick(wordPool)
		}
		var key string
		switch random.IntN(3) {
		case 0:
			key = client + pick(wordPool) // this chat's own key
		case 1:
			key = pick(clients) + pick(wordPool) // another chat's, maybe another client's
		default:
			key = pick(wordPool) // no client in front at all
		}
		// Both shapes of the keys are checked, since which of them is built depends on how
		// many recent chats are being weighed.
		walked, set := newChatKeys(affinity, client, 1), newChatKeys(affinity, client, turnsForSet)
		old := oldIsOf(turn, key, affinity, client)
		assert.Equalf(t, old, walked.has(key, turn), "client=%q key=%q lookup=%v also=%q turn.also=%q filed=%q",
			client, affinity.Key, affinity.Lookup, affinity.Also, turn.also, key)
		assert.Equalf(t, old, set.has(key, turn), "client=%q key=%q lookup=%v also=%q turn.also=%q filed=%q",
			client, affinity.Key, affinity.Lookup, affinity.Also, turn.also, key)
		if old {
			hits++
		} else {
			misses++
		}
	}
	t.Logf("2,000 cases: %d hits, %d misses", hits, misses)
	// Both counts are asked for in some measure, not merely above zero: a shape that stopped
	// matching altogether, or that matched everything, would otherwise still pass. The fixed
	// seed gives 463 hits and 1,537 misses.
	assert.Greater(t, hits, 200, "the cases must reach the chat's keys often, or they prove nothing")
	assert.Greater(t, misses, 200, "and they must miss too, or they prove nothing")
}

// chatTurnBench is the balancer's view at the moment it weighs a host: a request from a client
// whose chat carries a history of historyLen keys, set against a model that already holds recent
// turns of that many other clients' chats, none of them this request's. Weighing the model means
// looking every one of those recent chats over, which is the cost under test.
func chatTurnBench(b testing.TB, recent, historyLen int) (ctx context.Context, turns *chatTurns, noted string, until, now time.Time) {
	b.Helper()
	now = time.Now()
	request := domain.WithClient(b.Context(), &domain.Client{Name: "alice"})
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
			ctx, turns, _, _, now := chatTurnBench(b, recent, 100)
			// One of the recent chats is this request's, filed under one of the keys of its
			// history, so that the measured call really does delete - which is what record
			// asks of drop most times. It is one turn more than the other two benchmarks
			// weigh at the same recent.
			own := "alice\x00h0"
			ownTurn := chatTurn{until: now.Add(time.Hour)}
			turns.named[own] = ownTurn
			b.ReportAllocs()
			for b.Loop() {
				turns.drop(ctx)
				b.StopTimer()
				// Put the deleted turn back outside the measured time, so that every
				// iteration weighs the same recent chats.
				turns.named[own] = ownTurn
				b.StartTimer()
			}
		})
	}
}
