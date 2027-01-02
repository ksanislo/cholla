package balancer

import (
	"context"
	"hash/fnv"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/tidwall/gjson"
)

// StickyOutcome is the domain type; alias it here for callers that import
// this package directly (e.g. handler layer). The canonical definition lives in
// core/domain so that adapter/proxy/core can read it without a cycle.
type StickyOutcome = domain.StickyOutcome

const (
	stickySourceSessionHeader = "session_header"
	stickySourcePrefixHash    = "prefix_hash"
	stickySourceAuthHeader    = "auth_header"
	stickySourceIP            = "ip"
)

// StickySessionWrapper is a decorator around any EndpointSelector that adds
// KV-cache affinity routing. It remembers which backend last handled a
// conversation (identified by a computed key) and steers subsequent turns
// to the same backend while it remains routable.
//
// TOCTOU on the session store is intentionally acceptable — both racing
// goroutines will select valid backends and the last writer wins, which
// converges quickly in practice.
type StickySessionWrapper struct {
	inner domain.EndpointSelector
	// observer is inner when it wants to know about requests a pin decided.
	observer pinObserver
	store    *ttlcache.Cache[string, pin]
	cfg      config.StickySessionConfig
	// lookupMisses counts multi-key lookups that found nothing; the store's own
	// metrics never see them.
	lookupMisses atomic.Uint64
}

// pin is where a conversation was last answered.
type pin struct {
	// moved is when the conversation last changed its backend, zero if it never did.
	moved time.Time
	// ended is when that answer was complete, 0 before that. It is nil when nobody notes it.
	ended *turnEnd
	// availability is that of the backend, nil if it is not known.
	availability *domain.Availability
	// left is where the conversation goes back to, if it was answered here only because that
	// backend was briefly out.
	left *leftPin
	// failed is the host that last failed this chat, and when. The chat avoids it for a while.
	failed *chatFailure
	url    string
	// model is only known when the request left a choice.
	model string
	// tags are the names under which the backend was told to keep the conversation.
	tags []string
	// prompt is what the conversation's last answer said of its own prompt, zero if nothing
	// was remembered. It goes on with the pin from turn to turn.
	prompt domain.ChatPrompt
	// length is that of the request, 0 if nobody noted it.
	length promptLength
	// degraded is set when model was not good enough for the request.
	degraded bool
}

// stillAt says whether a pin is still where an older copy of it had it. A repin or a settling
// answer by another turn of the conversation changes one of these, and then the older copy has
// nothing to say of where the conversation is.
func (p pin) stillAt(was pin) bool {
	return p.url == was.url && p.model == was.model && p.ended == was.ended &&
		p.moved.Equal(was.moved) && p.length == was.length && p.degraded == was.degraded && p.failed == was.failed
}

// chatFailure records that a host failed a chat, so the next turn goes elsewhere.
type chatFailure struct {
	at  time.Time
	url string
}

// failureCooldown is how long a chat avoids a host that failed it.
const failureCooldown = 10 * time.Minute

// leftPin is a pin whose backend went out of use at the given time.
type leftPin struct {
	at time.Time
	pin
}

// backAt says whether a conversation goes back to where it was before it was answered elsewhere.
// If not, wait is whether it may do so later.
func (s *StickySessionWrapper) backAt(ctx context.Context, left *leftPin, affinity domain.StickyAffinity, endpoints []*domain.Endpoint) (back, wait bool) {
	switch {
	case left.availability.GoneSince(left.at):
		return false, false
	case left.availability.BrieflyOut():
		return false, true
	}
	i := slices.IndexFunc(endpoints, func(e *domain.Endpoint) bool { return e.URLString == left.url })
	if i < 0 || hasDropped(left.pin, affinity, endpoints) {
		return false, false
	}
	// A backend that was started anew has nothing left of the conversation.
	if state := left.availability.Report(); state != nil && state.StartedAt.After(left.at) {
		return false, false
	}
	if s.observer == nil {
		return true, false
	}
	loaded, known := s.observer.stillLoaded(ctx, endpoints[i], left.at)
	return loaded, !known
}

