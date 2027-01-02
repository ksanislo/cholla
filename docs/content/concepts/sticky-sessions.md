# Sticky Sessions

> :memo: **Default Configuration**
> ```yaml
> proxy:
>   sticky_sessions:
>     enabled: true
>     idle_ttl_seconds: 14400
>     key_sources: ["conversation", "session_header"]
> ```
> Sticky sessions are on with the `priority` balancer, which is the default. With another one in your config, set `enabled: true` under `proxy.sticky_sessions`.
>
> **Environment Variable**: `OLLA_PROXY_STICKY_SESSIONS_ENABLED`

Sticky sessions route repeat turns in a multi-turn conversation to the same backend endpoint, maximising KV-cache reuse across turns. The feature wraps the configured load balancer as a decorator. The underlying strategy (priority, round-robin, least-connections) is unchanged for new sessions and fallback cases.

## Why sticky sessions

Modern LLM backends maintain a KV-cache for the token sequence they have already processed. When the next turn of a conversation lands on the **same** backend, the backend can skip re-ingesting the full context and jump straight to generating new tokens. For long conversations this produces a substantial reduction in both time-to-first-token and compute cost; the benefit scales with context length.

Without affinity, a load balancer may distribute turn N and turn N+1 to different backends. The receiving backend for turn N+1 has a cold cache and must process the entire prompt from scratch. For workloads with short prompts or single-turn completions this overhead is negligible; for chat-style applications with growing context it compounds with every turn.

## How it works