// turnEnd is a time in Unix nanoseconds, for one goroutine to set and others to read.
type turnEnd struct{ at atomic.Int64 }

func (e *turnEnd) note() {
	if e != nil {
		e.at.Store(time.Now().UnixNano())
	}
}

// pinObserver is implemented by selectors whose later choices depend on where pinned
// requests went.
type pinObserver interface {
	ObservePinned(ctx context.Context, endpoint *domain.Endpoint)
	// mayStay is false when the conversation had better move, although endpoint is up.
	mayStay(ctx context.Context, endpoint *domain.Endpoint) bool
	stillLoaded(ctx context.Context, endpoint *domain.Endpoint, then time.Time) (loaded, known bool)
}

// NewStickySessionWrapper wraps inner with sticky session affinity using cfg.
// Call Start() after construction and Stop() on shutdown.
func NewStickySessionWrapper(inner domain.EndpointSelector, cfg config.StickySessionConfig) *StickySessionWrapper {
	idleTTL := time.Duration(cfg.IdleTTLSeconds) * time.Second

	if cfg.IdleTTLSeconds <= 0 {
		// ttlcache treats a zero TTL as no expiration — sessions accumulate until
		// capacity pressure forces eviction. Warn so operators notice the config.
		slog.Warn("sticky sessions TTL is zero — sessions will never expire by TTL")
	}

	store := ttlcache.New[string, pin](
		ttlcache.WithTTL[string, pin](idleTTL),
		ttlcache.WithCapacity[string, pin](cfg.MaxSessions),
	)

	observer, _ := inner.(pinObserver)
	return &StickySessionWrapper{
		inner:    inner,
		observer: observer,
		store:    store,
		cfg:      cfg,
	}
}

// Start launches the ttlcache background goroutine that handles TTL expiry and
// capacity-based eviction. Must be called before the wrapper is used for routing.
func (s *StickySessionWrapper) Start() {
	go s.store.Start()
}

// Stop shuts down the ttlcache background goroutine. Safe to call multiple times.
func (s *StickySessionWrapper) Stop() {
	s.store.Stop()
}

// Name returns a descriptive name that composes the inner balancer name.
func (s *StickySessionWrapper) Name() string {
	return "sticky(" + s.inner.Name() + ")"
}

// IncrementConnections delegates to the inner selector.
func (s *StickySessionWrapper) IncrementConnections(endpoint *domain.Endpoint) {
	s.inner.IncrementConnections(endpoint)
}

// DecrementConnections delegates to the inner selector.
func (s *StickySessionWrapper) DecrementConnections(endpoint *domain.Endpoint) {
	s.inner.DecrementConnections(endpoint)
}

// Select routes the request to the pinned backend when the affinity key is present
// and the backend is still routable. On a miss or dead-backend, it delegates to
// the inner selector and pins the newly chosen backend for next time.
func (s *StickySessionWrapper) Select(ctx context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	ctx = namedFirst(ctx)
	outcome, _ := constants.GetStickyOutcome(ctx)

	affinity := constants.GetStickyAffinity(ctx)
	key, source := affinity.Key, affinity.Source

	if key == "" {
		// No affinity key — pass through transparently.
		if outcome != nil {
			outcome.Result = "disabled"
			outcome.Source = "none"
		}
		return s.inner.Select(ctx, endpoints)
	}

	pinned := s.homeOf(ctx, affinity, endpoints)
	if pinned.source != "" {
		source = pinned.source
	}
	if hit := s.tryHit(ctx, affinity, pinned, endpoints, source, outcome); hit != nil {
		return hit, nil
	}

	chosen, err := s.inner.Select(ctx, s.candidatesFor(ctx, affinity, pinned, endpoints))
	if err != nil {
		return nil, err
	}

	// Record the affinity mapping for future turns.
	s.pin(ctx, affinity, pinned.next(chosen))

	if outcome != nil {
		// tryHit refused the pinned host, so any choice is a repin, even the same one: that
		// is what the header said before a chat could be left by a failure of its host.
		outcome.Result = "miss"
		if pinned.url != "" {
			outcome.Result = "repin"
		}
		outcome.Source = source
	}

	return chosen, nil
}

// tryHit returns the pinned endpoint when it is still a valid sticky hit, or nil.
// It records the pin and outcome on a hit.
func (s *StickySessionWrapper) tryHit(ctx context.Context, affinity domain.StickyAffinity, pinned chatHome, endpoints []*domain.Endpoint, source string, outcome *StickyOutcome) *domain.Endpoint {
	if pinned.url == "" {
		return nil
	}
	pinnedURL := pinned.url
	for _, ep := range endpoints {
		if ep.Status.IsRoutable() && ep.URLString == pinnedURL && (s.observer == nil || s.observer.mayStay(ctx, ep)) {
			// A host that failed the chat is left out for a while, as long as another
			// can serve it. engine_crashed never reaches here: the caller does not note it.
			if pinned.pin.failed.recent(time.Now()) && pinned.pin.failed.url == ep.URLString {
				// Not here: the loop goes on only to find that there is no other copy of
				// this host, so the caller picks among the rest.
				break
			}
			if s.observer != nil {
				s.observer.ObservePinned(ctx, ep)
			}
			if affinity.Lookup != nil || pinned.restored || pinned.decided || pinned.model != modelPicked(ctx, pinnedURL) {
				s.pin(ctx, affinity, pinned.next(ep))
			}
			if outcome != nil {
				outcome.Result = "hit"
				outcome.Source = source
			}
			return ep
		}
	}
	return nil
}

// candidatesFor returns the endpoints the inner selector should consider. A chat leaves the
// host that failed it, but only while another of the hosts that may take this request can serve
// it. With none, it goes there as before: this rule must never make a request wait, or fail,
// that would have been served.
func (s *StickySessionWrapper) candidatesFor(ctx context.Context, affinity domain.StickyAffinity, pinned chatHome, endpoints []*domain.Endpoint) []*domain.Endpoint {
	failed := pinned.pin.failed
	if pinned.url == "" && affinity.Key != "" && s.store.Has(affinity.Key) {
		// The first question of a chat, asked again after its host failed it, has no answer
		// to be found by. Only the note is read from its own key: a new chat that begins with
		// the same words is under that key too, and must not go where the other one is.
		if item := s.store.Get(affinity.Key, ttlcache.WithDisableTouchOnHit[string, pin]()); item != nil {
			failed = item.Value().failed
		}
	}
	if !failed.recent(time.Now()) {
		return endpoints
	}
	others := withoutURL(endpoints, failed.url)
	if len(domain.AcceptingRequests(others, func(endpoint *domain.Endpoint) []string {
		return modelCandidates(ctx, endpoint)
	})) == 0 {
		return endpoints
	}
	return others
}

// pin records to under every key the conversation may be looked for next time, and adds
// what the request says.
func (s *StickySessionWrapper) pin(ctx context.Context, affinity domain.StickyAffinity, to pin) {
	to.model, to.tags = modelPicked(ctx, to.url), affinity.Tags
	if choice := constants.GetModelChoice(ctx); choice != nil {
		to.degraded = choice.Degraded(to.model) != ""
	}
	s.store.Set(affinity.Key, to, ttlcache.DefaultTTL)
	if affinity.Also != "" {
		s.store.Set(affinity.Also, to, ttlcache.DefaultTTL)
	}
}

func modelPicked(ctx context.Context, url string) string {
	if choice := constants.GetModelChoice(ctx); choice != nil {
		model, _ := choice.Model(url)
		return model
	}
	return ""
}