On each request, Olla computes a **session key** from one of the configured key sources (see [Key sources](#key-sources) below). The key is looked up in an in-memory LRU/TTL store:

- **Hit**: the pinned backend is still routable; the request is sent there and the TTL is refreshed.
- **Miss**: no entry exists; the request is forwarded to the underlying balancer, and the selected backend is stored.
- **Repin**: an entry exists but the pinned backend is no longer routable; the underlying balancer selects a new backend and the entry is overwritten.
- **Disabled**: no key source produced a usable key (e.g. no `X-Olla-Session-ID` header and no other sources configured); the request is passed through to the underlying balancer without recording anything.

```mermaid
sequenceDiagram
    participant C as Client
    participant O as Olla
    participant Store as Session Store
    participant B as Backend

    C->>O: POST /olla/proxy/... (turn N+1)
    O->>O: Derive session key
    O->>Store: Lookup key
    alt Cache hit (backend routable)
        Store-->>O: Pinned backend URL
        O->>B: Forward to pinned backend
        B-->>O: Response
        O-->>C: Response + X-Olla-Sticky-Session: hit
    else Cache miss / repin
        Store-->>O: No entry (or dead backend)
        O->>O: Delegate to underlying balancer
        O->>Store: Store key → selected backend
        O->>B: Forward to selected backend
        B-->>O: Response
        O-->>C: Response + X-Olla-Sticky-Session: miss
    end
```

## Key sources

The `key_sources` list is evaluated in order; the first source that produces a non-empty value wins. All keys are scoped to the model name so the same client talking to different models maintains independent session state. A [context size](model-ranking.md#context-size) after the name of a task does not count, so `coding-256` and `coding-512` are one conversation.

| Source | How the key is derived | When to prefer it | Caveats |
|---|---|---|---|
| `session_header` | 64-bit FNV-1a hash of the `X-Olla-Session-ID` request header, or of the [headers and body fields you name](#session-ids) | Explicit client opt-in; most reliable | Client must send the header consistently |
| `conversation` | Hash of the message history that chat clients resend every turn (see [below](#conversation-source)) | Multi-turn chat and agents with no client changes | Reads the whole request body; only APIs that resend a message list |
| `prefix_hash` | 64-bit FNV-1a hash of the first `prefix_hash_bytes` bytes of the `messages` JSON field | No client changes needed; best cache locality | Conversations with the same opening bytes share a session, so a long shared system prompt can pin every chat to one backend |
| `auth_header` | 64-bit FNV-1a hash of the `Authorization` header value | Per-user affinity without client changes | Breaks if the token rotates mid-conversation; unreliable with shared tokens |
| `ip` | Client IP address (extracted via `net.SplitHostPort`) | Simple deployments with no NAT | Unreliable behind NAT, load balancers, or Docker networking |

All header and token values are hashed before storage; plaintext secrets are never written to the session store.

The default is `conversation` and `session_header`, which find a chat by either. `prefix_hash` and `auth_header` put chats together that have nothing to do with each other, and `ip` is unreliable behind typical container networking. Adjust the list to suit your deployment.

### The `conversation` source {#conversation-source}

Chat clients resend the whole history each turn, so turn N+1 contains turn N's request plus a reply. Olla records which backend served each history, and finds it again on the next turn by looking for the longest recorded prefix that ends just before an assistant message.

- **New chats are not pinned together.** A request with no assistant message is never looked up, so chats that share a system prompt still spread by the underlying balancer.
- **With the [queue](queueing.md)**, a chat waits for its host while that is only full.
- **Pins survive outages.** They are not purged when a backend goes away. The backend is checked when the next turn arrives: if it is routable the chat stays, otherwise it moves once and stays on the new backend, unless the outage was [only a moment](#session-lifecycle).
- **What is compared:** roles, text, images, tool calls and tool results. System and developer messages, `cache_control`, thinking or reasoning content and the spelling of tool call identifiers are ignored, because clients change those between turns.
- **What is covered:** OpenAI chat completions, Anthropic Messages, Ollama `/api/chat`, and `/v1/responses` with a full `input` list. Requests using `previous_response_id`, `/v1/completions` and Ollama `/api/generate` fall through to the next source.

Limits: two live chats with an identical first message share a key until their second turn, so one of them may move once. A client that rewrites its early history (for example by compacting it) starts a new conversation as far as Olla can tell.

Each turn stores one small entry, so raise `max_sessions`, and use a longer `idle_ttl_seconds` if chats should survive a pause:

```yaml
proxy:
  sticky_sessions:
    enabled: true
    idle_ttl_seconds: 14400
    max_sessions: 100000
    key_sources:
      - "session_header"
      - "conversation"
```

### Session IDs clients already send {#session-ids}

Several coding tools send an ID of their own. Name where it is, and combine it with `conversation`:

```yaml
proxy:
  sticky_sessions:
    enabled: true
    key_sources: ["conversation", "session_header"]
    session_headers: ["X-Olla-Session-ID", "X-Session-Id", "X-Session-Affinity"]
    session_body_fields: ["prompt_cache_key"]
```

With both sources configured, a chat is found by its history or its ID and recorded under both, so it stays put when the client compacts its history or leaves out the ID. The source listed first wins if they disagree. Keep `conversation` first: a title or a subagent request often carries the main chat's ID, and then it follows that chat but cannot move it. IDs are kept apart per client and model.

## When the chat's host is full {#full-host}

With the [queue](queueing.md) enabled, a chat waits for its own host while that one is only full, because the host still has the chat in memory. It does not wait for ever: once another host with the model has a free place, the chat goes there as soon as it has waited about as long as reading it again would take. Olla assumes 1,500 tokens per second, and waits at least 5 and at most `max_wait_seconds` (default 60). The pin moves with the chat, and `X-Olla-Sticky-Session` says `repin`.

The new host is chosen by the usual rules, so it may have a lower priority. It must have a suitable model loaded: a move never loads one. If no such host is free, the chat waits on and takes the first place it can get. With `max_wait_seconds: 0` it moves only at the end of the queue's `max_wait`. A request from another Olla cannot wait here, so it goes to a free host at once.

## When a host fails a chat {#failure}

A host that answers a chat with a 5xx, an error event in the stream, or a connection break leaves that chat on a different host for the next ten minutes. This keeps a conversation away from a host that has proved unreliable, without waiting for health checks to mark it unhealthy. Both engines do it, in the one place where the retry handler settles an attempt, so the answer of either is judged the same way.

- **What counts as a failure**: a 5xx response, an error event in a streaming response, or a connection break before any answer text reaches the client. A 4xx is the client's fault and does not move the chat, and neither does an answer whose text has already gone to the client: the next turn is then a fresh question, not the same one sent twice.
- **Where the chat goes**: the next turn is routed to another host that has the model, chosen by the usual rules. If no other host that may take the request can serve it, the chat stays on the failed host: this never makes a request wait, or fail, that would have been served.
- **How long the exclusion lasts**: ten minutes from the failure. After that, the chat may return to the host if it is healthy again. It stays out for the whole ten minutes even once the chat has moved on: the host failed it, and the next turn is not a reason to try it again.
- **The `engine_crashed` exception**: when a host says the request itself brought its engine down (`error.code: engine_crashed`, or the words "engine stopped unexpectedly"), or that its own time for the request has run out (`ERR-10`), the chat stays on that host. Another host would only see the same.
- **Repeated failures across chats**: when three different chats fail on the same host within five minutes and none succeeds in between, Olla logs a warning once, naming the host and the last error it answered with, cut to 200 characters. This helps operators notice a host that is failing multiple conversations, not just one, and it says nothing about the host's health.
- **A linked gateway**: a peer is never left out as a whole for a failure of one of its hosts. It runs this same program and applies the rule to its own hosts, so the chat goes on through it.

The failure record is kept with the chat's pin, using the same LRU bounds and TTL as the session store. A chat with no key source configured has no pin and is not affected.

## Going back to a better host {#return}

A chat that began while the main host was away or full would otherwise stay on a smaller one for as long as it lasts. With the [queue](queueing.md) enabled, its next turn goes to a host with a higher `priority`, or of a [class](load-balancing.md) that comes before (`repin`) when that host is allowed for the request, has the model or a better suitable one loaded, and has a free place and enough context. This never loads a model.

- **Only if it pays.** When both hosts report their speed, as newer [Saguaros](../integrations/backend/saguaro.md) do, the chat moves if reading it again takes less time than its next ten turns would save, with 2,000 tokens read and 500 written per turn. When one does not, the priority alone decides. A host that already [has most of the chat in memory](#kept-chats) always gets it.
- **Not back and forth.** A chat that has changed its host stays there for at least five minutes, unless the host is lost or too full.
- **Always after a compaction.** When the client has shortened its history to less than 60% of the request before, or the host has little of the chat left, most of it has to be read again anyway. The chat then goes back whatever the speeds are and however recently it moved. A shorter request only counts as the same chat with `conversation` listed first: a session ID, key or address may belong to several chats of different lengths. How much the host has left counts either way.
- **Its old host is not given up before the new one answers.** If the better host refuses the request or cannot be reached, the chat goes on where it was.
- A host that the [task](model-ranking.md) lists in `prefer_hosts` keeps its chats.

`return_to_priority: false` turns this off, and on an endpoint it does so for the chats there, for example when that host is as fast as the main one. A chat on a host that [joined early](load-balancing.md#join-at-percent) goes back only when the others are well below its mark.

## When hosts say which chats they keep {#kept-chats}

A [Saguaro](../integrations/backend/saguaro.md#keeping-chats-on-one-host) can list the conversations it keeps, on the card, in RAM or in a file. Olla gives each conversation a name for that list, a hash that says nothing about its content. This works with the `conversation` and `session_header` sources.

- **After a restart of Olla**, or when a pin has expired, a chat goes back to the host that has it on the card or in RAM (`X-Olla-Sticky-Session: hit`). If several do, the one with the most of it wins. Olla itself stores no chats on disk. A turn that comes before a healthy host has sent its first list waits for that, 3 seconds at most. Together such turns may hold 64 MiB of requests in memory, and any above that go on at once. New chats do not wait, and no host is waited for again later.
- **A chat only kept in a file** decides between hosts that are otherwise equal, but does not outweigh their priority.
- **When the host has dropped the chat**, or was restarted since, the pin no longer counts. The next turn goes wherever a new chat would (`miss`), because every host would have to read it from the start.
- **When a host has to be emptied for another model**, Olla first looks at how long hosts have been idle and how fast they load, then takes the one that loses the fewest tokens of chats used within the last hour.

## Session lifecycle and eviction {#session-lifecycle}

Sessions do not live forever. Three mechanisms remove them:

**Sliding TTL**: every cache hit refreshes the expiry timer. A session that goes idle for longer than `idle_ttl_seconds` is expired automatically. Active conversations are never interrupted mid-session.

**LRU eviction**: when the store reaches `max_sessions`, the least-recently-used entry is evicted to make room. Under normal load this should never occur; it acts as a safety cap to bound memory usage.

**Health-based purge**: when a backend is out of use and a second health check in a row has failed, every session entry pointing to it is deleted without waiting for TTL. The next request for that session falls through to the underlying balancer. Pins from the `conversation` source are kept.

**A shorter outage** ends no session, whatever the source. A chat that has a turn meanwhile gets it from another backend. If its own is back before a second check has failed, the chat returns to it, because that still has the history but for this turn. It does not if the backend reports its loaded models and the chat's is not among them, or if it says that it was started since.

!!! note "Busy endpoints are not purged"
    A backend in the **Busy** state is still considered routable (`IsRoutable() == true`). Sticky sessions are preserved through Busy transitions; the backend is overloaded but still serving. Only checks that leave it in a non-routable state (Unhealthy, Offline, ConfigError, RateLimited), or that go unanswered, count as failed.

```mermaid
stateDiagram-v2
    [*] --> Active: First request (miss)
    Active --> Active: Subsequent requests (hit, TTL refreshed)
    Active --> Expired: Idle longer than idle_ttl_seconds
    Active --> Purged: Backend stays unhealthy
    Active --> Evicted: LRU cap (max_sessions) reached
    Expired --> [*]
    Purged --> [*]
    Evicted --> [*]
```

## Response headers

Olla writes three response headers so clients and operators can observe affinity decisions:

| Header | Values | Meaning |
|---|---|---|
| `X-Olla-Sticky-Session` | `hit` / `miss` / `repin` / `disabled` | Outcome of the affinity lookup for this request |
| `X-Olla-Sticky-Key-Source` | `session_header` / `conversation` / `prefix_hash` / `auth_header` / `ip` / `none` | Which key source was used (absent when outcome is `disabled`) |
| `X-Olla-Session-ID` | _(echoed from request)_ | Present in the response only when the client sent `X-Olla-Session-ID`; lets stateless clients confirm the header was received |

Example: first request (miss), client provides explicit session ID:

```bash
curl -i -X POST http://localhost:40114/olla/proxy/api/chat \
  -H "X-Olla-Session-ID: conv-abc123" \
  -H "Content-Type: application/json" \
  -d '{"model":"llama3.2","messages":[{"role":"user","content":"Hello"}]}'
```

```http
HTTP/1.1 200 OK
X-Olla-Endpoint: gpu-server-1
X-Olla-Sticky-Session: miss
X-Olla-Sticky-Key-Source: session_header
X-Olla-Session-ID: conv-abc123
```

Subsequent request (hit):

```http
HTTP/1.1 200 OK
X-Olla-Endpoint: gpu-server-1
X-Olla-Sticky-Session: hit
X-Olla-Sticky-Key-Source: session_header
X-Olla-Session-ID: conv-abc123
```

## Configuration

All fields live under `proxy.sticky_sessions`:

```yaml
proxy:
  sticky_sessions:
    enabled: true

    idle_ttl_seconds: 14400       # sliding TTL in seconds; 0 = sessions never expire by TTL
                                # (not recommended, sessions accumulate until LRU eviction)

    max_sessions: 10000         # LRU capacity; oldest entries are evicted when full

    max_wait_seconds: 60        # with the queue: longest wait for a full host while another is free

    return_to_priority: true    # with the queue: go back to a host with a higher priority

    key_sources:                # ordered cascade, first match wins
      - "conversation"          # resent message history
      - "session_header"        # X-Olla-Session-ID header (explicit client opt-in)
      # - "prefix_hash"         # hash of first N bytes of messages JSON
      # - "auth_header"         # hash of Authorization header (per-user affinity)
      # - "ip"                  # client IP, opt-in; unreliable behind NAT/Docker

    prefix_hash_bytes: 512      # bytes of the messages field to hash for prefix_hash source;
                                # larger values reduce false collisions at a small CPU cost
```

The only env var exposed for this feature is `OLLA_PROXY_STICKY_SESSIONS_ENABLED` (boolean). The remaining fields are configuration-file only.

## Observability

### Stats endpoint

```bash
curl http://localhost:40114/internal/stats/sticky
```

When sticky sessions are **enabled**:

```json
{
  "enabled": true,
  "active_sessions": 142,
  "insertions": 1500,
  "hits": 9231,
  "misses": 1500,
  "evictions": 0,
  "max_sessions": 10000,
  "idle_ttl_seconds": 600
}
```

When sticky sessions are **disabled** (stable shape for scripting):

```json
{
  "enabled": false
}
```

Scripts should branch on the `enabled` field; the endpoint always returns `200 OK` regardless of whether the feature is active.

## When NOT to use sticky sessions

Sticky sessions trade load distribution for cache locality. They are not always the right choice:

- **Stateless or single-turn workloads**: embeddings, one-shot completions, and batch jobs gain nothing from affinity; use the plain load balancer.
- **Model-routing-dominated traffic**: if requests are already hard-routed to specific endpoints by model routing, the sticky wrapper adds overhead with no benefit.
- **Very small deployments**: two endpoints with priority load balancing already behave predictably; adding stickiness is unnecessary complexity.
- **Homogeneous short-prompt workloads**: when prompts are short and vary widely, KV-cache hit rates on the backend are already low; affinity provides little gain and reduces load distribution.
- **Deployments with aggressive autoscaling**: if backends are added and removed frequently, sessions will repin often and the affinity benefit is diluted.

## Developer notes

**Decorator pattern**: `StickySessionWrapper` in `internal/adapter/balancer/sticky.go` wraps any `domain.EndpointSelector` implementation. No factory or registry changes are needed to add a new inner balancer; the wrapper is applied in `ProxyServiceWrapper.applyStickySessions()` inside `internal/app/services/proxy.go`.

**Hashing**: 64-bit FNV-1a (`hash/fnv`) is used for all key derivation except the `conversation` source, which uses a running SHA-256 so each message boundary yields a key in one pass. FNV-1a is non-cryptographic and intended only as a compact routing hint; collisions are acceptable (two different sessions occasionally land on the same backend). Do not use these keys as security tokens.

**Import cycle avoidance**: `StickyOutcome` is defined in `internal/core/domain/routing.go` rather than in `internal/adapter/balancer/sticky.go`. This allows `internal/adapter/proxy/core` (the proxy engine shared layer) to read the outcome and write response headers without importing the balancer package, which would create a cycle.

**Purge wiring order**: `applyStickySessions()` assigns `s.stickyWrapper` and then immediately calls `s.discoverySvc.SetPurgeDeadEndpointsFn(s.PurgeDeadEndpoints)`. This ensures the write of `stickyWrapper` happens-before the health-checker goroutine can observe it via the purge callback. The registration happens inside `ProxyServiceWrapper.Start()`, not at construction time, to respect service startup ordering.

**Session store**: backed by `github.com/jellydator/ttlcache/v3` with `WithCapacity` (LRU) and `WithTTL` (sliding expiry). The `ttlcache.Get` call inside `Select` refreshes the TTL automatically on every hit.

Relevant source files: `internal/adapter/balancer/sticky.go`, `internal/core/domain/routing.go`, `internal/app/services/proxy.go`, `internal/app/services/discovery.go`, `internal/app/handlers/handler_proxy.go`, `internal/app/handlers/handler_stats_sticky.go`.

## See also

- [Load Balancing](load-balancing.md): underlying strategies that sticky sessions wrap
- [Health Checking](health-checking.md): health states and the routable concept
- [Configuration Reference](../configuration/reference.md#sticky-sessions): complete field reference

## Further Reading

- TensorFoundry's [What we found when we benchmarked Olla](https://tensorfoundry.io/blog/olla-performance-benchmarks) measures a 7.6x time-to-first-token improvement from sticky-session KV-cache affinity, for a 32k-token second turn routed across two backends - not a blanket figure across workloads.