// keepModel prefers the model that a conversation has had so far, when its request leaves a
// choice and it cannot stay where it was.
func keepModel(ctx context.Context, model string) {
	if choice := constants.GetModelChoice(ctx); choice != nil && model != "" {
		choice.Keep(model)
	}
}

// findPin returns the most specific recorded pin for a request, or nil.
func (s *StickySessionWrapper) findPin(affinity domain.StickyAffinity) *ttlcache.Item[string, pin] {
	if affinity.Lookup == nil {
		// ttlcache.Get refreshes the sliding TTL automatically.
		return s.store.Get(affinity.Key)
	}
	for _, key := range affinity.Lookup {
		// Has first: Get counts a miss per probe, and a long history probes many
		// keys, which would make the reported hit rate meaningless.
		if !s.store.Has(key) {
			continue
		}
		if item := s.store.Get(key); item != nil {
			return item
		}
	}
	s.lookupMisses.Add(1)
	return nil
}

// PinnedModel returns the model that a request's conversation has had so far, or nothing if
// that is not known or was not good enough.
func (s *StickySessionWrapper) PinnedModel(ctx context.Context) string {
	affinity := constants.GetStickyAffinity(ctx)
	if affinity.Key == "" {
		return ""
	}
	if item := s.findPin(affinity); item != nil && !item.Value().degraded {
		return item.Value().model
	}
	return ""
}

// settle records that a request whose conversation was at home went to chosen, for requests
// that did not go through Select. length is that of the request.
// The caller notes the end of the turn in ended, which may be nil. If chosen does not take
// the request, undo puts the conversation back where it was; it is nil unless it moved.
func (s *StickySessionWrapper) settle(ctx context.Context, home chatHome, chosen *domain.Endpoint, length promptLength) (ended *turnEnd, undo func()) {
	affinity := constants.GetStickyAffinity(ctx)
	result, source := "disabled", home.source
	switch {
	case affinity.Key == "":
		source = "none"
	case home.url == chosen.URLString:
		result = "hit"
	case home.url == "":
		result = "miss"
	default:
		result = "repin"
	}
	if affinity.Key != "" {
		ended = &turnEnd{}
		if result == "repin" {
			undo = s.undoPin(affinity, ended)
		}
		to := home.next(chosen)
		to.ended, to.length = ended, length
		s.pin(ctx, affinity, to)
	}
	if outcome, _ := constants.GetStickyOutcome(ctx); outcome != nil {
		outcome.Result, outcome.Source = result, source
	}
	return ended, undo
}

// undoPin returns what puts back the pins that affinity's keys have now, as far as they are
// then still those of the turn with the given end.
func (s *StickySessionWrapper) undoPin(affinity domain.StickyAffinity, ended *turnEnd) func() {
	type entry struct {
		key  string
		was  pin
		were bool
	}
	var before []entry
	for _, key := range []string{affinity.Key, affinity.Also} {
		if key == "" {
			continue
		}
		e := entry{key: key}
		if item := s.store.Get(key); item != nil {
			e.was, e.were = item.Value(), true
		}
		before = append(before, e)
	}
	return func() {
		for _, e := range before {
			if item := s.store.Get(e.key); item == nil || item.Value().ended != ended {
				continue // another request of the conversation has settled since
			}
			if e.were {
				s.store.Set(e.key, e.was, ttlcache.DefaultTTL)
			} else {
				s.store.Delete(e.key)
			}
		}
	}
}

// unpin lets the conversation's next request go anywhere.
func (s *StickySessionWrapper) unpin(affinity domain.StickyAffinity) {
	for _, key := range append([]string{affinity.Key, affinity.Also}, affinity.Lookup...) {
		s.store.Delete(key)
	}
}

// NoteFailure records that endpoint failed the chat in ctx. The next turn of that chat
// avoids the endpoint for failureCooldown, as long as another host can serve it.
func (s *StickySessionWrapper) NoteFailure(ctx context.Context, endpoint *domain.Endpoint) {
	affinity := constants.GetStickyAffinity(ctx)
	if affinity.Key == "" || endpoint == nil {
		return
	}
	failed := &chatFailure{url: endpoint.URLString, at: time.Now()}
	// Under every key that the next turn may look the conversation up by. Each pin keeps the rest
	// of what it says: a key of the chat's beginning can be that of another chat as well, and that
	// one must not be sent where this one was.
	for _, key := range append([]string{affinity.Key, affinity.Also}, affinity.Lookup...) {
		if key != "" {
			s.changePin(key, func(to *pin) { to.failed = failed })
		}
	}
}

// recent reports whether the failure is one that the chat still avoids its host for.
func (f *chatFailure) recent(now time.Time) bool {
	return f != nil && now.Sub(f.at) < failureCooldown
}

// withoutURL returns endpoints that do not have the given URL.
func withoutURL(endpoints []*domain.Endpoint, url string) []*domain.Endpoint {
	result := make([]*domain.Endpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		if ep.URLString != url {
			result = append(result, ep)
		}
	}
	return result
}

// PurgeDeadEndpoints removes session entries that point to backends missing from
// alive. Callers can invoke this periodically (e.g. on health-check updates) to
// reclaim store capacity proactively.
//
// Conversation pins are kept: an outage must not scatter every chat on a
// backend that is healthy again before their next turn. Select ignores a pin whose
// backend is not routable, so a stale one is harmless.
func (s *StickySessionWrapper) PurgeDeadEndpoints(alive []*domain.Endpoint) {
	urls := make(map[string]struct{}, len(alive))
	for _, ep := range alive {
		urls[ep.URLString] = struct{}{}
	}

	s.store.Range(func(item *ttlcache.Item[string, pin]) bool {
		if _, ok := urls[item.Value().url]; !ok && !strings.HasPrefix(item.Key(), conversationKeyPrefix) {
			s.store.Delete(item.Key())
		}
		return true
	})
}

// ComputeStickyKey derives an affinity key for this request using the configured
// key_sources cascade. The key is model-scoped so the same client talking to
// different models does not cross-contaminate their session state.
//
// Returns ("", "") when no source produces a usable key.
// Exported so handlers can compute the key before invoking the balancer.
func ComputeStickyKey(r *http.Request, modelName string, cfg config.StickySessionConfig, body []byte) (key, source string) {
	affinity := ComputeStickyAffinity(r, modelName, cfg, body)
	return affinity.Key, affinity.Source
}

// ComputeStickyAffinity is ComputeStickyKey plus the keys an existing pin may be
// recorded under, for sources whose key changes as the conversation grows.
func ComputeStickyAffinity(r *http.Request, modelName string, cfg config.StickySessionConfig, body []byte) domain.StickyAffinity {
	affinity := computeAffinity(r, modelName, cfg, body)
	if affinity.Source == StickySourceConversation || affinity.Source == stickySourceSessionHeader {
		// The other sources stand for a client or a prompt rather than for one chat.
		affinity.Tags = tagsOf(affinity.Key, affinity.Also)
	}
	return affinity
}

func computeAffinity(r *http.Request, modelName string, cfg config.StickySessionConfig, body []byte) domain.StickyAffinity {
	combined := combinesSession(cfg)
	for _, src := range cfg.KeySources {
		var k, s string
		switch src {
		case StickySourceConversation:
			affinity, ok := conversationAffinity(r, body, modelName)
			if combined {
				affinity, ok = withSession(affinity, ok, r, modelName, cfg, body)
			}
			if ok {
				return affinity
			}
		case stickySourceSessionHeader:
			if combined {
				affinity, ok := conversationAffinity(r, body, modelName)
				if affinity, ok = withSession(affinity, ok, r, modelName, cfg, body); ok {
					return affinity
				}
				continue
			}
			k, s = stickyKeyFromSession(r, modelName, cfg, body)
		case stickySourcePrefixHash:
			k, s = stickyKeyFromPrefixHash(body, modelName, cfg.PrefixHashBytes)
		case stickySourceAuthHeader:
			k, s = stickyKeyFromAuthHeader(r, modelName)
		case stickySourceIP:
			k, s = stickyKeyFromIP(r, modelName)
		}
		if k != "" {
			return domain.StickyAffinity{Key: k, Source: s}
		}
	}

	return domain.StickyAffinity{}
}

// combinesSession reports whether a chat is recognised by its history and its session ID
// together, which is when both sources are configured.
func combinesSession(cfg config.StickySessionConfig) bool {
	return slices.Contains(cfg.KeySources, StickySourceConversation) && slices.Contains(cfg.KeySources, stickySourceSessionHeader)
}

// withSession adds the request's session ID, if it has one, to what its history gives. A
// pin is then found by either and recorded under both, so a chat stays put although a
// client compacts its history or leaves out the ID. The source configured first wins when
// they disagree: a title or a subagent's request may carry the ID of the main chat, and
// with the history first such a request follows that chat without being able to move it.
func withSession(affinity domain.StickyAffinity, hasHistory bool, r *http.Request, modelName string, cfg config.StickySessionConfig, body []byte) (domain.StickyAffinity, bool) {
	key, source := stickyKeyFromSession(r, modelName, cfg, body)
	switch {
	case key == "":
		return affinity, hasHistory
	case !hasHistory:
		return domain.StickyAffinity{Key: key, Source: source}, true
	}
	if slices.Index(cfg.KeySources, stickySourceSessionHeader) < slices.Index(cfg.KeySources, StickySourceConversation) {
		affinity.Lookup, affinity.AlsoFirst = append([]string{key}, affinity.Lookup...), true
	} else {
		affinity.Lookup = append(affinity.Lookup, key)
	}
	affinity.Also, affinity.AlsoSource = key, source
	return affinity, true
}

// NeedsFullBody reports whether deriving this request's affinity needs the whole
// body. Reading it is skipped when an earlier source already answers.
func NeedsFullBody(r *http.Request, cfg config.StickySessionConfig) bool {
	for _, src := range cfg.KeySources {
		switch src {
		case StickySourceConversation:
			return true
		case stickySourceSessionHeader:
			if combinesSession(cfg) {
				return true
			}
			if sessionFromHeaders(r, cfg) != "" {
				return false
			}
			if len(cfg.SessionBodyFields) > 0 {
				return true
			}
		case stickySourceAuthHeader:
			if r.Header.Get(constants.HeaderAuthorization) != "" {
				return false
			}
		case stickySourceIP:
			if r.RemoteAddr != "" {
				return false
			}
		}
	}
	return false
}

// UnknownKeySources returns configured sources that do not exist. They are skipped
// at request time, so without a warning a typo silently disables affinity.
func UnknownKeySources(cfg config.StickySessionConfig) []string {
	var unknown []string
	for _, src := range cfg.KeySources {
		switch src {
		case StickySourceConversation, stickySourceSessionHeader, stickySourcePrefixHash, stickySourceAuthHeader, stickySourceIP:
		default:
			unknown = append(unknown, src)
		}
	}
	return unknown
}

func sessionFromHeaders(r *http.Request, cfg config.StickySessionConfig) string {
	if len(cfg.SessionHeaders) == 0 {
		return r.Header.Get(constants.HeaderXOllaSessionID)
	}
	for _, name := range cfg.SessionHeaders {
		if v := r.Header.Get(name); v != "" {
			return v
		}
	}
	return ""
}

// stickyKeyFromSession hashes the client's session ID with FNV-64a so that unbounded
// client-supplied strings do not inflate cache key memory. Where it was found is not part
// of the key: some clients send the same ID in several places, and not always in all.
func stickyKeyFromSession(r *http.Request, modelName string, cfg config.StickySessionConfig, body []byte) (string, string) {
	v := sessionFromHeaders(r, cfg)
	for _, field := range cfg.SessionBodyFields {
		if v != "" {
			break
		}
		if found := gjson.GetBytes(body, field); found.Type == gjson.String {
			v = found.Str
		}
	}
	if v == "" {
		return "", ""
	}
	h := fnv.New64a()
	h.Write([]byte(v))
	return uint64ToHex(h.Sum64()) + ":" + modelName, stickySourceSessionHeader
}

// stickyKeyFromPrefixHash hashes the first prefixBytes bytes of the messages
// JSON array so requests with identical conversation prefixes are routed together.
// Falls back to the legacy completions "prompt" field so non-chat endpoints
// (e.g. /v1/completions, llamaswap-style passthroughs) also produce a key.
func stickyKeyFromPrefixHash(body []byte, modelName string, prefixBytes int) (string, string) {
	if len(body) == 0 {
		return "", ""
	}
	raw := gjson.GetBytes(body, "messages").Raw
	if raw == "" || raw == "[]" || raw == "null" {
		raw = gjson.GetBytes(body, "prompt").Raw
	}
	if raw == "" {
		return "", ""
	}
	limit := prefixBytes
	if limit <= 0 || limit > len(raw) {
		limit = len(raw)
	}
	h := fnv.New64a()
	h.Write([]byte(raw[:limit]))
	return strings.ReplaceAll(modelName, ":", "_") + ":" + uint64ToHex(h.Sum64()), stickySourcePrefixHash
}

// stickyKeyFromAuthHeader hashes the Authorization header value so that tokens
// are never stored in plaintext inside the session store.
func stickyKeyFromAuthHeader(r *http.Request, modelName string) (string, string) {
	v := r.Header.Get("Authorization")
	if v == "" {
		return "", ""
	}
	h := fnv.New64a()
	h.Write([]byte(v))
	return "auth:" + uint64ToHex(h.Sum64()) + ":" + modelName, stickySourceAuthHeader
}

// stickyKeyFromIP extracts the remote host using net.SplitHostPort, which
// handles bracketed IPv6 addresses correctly (strings.LastIndex cannot).
func stickyKeyFromIP(r *http.Request, modelName string) (string, string) {
	addr := r.RemoteAddr
	if addr == "" {
		return "", ""
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// Bare address with no port — use as-is.
		host = addr
	}
	if host == "" {
		return "", ""
	}
	return "ip:" + host + ":" + modelName, stickySourceIP
}

// StickyStats holds a point-in-time snapshot of sticky session activity.
type StickyStats struct {
	Enabled        bool   `json:"enabled"`
	ActiveSessions int    `json:"active_sessions"`
	Insertions     uint64 `json:"insertions"`
	Hits           uint64 `json:"hits"`
	Misses         uint64 `json:"misses"`
	Evictions      uint64 `json:"evictions"`
	MaxSessions    uint64 `json:"max_sessions"`
	IdleTTLSeconds int    `json:"idle_ttl_seconds"`
}

// Stats returns a point-in-time snapshot of the session store metrics.
func (s *StickySessionWrapper) Stats() StickyStats {
	m := s.store.Metrics()
	return StickyStats{
		Enabled:        true,
		ActiveSessions: s.store.Len(),
		Insertions:     m.Insertions,
		Hits:           m.Hits,
		Misses:         m.Misses + s.lookupMisses.Load(),
		Evictions:      m.Evictions,
		MaxSessions:    s.cfg.MaxSessions,
		IdleTTLSeconds: s.cfg.IdleTTLSeconds,
	}
}

// uint64ToHex converts a uint64 to a hex string without importing fmt (avoids allocation).
func uint64ToHex(v uint64) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		buf[i] = digits[v&0xf]
		v >>= 4
	}
	return string(buf)
}
