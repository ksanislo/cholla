---
title: Configuration Reference - Complete Olla Setup Guide
description: Complete configuration reference for Olla LLM proxy. Server settings, proxy engines, endpoints, load balancing, rate limits, and environment variables.
keywords: olla configuration, yaml config, proxy settings, load balancer config, rate limiting, endpoint configuration, environment variables
---

# Configuration Reference

Complete reference for all Olla configuration options.

> :memo: **Default Configuration**
> ```yaml
> server:
>   host: "localhost"
>   port: 40114
> 
> proxy:
>   engine: "olla"
>   load_balancer: "priority"
>   # and more that works together, see below
> 
> discovery:
>   model_discovery:
>     enabled: true
>     interval: 1m
> 
> logging:
>   level: "info"
>   format: "json"
> ```
> **Minimal Setup**: Olla starts with sensible defaults - just run `olla` and it works!
> 
> **Environment Variables**: A curated set of settings support `OLLA_` env var overrides (e.g., `OLLA_SERVER_PORT=8080`). See [Environment Variables](#environment-variables) for the full list.

## Configuration Structure

```yaml
server:         # HTTP server configuration
proxy:          # Proxy engine settings
discovery:      # Endpoint discovery
model_registry: # Model management
translators:    # API translation (e.g., Anthropic ↔ OpenAI)
clients:        # Olla users and their keys
logging:        # Logging configuration
engineering:    # Debug features
```

## Server Configuration

HTTP server and security settings.

### Basic Settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `host` | string | `"localhost"` | Network interface to bind. IPv6 literals may be written bare (`::`, `::1`) or bracketed (`[::]`) |
| `port` | int | `40114` | TCP port to listen on |
| `request_logging` | bool | `true` | Enable request logging |
| `root_routes` | bool | `true` | Also serve `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/models`, `/v1/messages` and `/health` without the `/olla/...` prefix. See [Replacing llama-swap](home-machine.md) |
| `require_clients` | bool | `false` | Refuse to start without [`clients`](clients.md), which would leave Olla open |

Example:

```yaml
server:
  host: "0.0.0.0"
  port: 40114
  request_logging: true
```

### Timeouts

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `read_timeout` | duration | `10m` | Time to read a request with its body. Headers have their own limit |
| `read_header_timeout` | duration | `10s` | Max time to read request headers. Protects against Slowloris attacks; unset defaults to 10s. |
| `write_timeout` | duration | `0s` | Response write timeout (must be 0 for streaming) |
| `idle_timeout` | duration | `0s` | Keep-alive timeout (0 = use read_timeout) |
| `shutdown_timeout` | duration | `2s` | How long running answers may go on at a stop. New connections wait for the end of it at a restart |

Example:

```yaml
server:
  read_timeout: 30s
  read_header_timeout: 10s
  write_timeout: 0s      # Required for streaming
  idle_timeout: 120s
  shutdown_timeout: 30s
```

### Request Limits

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `request_limits.max_body_size` | int64 | `104857600`, with `clients` `536870912` | Max request body (100 MB or 512 MB). Paths that need no body, such as `/internal/*`, `/version` and the model lists, take 8 KB at most |
| `request_limits.max_header_size` | int64 | `1048576` | Max header size (1MB) |

Example:

```yaml
server:
  request_limits:
    max_body_size: 52428800     # 50MB (typical production value)
    max_header_size: 524288     # 512KB
```

### Rate Limits {#rate-limiting}

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `rate_limits.global_requests_per_minute` | int | `1000`, with `clients` `0` | Limit across all clients combined (0 disables the global limit only) |
| `rate_limits.per_ip_requests_per_minute` | int | `100`, with `clients` `0` | Limit for each client IP (0 disables the per-IP limit only) |
| `rate_limits.health_requests_per_minute` | int | `1000` | Not applied: health endpoints are not rate limited |
| `rate_limits.burst_size` | int | `50` | Token bucket burst size |
| `rate_limits.cleanup_interval` | duration | `5m` | Rate limiter cleanup |
| `rate_limits.trust_proxy_headers` | bool | `false` | Trust X-Forwarded-For |
| `rate_limits.trusted_proxy_cidrs` | []string | `["127.0.0.0/8","10.0.0.0/8","172.16.0.0/12","192.168.0.0/16"]` | Trusted proxy CIDRs |

Rate limits apply to proxied requests and to the Anthropic translator routes:

| Rate limited | Not rate limited |
|--------------|------------------|
| `/olla/proxy/` | `/internal/*` (health, status, stats, process, metrics) and `/version` |
| Requests forwarded to a backend through the provider prefixes, such as `/olla/ollama/`, `/olla/vllm/` and `/olla/openai/` | `/olla/models` and `/olla/models/{id}` |
| Ollama `GET /olla/ollama/api/ps` | Model listings Olla builds itself, such as `/olla/proxy/v1/models` and the provider `/v1/models` routes |
| `/olla/anthropic/v1/messages`, `/olla/anthropic/v1/messages/count_tokens` and `/olla/anthropic/v1/models` | `/olla/ollama/api/show` and the unsupported Ollama model-management stubs (`pull`, `push`, `create`, `copy`, `delete`) |

The request size limits cover the same routes. A translator registered later is covered the same way, and translator routes answer a rejection in the translator's own error format. See [Rate Limit Best Practices](practices/rate-limits.md) for sizing.

The global and per-IP limits are independent. Setting one to `0` turns off only that limit; the other keeps applying, so to disable rate limiting entirely set both to `0`. A request is checked against its client's per-IP limit first, and only a request that passes it counts against the global limit, so one client over its own limit cannot use up the global allowance and starve the others. A request rejected by the global limit returns `429` with `X-RateLimit-Limit` set to the global value and a `Retry-After` based on when the global bucket refills.

Example:

```yaml
server:
  rate_limits:
    global_requests_per_minute: 10000
    per_ip_requests_per_minute: 100
    health_requests_per_minute: 5000
    burst_size: 50
    cleanup_interval: 5m
    trust_proxy_headers: true
    trusted_proxy_cidrs:
      - "10.0.0.0/8"
      - "172.16.0.0/12"
```

### CORS {#cors}

Cross-Origin Resource Sharing settings. Only relevant when browser clients (OpenWebUI, custom dashboards) connect directly to Olla. Disabled by default; non-browser clients (curl, SDKs, coding agents) are unaffected regardless of this setting.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `cors.enabled` | bool | `false` | Enable CORS middleware |
| `cors.allowed_origins` | []string | `["*"]` | Permitted origins. Must be explicit URLs when `allow_credentials` is `true` |
| `cors.allowed_methods` | []string | `["GET","POST","OPTIONS"]` | Permitted HTTP methods |
| `cors.allowed_headers` | []string | `["*"]` | Permitted request headers |
| `cors.exposed_headers` | []string | `[]` | Response headers exposed to browser JS. Empty = auto-expose full `X-Olla-*` set |
| `cors.allow_credentials` | bool | `false` | Send `Access-Control-Allow-Credentials: true` |
| `cors.max_age` | int | `300` | Preflight cache duration in seconds |

!!! warning "Credentials + wildcard origin"
    Setting `allow_credentials: true` with `allowed_origins: ["*"]` is forbidden by the CORS spec. Olla rejects this combination at startup with a fatal error. List explicit origins when credentials are required.

Example:

```yaml
server:
  cors:
    enabled: true
    allowed_origins:
      - "http://localhost:3000"
    allow_credentials: true
    max_age: 600
```

## Proxy Configuration

Proxy engine and request handling settings.

### Basic Settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `engine` | string | `"olla"` | Proxy engine (`olla` or `sherpa`; `sherpa` is in maintenance mode) |
| `profile` | string | `"auto"` | Proxy profile (`auto`, `streaming`, `standard`) |
| `load_balancer` | string | `"priority"` | Load balancer strategy (`round-robin`, `least-connections`, `priority`) |

Example:

```yaml
proxy:
  engine: "olla"
  profile: "auto"
  load_balancer: "priority"
```

### Defaults That Work Together {#together}

A config with only the addresses of the hosts already shares out requests in the way that suits large models:

| Setting | Default | What for |
|---------|---------|----------|
| `proxy.load_balancer` | `priority` | The only one that knows which hosts have a model loaded and a free place. Hosts with the same priority share the work |
| [`proxy.queue`](../concepts/queueing.md) | on, `max_wait: 20m` | A request waits for a place rather than overfilling a host or replacing a model. 20 minutes outlast a load, which Olla takes for failed after 15. Clients and a reverse proxy have to [wait that long](../concepts/queueing.md#client-timeouts) |
| [`proxy.sticky_sessions`](../concepts/sticky-sessions.md) | on, by the chat itself, for 4 hours | A chat goes on where the host still has it in memory |
| [`proxy.context_fit`](../concepts/load-balancing.md#context-fit) | on | A long request skips hosts with too small a context |
| [`proxy.model_affinity.load_empty_at_percent`](../concepts/load-balancing.md#load-empty-hosts) | `50` | An empty host gets the model before the others are full |
| [`quality.downgrade_after`](../concepts/model-ranking.md#making-room-again) | `30m` with a ranking, else `0s` | A better model that nothing needs any more makes room, for the `default_model` also by itself |
| [`quality.recent_need`](../concepts/model-ranking.md#making-room-again) | `15m` with a ranking, or `downgrade_after` if that is shorter | Where a host goes back to: the best model that requests needed within that time, not only the `default_model` |

What your config says wins, also what switches off, such as `enabled: false` or `load_empty_at_percent: 0`. With another `load_balancer` in the config or in `OLLA_PROXY_LOAD_BALANCER`, all the others here are off unless you switch them on, and the queue cannot be. The log says at the start what is in force, in the line `Requests are shared out by these settings`.

With [`clients`](clients.md), requests are limited by their key: `rate_limits.global_requests_per_minute` and `per_ip_requests_per_minute` are then `0` (off), and `max_body_size` is 512 MB. Without clients everybody who reaches the port gets in, so the lower limits stay.

### Connection Settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `connection_timeout` | duration | `3s` | Time allowed to connect to a backend. When it expires the endpoint is marked unhealthy and the request fails over |
| `connection_keep_alive` | duration | `5s` | How long a backend connection may be quiet before TCP keep-alive probes check that the link is still there. A dead link ends the connection about 9 seconds later |
| `response_timeout` | duration | `1h` | Response timeout |
| `read_timeout` | duration | `1h` | Read timeout |
| `response_header_timeout` | duration | `1h` | Max wait for the backend's first response header. Long, because a host may read a long prompt or load a model for minutes before it says anything. One that is gone is noticed by `connection_timeout` and the health checks |
| `tls_handshake_timeout` | duration | `10s` | Maximum time allowed for a TLS handshake with a backend |

Example:

```yaml
proxy:
  connection_timeout: 45s
  connection_keep_alive: 5s
  response_timeout: 0s    # Disable for streaming
  read_timeout: 0s
  response_header_timeout: 180s  # allow slow on-demand model loads
  tls_handshake_timeout: 10s
```

### Retry Behaviour

When a connection to a backend fails (refused, reset, closed before replying, network unreachable, DNS), Olla marks that endpoint unhealthy and retries the request on the next eligible endpoint. This is the same for both engines and for the Anthropic routes. The `proxy.retry` block controls it:

```yaml
proxy:
  retry:
    enabled: true
    max_attempts: 0
    non_idempotent: true
    unavailable_wait: 0s
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `model_affinity.hot_overflow` | integer | `2` | Priority balancer with `loaded_models_url` only: requests above its limit that an endpoint already holding the model takes before another endpoint swaps to it |
| `model_affinity.swap_protect` | duration | `10m` | How long after a pinned conversation's last turn its model still counts as in use. See [Load Balancing](../concepts/load-balancing.md#avoid-swapping-models-that-are-in-use) |
| `model_affinity.load_empty_at_percent` | integer | `50` | [Load the model on an empty endpoint](../concepts/load-balancing.md#load-empty-hosts) once the loaded ones before it are this full, from 1 to 100, without a client waiting for it. An endpoint with `join_at_percent` goes by that instead, and one with a `load_class` by the mark of its class. `0`: never |
| `model_affinity.alongside_models` | array | `[]` | Models the backends keep loaded next to the others, such as a small embedding model on CPU. They never count as occupying an endpoint |
| `rank_routing.enabled` | boolean | `false` | Priority balancer only: choose endpoints by each request's rank, 0 (least important) to 9. See [Ranks](../concepts/ranks.md) for their meaning and [Load Balancing](../concepts/load-balancing.md#route-by-request-rank) for the choice |
| `rank_routing.body_field` | string | `"priority"` | Top-level JSON field holding the rank, read before the headers. Empty disables it |
| `rank_routing.headers` | list | `["X-Priority-Rank", "X-Saguaro-Priority"]` | Request headers holding the rank, tried in order |
| `rank_routing.rank_header` | string | `""` | Header for a rank that is only ever a whole number from 0 to 9, for backends that keep it apart from a priority level, such as Saguaro's `X-Saguaro-Rank`, which is the default with a Saguaro or a peer among the endpoints. Read before the others |
| `rank_routing.rank_field` | string | `""` | The same as a top-level JSON field. Needs `rank_header` |
| `rank_routing.default_rank` | integer | `5` | Rank of a request without a usable one |
| `rank_routing.low_max` | integer | `3` | Highest rank in the low band |
| `rank_routing.normal_max` | integer | `6` | Highest rank in the normal band. Must be above `low_max` and at most `9` |
| `retry.enabled` | boolean | `true` | `false` makes every request a single attempt with no failover |
| `priority_busy_threshold` | integer | `0` | Priority balancer only: prefer endpoints with fewer active requests than this threshold. `0` preserves strict priority; all-busy falls back to strict priority. Best-effort routing, not an admission limit; existing sticky pins remain on their endpoint. Negative values are rejected |
| `retry.max_attempts` | integer | `0` | Attempts per request, counting the first. `0` tries every eligible endpoint once; `N` caps it at `N` (never more than the eligible endpoints). Negative values are rejected at startup and by `--validate-config` |
| `retry.non_idempotent` | boolean | `true` | When `false`, a POST, PATCH or DELETE is not replayed on another endpoint after a connection failure; GET, HEAD and OPTIONS still are |
| `retry.unavailable_wait` | duration | `0s` | When every endpoint declined a request with a `503` and `Retry-After`, how long it may wait for them and try again before the client gets the `503` |

The defaults are Olla's behaviour with no `retry:` block. Each field also has an environment variable: `OLLA_PROXY_RETRY_ENABLED`, `OLLA_PROXY_RETRY_MAX_ATTEMPTS` and `OLLA_PROXY_RETRY_NON_IDEMPOTENT`.

What does and does not fail over:

- **Fails over:** a connection error before any response was received, including a host that does not answer within `connection_timeout` (asleep or powered off). Lower `connection_timeout` from its 60s default to make that quick. The failed endpoint is marked unhealthy even when the policy stops the request failing over, because the connection genuinely failed.  The exception is an EOF on a reused keep-alive connection (a backend closing an idle pooled connection as the request is sent): it fails over but the endpoint is not marked unhealthy.
- **Fails over:** a `503` with a `Retry-After` header, by which a backend says "not now", for example while it loads a model. The endpoint keeps its health, and `non_idempotent: false` does not stop this because the request was not started. If no other endpoint takes it, the client gets that `503` with its `Retry-After`. Some of Saguaro's are passed on at once: `wait_expired` (the client's own time limit), and any after which the request [may have started](../integrations/backend/saguaro.md#when-a-host-says-no).
- **Also skipped past:** an endpoint whose circuit breaker is open (Olla engine). It was never contacted, so `non_idempotent: false` does not stop this and it does not use up an attempt, even with `enabled: false`.
- **Never retried:** a request once any part of the response has reached the client, whatever the method. The client would otherwise receive one backend's partial output followed by another's.
- **Mid-stream failure:** if the backend dies after part of the response reached the client, Olla ends the response with an error event in the format the client is already reading, then drops the connection, so the client's read fails instead of finishing cleanly. OpenAI-style streams get a final `data: {"error":{...}}` event, Anthropic routes an `event: error` event, and Ollama NDJSON streams a `{"error":"..."}` line. Plain JSON bodies get no extra bytes, only the dropped connection, and a response that declares a `Content-Length` with too few bytes left for the event gets no event either. No `[DONE]` or `message_stop` follows. A client that disconnects itself is not treated as a failure.
- **Does not fail over:** timeouts once connected (TLS handshake, response header or read) and all other HTTP error statuses, including a `503` without `Retry-After` and a 429. The client receives the failure as is.
- A setup with a single eligible endpoint never fails over.

A POST that the backend read before the connection dropped (for example a backend that crashes after accepting a long prompt) is replayed on the next endpoint by default, so the prompt may run twice. Set `non_idempotent: false` if that matters more than availability.

With sticky sessions on, a failover moves the session's pin to the endpoint that served the request; with `enabled: false` there is no failover and so no re-pin within the request, except that an open circuit breaker on the pinned endpoint can still move the pin to another endpoint.

**Deprecated:** `proxy.max_retries` and `proxy.retry_backoff` are still parsed but do nothing, and Olla logs a warning at startup when either is set to a non-zero value (an explicit `0` cannot be told from unset). They are not mapped onto `proxy.retry`; set that block instead. They will be removed in v0.1.0.

### Queue and Context {#queue}

See [Queueing and Limits](../concepts/queueing.md) and [context fit](../concepts/load-balancing.md#context-fit).

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `queue.enabled` | bool | `true` | Let requests wait for a free place. Needs `load_balancer: priority` |
| `queue.max_wait` | duration | `20m` | Longest wait before a `503` |
| `queue.retry_after` | duration | `1m` | `Retry-After` sent with it |
| `queue.age_step` | duration | `1m` | Waiting time that raises a request by one rank, up to 6. `0` turns it off |
| `queue.max_queued` | int | `200` | Requests that may wait. `0`: no limit |
| `queue.max_queued_per_client` | int | `50` | The same for each client. `0`: no limit |
| `queue.max_queued_bytes` | int | `268435456` | Memory for the bodies of waiting requests |
| `context_fit.enabled` | bool | `true` | Skip endpoints whose context is too small for the request |
| `context_fit.bytes_per_token` | float | `3.5` | For estimating a request's length. Lower is more careful |

### Streaming Settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `stream_buffer_size` | int | unset (engine default: Olla 64KiB, Sherpa 8KiB) | Stream buffer size (bytes) |

Example:

```yaml
proxy:
  # stream_buffer_size: 8192  # Unset: the engine default applies (Olla 64KiB, Sherpa 8KiB)
```

### Profile Filtering

Control which inference profiles are loaded at startup. See [Filter Concepts](filters.md) for pattern details.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `profile_filter.include` | []string | `[]` | Profiles to include (glob patterns) |
| `profile_filter.exclude` | []string | `[]` | Profiles to exclude (glob patterns) |

Example:

```yaml
proxy:
  profile_filter:
    include:
      - "ollama"        # Include Ollama
      - "openai*"       # Include all OpenAI variants
    exclude:
      - "*test*"        # Exclude test profiles
      - "*debug*"       # Exclude debug profiles
```

### Sticky Sessions {#sticky-sessions}

KV-cache affinity routing for multi-turn LLM conversations. See [Sticky Sessions](../concepts/sticky-sessions.md) for a full explanation.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `sticky_sessions.enabled` | bool | `true` | Enable affinity routing. `false` with another `load_balancer` than `priority` |
| `sticky_sessions.idle_ttl_seconds` | int | `14400` | Sliding TTL in seconds; 0 = no TTL expiry |
| `sticky_sessions.max_wait_seconds` | int | `60` | With the queue: the longest a chat [waits for its own full host](../concepts/sticky-sessions.md#full-host) while another could answer it; 0 = as long as the queue allows |
| `sticky_sessions.return_to_priority` | bool | `true` | With the queue: a chat [goes back](../concepts/sticky-sessions.md#return) to a host with a higher priority that has a suitable model loaded and a free place |
| `sticky_sessions.max_sessions` | uint64 | `10000` | LRU capacity; oldest entry evicted when full |
| `sticky_sessions.key_sources` | []string | `["conversation","session_header"]` | Ordered key source cascade; first match wins. Sources: `session_header`, [`conversation`](../concepts/sticky-sessions.md#conversation-source), `prefix_hash`, `auth_header`, `ip`. Unknown names are ignored with a startup warning. `conversation` and `session_header` together find a chat by either |
| `sticky_sessions.session_headers` | []string | `["X-Olla-Session-ID"]` | Headers `session_header` reads, the first one present winning |
| `sticky_sessions.session_body_fields` | []string | `[]` | JSON body fields it reads when no header is present, such as `prompt_cache_key`. Dots select nested fields |
| `sticky_sessions.prefix_hash_bytes` | int | `512` | Bytes of the messages field to hash for `prefix_hash` |

**Environment Variable**: `OLLA_PROXY_STICKY_SESSIONS_ENABLED` (only `enabled` is exposed as an env var)

Example:

```yaml
proxy:
  sticky_sessions:
    enabled: true
    idle_ttl_seconds: 14400     # 4-hour sliding window
    max_sessions: 10000         # LRU cap
    key_sources:
      - "conversation"          # the chat itself, which clients send again each turn
      - "session_header"        # X-Olla-Session-ID header
      # - "prefix_hash"         # hash of messages prefix
      # - "auth_header"         # hash of Authorization header
      # - "ip"                  # client IP (unreliable behind NAT)
    prefix_hash_bytes: 512
```

## Discovery Configuration

Endpoint discovery and health checking.

### Discovery Type

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `type` | string | `"static"` | Discovery type (only `static` supported) |
| `refresh_interval` | duration | `30s` | Discovery refresh interval |
| `health_tick_interval` | duration | `1s` | How often the health scheduler looks for endpoints due a check. `check_interval` only takes effect at the next tick. Minimum `100ms`. See [Check Intervals](../concepts/health-checking.md#check-intervals) |

Example:

```yaml
discovery:
  type: "static"
  refresh_interval: 10m
```

### Static Endpoints

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `static.endpoints[].url` | string | Yes | Endpoint base URL: an absolute `http://` or `https://` URL with a host, no `@` or `%40` (credentials go in `auth`) |
| `static.endpoints[].name` | string | Yes | Unique endpoint name |
| `static.endpoints[].type` | string | Yes | Backend type (`ollama`, `lm-studio`, `llamacpp`, `vllm`, `vllm-mlx`, `sglang`, `lemonade`, `litellm`, `lmdeploy`, `docker-model-runner`, `omlx`, `rapid-mlx`, `saguaro`, `text-embeddings-inference`, `openai-compatible`). `openai` is accepted as an alias for `openai-compatible`. |
| `static.endpoints[].priority` | int | No | Selection priority (higher=preferred, default: `100`) |
| `static.endpoints[].max_active` | int | No | Priority balancer only: prefer other endpoints once this one has this many active requests. Overrides `proxy.priority_busy_threshold`; `0` (default) inherits it. Where the [host reports its slots](../concepts/load-balancing.md#limits-from-the-host) the smaller number counts. A routing preference; a limit with the [queue](../concepts/queueing.md) |
| `static.endpoints[].reserved_slots` | int | No | Places of `max_active` kept free of [low-rank requests](../concepts/queueing.md#places-kept-free) (default: `0`). Priority balancer only |
| `static.endpoints[].join_at_percent` | int | No | Priority balancer only: take new requests once the endpoints with a higher priority are [this full](../concepts/load-balancing.md#join-at-percent), from 1 to 100. `0` (default): only when they have no place left. This endpoint and those need `loaded_models_url` or `slots_url`, except a Saguaro or a peer |
| `static.endpoints[].load_class` | string | No | Priority balancer only: [when this endpoint gets new chats](../concepts/load-balancing.md#load-class), one of `all-first`, `front-loaded`, `normal` (the default), `rear-loaded` or `all-last`. Replaces `priority` and `join_at_percent` on that endpoint, which is an error to give with either. A waiting class (`front-loaded`, `rear-loaded`, `all-last`) needs this endpoint and those it counts to have `loaded_models_url` or `slots_url`, except a Saguaro or a peer |
| `static.endpoints[].return_to_priority` | bool | No | Whether chats on this endpoint [go back](../concepts/sticky-sessions.md#return) to one with a higher priority. Default: `proxy.sticky_sessions.return_to_priority` |
| `static.endpoints[].context_size` | int | No | Tokens that fit in one request there, for [`proxy.context_fit`](../concepts/load-balancing.md#context-fit) and [tasks with a `context`](../concepts/model-ranking.md#context-size). An upper limit where the backend reports its own. `0` (default): as the backend reports |
| `static.endpoints[].preserve_path` | bool | No | Preserve base path in URL when proxying (default: `false`) |
| `static.endpoints[].health_check_url` | string | No | Health check path (optional, uses profile default if not specified); a path starting with exactly one leading `/` or an absolute `http(s)://` URL, no `@` or `%40` |
| `static.endpoints[].model_url` | string | No | Model discovery path (optional, uses profile default if not specified); a path starting with exactly one leading `/` or an absolute `http(s)://` URL, no `@` or `%40` |
| `static.endpoints[].loaded_models_url` | string | No | Where the backend lists the models it holds in memory, in the format below. Lets the priority balancer avoid evicting models in use; same URL rules as `model_url`. Default for type `saguaro`: `/health` |
| `static.endpoints[].loaded_models_format` | string | No | `llama-swap` (its `/running`, the default) or `saguaro` (its `/health`, which also [pauses](../concepts/load-balancing.md#pausing-an-endpoint) the endpoint while it loads) |
| `static.endpoints[].slots_url` | string | No | A slot list in llama.cpp's `/slots` format, to count requests that did not come through Olla. Without `loaded_models_url` it is for a server with one model, such as `llama-server`, which then counts as loaded. Default with the `saguaro` format: `/slots` |
| `static.endpoints[].model_slots` | bool | No | With a llama-swap `loaded_models_url`: read the slots of the loaded models, to [count requests from elsewhere](../concepts/load-balancing.md#requests-from-elsewhere) and take the limit from them (default: `false`) |
| `static.endpoints[].hold_files` | []string | No | Absolute paths that [pause the endpoint](../concepts/load-balancing.md#pausing-an-endpoint) while they exist |
| `static.endpoints[].only_when_loaded` | bool | No | Only send requests whose model is [loaded there](../concepts/load-balancing.md#only-when-loaded) (default: `false`). Needs `loaded_models_url` |
| `static.endpoints[].pause_when_vram_other_gb` | float | No | Pause a Saguaro while other programs hold [more than this many GiB](../integrations/backend/saguaro.md#shared-cards) of one of its cards (default: `0`, never) |
| `static.endpoints[].idle_unload` | duration | No | The backend's idle unload time, for `only_when_loaded` |
| `static.endpoints[].offline_after` | int | No | Failed health checks in a row before a working endpoint counts as offline (default: `3`). A closed port (connection refused) or a request that cannot connect still takes it out at once |
| `static.endpoints[].peer` | bool | No | The endpoint is another Olla (default: `false`). `url` is its address; type, health check, model list and loaded models are filled in. See [Peers](../concepts/peers.md) |
| `static.endpoints[].check_interval` | duration | No | Health check interval (default: `5s`) |
| `static.endpoints[].check_timeout` | duration | No | Health check timeout (default: `2s`) |
| `static.endpoints[].model_filter` | object | No | Model filtering for this endpoint |
| `static.endpoints[].auth` | object | No | Outbound authentication credentials (see below) |
| `static.endpoints[].headers` | map[string]string | No | Custom outbound headers applied on every forwarded request |

#### Endpoint Authentication (`auth:`)

Attaches credentials to requests forwarded from Olla to a backend. See [Endpoint Authentication](endpoint-auth.md) for the full guide.

| Field | Type | Description |
|-------|------|-------------|
| `auth.type` | string | `bearer`, `api_key`, or `basic` |
| `auth.token` | string | Bearer token value. Sends `Authorization: Bearer <token>`. Mutually exclusive with `token_file`. |
| `auth.token_file` | string | Path to a file containing the bearer token. |
| `auth.key` | string | API key value. Mutually exclusive with `key_file`. |
| `auth.key_file` | string | Path to a file containing the API key. |
| `auth.header` | string | Header name for `api_key` type (default: `X-Api-Key`). |
| `auth.username` | string | Username for `basic` type. Mutually exclusive with `username_file`. |
| `auth.username_file` | string | Path to a file containing the username. |
| `auth.password` | string | Password for `basic` type. Mutually exclusive with `password_file`. |
| `auth.password_file` | string | Path to a file containing the password. |
| `auth.forward_client_key` | boolean | Send each client's own key with its requests, and use this credential only for health checks and model discovery. `bearer` and `api_key` only (default: `false`). See [Client Keys](endpoint-auth.md#client-keys). |

`${VAR}` interpolation works on every value field. `_file` fields read and trim the file contents at startup. Setting both the inline field and its `_file` sibling is a fatal error, as is an unresolved `${VAR}` with no default.

**Bearer example:**

```yaml
discovery:
  static:
    endpoints:
      - url: "http://gpu-server:8000"
        name: "vllm-gpu"
        type: "vllm"
        auth:
          type: bearer
          token: "${VLLM_API_KEY}"
```

**API key with custom header:**

```yaml
      - url: "http://custom-gw:9000"
        name: "custom-gw"
        type: "openai-compatible"
        auth:
          type: api_key
          key: "${CUSTOM_API_KEY}"
          header: "X-Api-Key"
        headers:
          X-Tenant-ID: "team-a"
```

#### Custom Outbound Headers (`headers:`)

`headers:` is a free-form map of header names to values. All entries are copied verbatim onto every request forwarded to that endpoint. `auth:` and `headers:` can coexist; the `auth:` block always wins for its own credential header. `${VAR}` interpolation applies to values.

They win over what a client sends, and over what Olla itself would send. A header that sets a [rank](../concepts/load-balancing.md#route-by-request-rank) (`X-Saguaro-Rank`, `X-Saguaro-Priority`, `X-Priority-Rank` or one named under `rank_routing`) is the only rank that endpoint gets: the others are removed, in headers and in a JSON body. From strongest to weakest: `auth:`, the endpoint's `headers:`, the client's [`max_rank`](clients.md#capping-priority), the rank of a [task](../concepts/model-ranking.md), the client's own claim.

```yaml
      - url: "http://custom-llm:9000"
        name: "custom"
        type: "openai-compatible"
        headers:
          X-Tenant-ID: "acme"
          X-Request-Source: "olla"
```

#### URL Configuration

The `health_check_url` and `model_url` fields are **optional**. When not specified, Olla uses profile-specific defaults based on the endpoint type:

**Profile Defaults:**

| Endpoint Type | Default `health_check_url` | Default `model_url` |
|--------------|---------------------------|-------------------|
| `ollama` | `/` | `/api/tags` |
| `llamacpp` | `/health` | `/v1/models` |
| `lm-studio` | `/v1/models` | `/api/v0/models` |
| `vllm` | `/health` | `/v1/models` |
| `sglang` | `/health` | `/v1/models` |
| `openai-compatible` (or `openai`) | `/v1/models` | `/v1/models` |
| `auto` (or unknown) | `/` | `/v1/models` |

**Both fields support:**

1. **Relative paths** (recommended) - joined with the endpoint base URL:
   ```yaml
   url: "http://localhost:8080/api/"
   health_check_url: "/health"     # Becomes: http://localhost:8080/api/health
   model_url: "/v1/models"         # Becomes: http://localhost:8080/api/v1/models
   ```

2. **Absolute URLs** - used as-is for external services:
   ```yaml
   url: "http://localhost:11434"
   health_check_url: "http://monitoring.local:9090/health"  # Different host
   model_url: "http://registry.local/models"                # Different host
   ```

When using relative paths, any base path prefix in the endpoint URL is **automatically preserved** (e.g., `http://localhost:8080/api/` + `/v1/models` = `http://localhost:8080/api/v1/models`).

#### Endpoint Model Filtering

Filter models at the endpoint level during discovery. See [Filter Concepts](filters.md) for pattern syntax.

| Field | Type | Description |
|-------|------|-------------|
| `model_filter.include` | []string | Models to include (glob patterns) |
| `model_filter.exclude` | []string | Models to exclude (glob patterns) |

#### Path Preservation

The `preserve_path` field controls how Olla handles base paths in endpoint URLs during proxying. This is particularly important for endpoints that serve multiple services or use path-based routing.

**Default Behaviour (preserve_path: false)**
When `preserve_path` is `false` (default), Olla strips the base path from the endpoint URL before proxying:

- Endpoint URL: `http://localhost:8080/api/v1`
- Request to Olla: `/v1/chat/completions`
- Proxied to: `http://localhost:8080/v1/chat/completions` (base path `/api/v1` is replaced)

**Path Preservation (preserve_path: true)**
When `preserve_path` is `true`, Olla preserves the base path:

- Endpoint URL: `http://localhost:8080/api/v1`
- Request to Olla: `/v1/chat/completions`
- Proxied to: `http://localhost:8080/api/v1/v1/chat/completions` (base path is preserved)

**When to Use Path Preservation:**

- APIs deployed behind path-based routers
- Services that require specific URL structures
- Multi-service endpoints using path differentiation

Docker Model Runner's shipped profile does not require `preserve_path`: use pathless endpoint URLs such as `http://localhost:12434`, and the profile forwards DMR routes such as `/engines/v1/chat/completions` and `/anthropic/v1/messages` unchanged.

Example:

```yaml
discovery:
  static:
    endpoints:
      # Minimal configuration - uses profile defaults
      - url: "http://localhost:11434"
        name: "local-ollama"
        type: "ollama"
        priority: 100
        # health_check_url: "/" (default for ollama)
        # model_url: "/api/tags" (default for ollama)

      # Custom health check URL
      - url: "http://localhost:8080"
        name: "llamacpp-server"
        type: "llamacpp"
        priority: 90
        health_check_url: "/health"
        # model_url: "/v1/models" (default for llamacpp)

      # Endpoint with base path - URLs are preserved
      - url: "http://localhost:8080/api/"
        name: "vllm-gateway"
        type: "vllm"
        priority: 80
        # health_check_url: "/health" -> http://localhost:8080/api/health
        # model_url: "/v1/models" -> http://localhost:8080/api/v1/models

      # External health check on different host
      - url: "http://localhost:11434"
        name: "monitored-ollama"
        type: "ollama"
        health_check_url: "http://monitoring.local:9090/health/ollama"
        # Absolute URL used as-is

      # Docker Model Runner - pathless base URL, profile routes handle /engines/...
      - url: "http://localhost:12434"
        name: "docker-model-runner"
        type: "docker-model-runner"

      # Endpoint with model filtering
      - url: "http://remote:11434"
        name: "remote-ollama"
        type: "ollama"
        priority: 50
        check_interval: 60s
        model_filter:
          include:
            - "llama*"          # Only Llama models
            - "mistral*"        # And Mistral models
```

### Model Discovery

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `model_discovery.enabled` | bool | `true` | Enable model discovery |
| `model_discovery.interval` | duration | `1m` | Discovery interval |
| `model_discovery.timeout` | duration | `30s` | Time budget for one endpoint's discovery, retries included |
| `model_discovery.concurrent_workers` | int | `5` | Parallel workers |
| `model_discovery.retry_attempts` | int | `3` | Extra attempts after a failed model fetch from an endpoint (`0` disables retries) |
| `model_discovery.retry_backoff` | duration | `1s` | Wait before the first retry (must be 0 or more); doubles for each further retry, capped at 30s |

Retries cover transient failures only: connection errors, timeouts, 5xx responses and
truncated bodies. A 4xx response, an unparseable listing or a listing over the 10MB cap fails
straight away, since asking again moments later returns the same thing. The first attempt, the
retries and the waits between them all share one `timeout`, so a discovery cycle (including the
pass that runs before startup completes) never takes longer than `timeout` per endpoint, however
many retries are set. A request that itself times out leaves nothing to retry with, and a retry
whose wait would outlast the remaining time is skipped. A cycle that ends in a retryable failure
counts as **one** failure towards the endpoint's five-failure cooldown, so a brief outage does not
pause discovery for minutes. A 4xx response is not retried and pauses the endpoint for the cooldown
straight away, as before. The discovery client's own failed-request metric counts every attempt, so it can
exceed the cooldown's count. Stopping Olla mid-retry is not counted as a failure.

Example:

```yaml
discovery:
  model_discovery:
    enabled: true
    interval: 10m
    timeout: 30s
    concurrent_workers: 10
    retry_attempts: 3
    retry_backoff: 1s
```

## Model Registry Configuration

Model management and unification settings.

### Registry Type

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `type` | string | `"memory"` | Registry type (only `memory` supported) |
| `enable_unifier` | bool | `true` | Enable model unification |
| `routing_strategy.type` | string | `"strict"` | Model routing strategy (strict/optimistic/discovery) |

Example:

```yaml
model_registry:
  type: "memory"
  enable_unifier: true
  routing_strategy:
    type: strict  # Default: only route to endpoints with the model
```

### Model Routing Strategy

Controls how requests are routed when models aren't available on all endpoints:

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `routing_strategy.type` | string | `"strict"` | Strategy: `strict`, `optimistic`, or `discovery` |
| `routing_strategy.options.fallback_behavior` | string | `"compatible_only"` | Fallback: `compatible_only`, `all`, or `none` |
| `routing_strategy.options.discovery_timeout` | duration | `2s` | Timeout for discovery refresh |
| `routing_strategy.options.discovery_refresh_on_miss` | bool | `false` | Refresh discovery when model not found |

Example configurations:

```yaml
# Production - strict routing
model_registry:
  routing_strategy:
    type: strict

# Development - optimistic with fallback
model_registry:
  routing_strategy:
    type: optimistic
    options:
      fallback_behavior: compatible_only

# Dynamic environments - discovery mode
model_registry:
  routing_strategy:
    type: discovery
    options:
      discovery_refresh_on_miss: true
      discovery_timeout: 2s
```

### Unification Settings

Unification itself is toggled by `model_registry.enable_unifier` (see [Model Registry Configuration](#model-registry-configuration) above), not by anything under `unification:`. The `unification` block only tunes stale-model cleanup, and only takes effect when the unifier is enabled.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `unification.stale_threshold` | duration | `24h` | How long to retain a model after it was last seen |
| `unification.cleanup_interval` | duration | `10m` | How often to evict stale models |

Example:

```yaml
model_registry:
  enable_unifier: true
  unification:
    stale_threshold: 12h
    cleanup_interval: 15m
```

## Model Aliases Configuration

Define virtual model names that map to platform-specific model names across different backends.

### Model Alias Mapping

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `model_aliases` | map[string][]string | `nil` | Map of alias name → list of actual model names |

Each key is the virtual model name clients will use. Each value is a list of actual model names that backends may serve the model under. When a request matches an alias, Olla resolves endpoints for all listed model names and rewrites the request body to the correct name for the selected backend. The order is a preference: see [Groups of Interchangeable Models](../concepts/model-aliases.md#groups-of-interchangeable-models).

Example:

```yaml
model_aliases:
  my-llama:
    - "llama3.1:8b"                          # Ollama
    - llama-3.1-8b-instruct                  # LM Studio
    - Meta-Llama-3.1-8B-Instruct.gguf        # llamacpp

  my-codegen:
    - "qwen2.5-coder:7b"                     # Ollama
    - qwen2.5-coder-7b-instruct              # LM Studio
```

!!! note
    Alias names take priority over standard model routing. If no endpoints are found for the alias, Olla falls back to standard routing using the alias name as a regular model name, honouring the configured routing strategy. Under `strict` (the default) an alias whose targets are all unavailable is rejected (`404`/`503`), not proxied to a compatible-but-wrong backend. See [Model Aliases](../concepts/model-aliases.md) for details.

### Default Model {#default-model}

`default_model` names what answers a chat whose model name nothing here knows, or that names no model:

```yaml
default_model: coding      # a task, an alias or a model
```

| Request | With `default_model` | Without |
|---------|----------------------|---------|
| a model that a host has, also one that is off at the moment | that model; `503` with `Retry-After` while its host is off | same |
| a task or alias | as defined | same |
| an unknown name in a chat or completion | answered by the default; `X-Olla-Model` says which model it was | `404` in the format of the API |
| no name in a chat or completion | answered by the default | the only model there is, or `400` if there are several |
| an unknown name for embeddings, reranking or audio | `404` | same |
| an unknown name from a [linked gateway](../concepts/peers.md) | `404`, so that it can go elsewhere | same |

- A model that the client may not use counts as unknown, so the answer gives nothing away.
- If the default is a model of your [ranking](../concepts/model-ranking.md), a better one that is loaded may answer too.
- `default` is then also a name that clients can ask for.
- **A task called `default` in the ranking file is the default by itself**, without this line. To have both is an error, unless they say the same (`default_model: default`).
- [Aliases with `*`](../concepts/model-ranking.md#aliases) and a client's [`any_model`](clients.md#any-model) come first.
- A change takes effect while Olla runs. If it makes the config invalid, the last good one stays in force and the dashboard says so.
- Right after the start, a request with an unknown name waits for up to 5 seconds for hosts that have not listed their models yet.
- The dashboard shows what the default is. The log names each unknown name once, and `/internal/status/endpoints` counts them under `unknown_names`.

## Quality Tiers Configuration

Rank models so clients can ask for a minimum quality instead of a model. See [Quality Tiers](../concepts/quality-tiers.md).

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `quality_tiers[].name` | string | | Tier name, matched without regard to case. Tiers are ordered best first |
| `quality_tiers[].models` | []string | | Model names as the backends list them, most preferred first. A model belongs to one tier |
| `quality.degrade` | string | `marker` | When no healthy endpoint has a model at or above the requested tier: `marker` answers from the best tier below and sets `X-Olla-Degraded`, `reject` answers `503`, `fallback` uses `fallback_model` |
| `quality.fallback_model` | string | `""` | Alias or model used by `degrade: fallback`, and required by it |

Example:

```yaml
quality_tiers:
  - name: agent
    models: [large-chat, large-coder]
  - name: chat
    models: [medium-chat]

quality:
  degrade: marker
```

Duplicate or empty tier names, a model listed twice, and an unknown `degrade` value are rejected at startup and by `--validate-config`.

### History Folder {#history-folder}

Where the [history of requests](../concepts/request-statistics.md#history) is kept. A change needs a restart.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `history_folder` | string | [a folder that suits](../concepts/request-statistics.md#history-folder) | A folder for this Olla alone, made if it is not there. A relative one is relative to the main configuration. `off`: in memory only |

### Model Ranking File

`model_ranking_file` names a YAML file with the ranking and the tasks. It replaces `quality_tiers`, needs `proxy.load_balancer: priority`, and is read again when it changes. See [Model Ranking and Tasks](../concepts/model-ranking.md).

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `model_ranking_file` | string | `""` | Path of the file. A relative one is relative to the main configuration |
| `quality.downgrade_after` | duration | `30m` with a ranking | Once nothing has needed a better model for this long, the host [goes back](../concepts/model-ranking.md#making-room-again) to the `default_model` by itself, or to a lesser task's model with the next request for it. `0s`: never |
| `quality.recent_need` | duration | `15m` with a ranking, or `downgrade_after` if that is shorter | How far back Olla looks for what requests needed when a host [goes back](../concepts/model-ranking.md#making-room-again) by itself: the best of those it can load takes the place of the better model, and the `default_model` only if none was. `0s`: the `default_model` alone. A config that sets `downgrade_after` gets `0s` here unless it says otherwise |

In that file:

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `ranking[]` | string or []string | | A model, or several equal ones. Best first |
| `tasks.<name>` | string or object | | The least model that will do, alone or as `at_least` |
| `tasks.<name>.load_better` | bool | `false` | Also load a better model where the host lacks this one |
| `tasks.<name>.prefer` | string | `nearest` | Which loaded model to prefer: the `nearest` level or the `best` |
| `tasks.<name>.exclude` | []string | | Models that never answer |
| `tasks.<name>.order` | []string | | Own order for this task, best first. Must contain `at_least` |
| `tasks.<name>.requires` | []string | | `vision`, `tools`: leave out models listed under `lacks` |
| `tasks.<name>.degrade` | bool | `false` | Use the best worse model, with `X-Olla-Degraded`, when no endpoint has a suitable one |
| `tasks.<name>.swap_protect` | duration | client's | How long a chat of this task protects its model |
| `tasks.<name>.aliases` | []string | | More names for the task. One that ends in `*` stands for all names that begin like it |
| `tasks.<name>.prefer_hosts` | []string | | Endpoints to use first, in this order, while they have the model loaded and a free place. Requests of rank 8 and 9 also [go ahead of others](../concepts/queueing.md#preferred-first) there |
| `tasks.<name>.set` | object | | Request fields to add unless the client sent them |
| `tasks.<name>.rank` | int | the request's | [Rank](../concepts/ranks.md) of the task's requests, 0 to 9, up to the client's `max_rank` |
| `tasks.<name>.set_for.<model>` | object | | The same for one model, before `set` |
| `tasks.<name>.force` | object | | Request fields that replace the client's |
| `lacks.vision`, `lacks.tools` | []string | | Models that cannot read images or use tools |

## Clients Configuration

Require a key to use Olla, and decide which endpoints each user may reach. Empty (the default) means no key is needed. See [Clients and Keychains](clients.md).

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `clients[].name` | string | | Unique name, shown in logs |
| `clients[].key` / `key_file` / `key_hash` | string | | The client's Olla key, at least 16 characters, or [its hash](clients.md#key-hash). Set exactly one |
| `clients[].keychain` | map | all endpoints | The endpoints that the client may use. Left out: [every one](clients.md#all-hosts), also those added later, with its own `auth`. `{}`: none |
| `clients[].keychain.<endpoint>.key` / `key_file` | string | | Key to present at that endpoint. Endpoints not listed are never used, unless `hosts` is `all` |
| `clients[].keychain.<endpoint>.shared` | bool | `false` | Present the endpoint's own `auth` credential instead |
| `clients[].keychain.<endpoint>.excluded` | bool | `false` | Leave this endpoint out of `hosts: all` |
| `clients[].hosts` | string | | `all`: the keychain has only exceptions, and the client may use [every other endpoint](clients.md#all-hosts) too |
| `clients[].trusted_networks` | []string | | Networks whose requests need no key, instead of `key`. Private ranges only |
| `clients[].accept_wrong_key` | bool | `false` | Requests from there with an unknown key count as well |
| `clients[].max_rank` | int | `5`, or `default_rank` if that is higher | Highest [rank](../concepts/ranks.md) (0 to 9) the client may claim |
| `clients[].max_concurrent` | int | `0` | Requests the client may [run at once](../concepts/queueing.md#limits-per-client). `0`: no limit |
| `clients[].leave_free` | int | `0` | Places that [`/olla/places`](../api-reference/places.md) advises the client to leave to others. Limits nothing |
| `clients[].keychain.<endpoint>.max_concurrent` | int | `0` | The same on one endpoint |
| `clients[].requests_per_minute` | int | `0` | Limit on the client's inference requests. `0` means no limit |
| `clients[].any_model` | string | | Task for requests without a model, or with one that nothing here knows. See [Any Model Name](clients.md#any-model) |
| `clients[].or_better` | bool | `true` with a `model_ranking_file` and the balancer `priority` | Let a better model answer for a [ranked](../concepts/model-ranking.md#names) one that the client names, while that has no place and cannot be loaded |
| `clients[].swap_protect` | duration | general | Replaces `proxy.model_affinity.swap_protect` for the client's chats |
| `clients[].limit_group` | string | | The name under `limit_groups` whose [limits this client shares](clients.md#limit-groups) with the others of that name |
| `clients[].show_hosts` | bool or string | all of them | What a linked gateway with this key [sees of the hosts](../concepts/peers.md#hosts) that this client may use: `true`, `"limited"` for its own share only, `false` for none. Only `true` also lets it ask for one by name |
| `limit_groups.<name>.max_concurrent` | int | `0` | Requests the whole group may run at once. `0`: no limit |
| `limit_groups.<name>.hosts.<endpoint>` | int | `0` | The same on one endpoint |
| `clients[].allow_all_paths` | bool | `false` | Allow paths beyond inference and model information, such as unloading models |

Changes to clients and endpoints [need no restart](clients.md#changes).

`server.require_clients: true` makes Olla refuse to start when no clients are configured. Unknown keys under `clients` are errors, not warnings.

Example:

```yaml
clients:
  - name: agents
    key: "${AGENTS_KEY}"
  - name: alice
    key: "${ALICE_KEY}"
    keychain:
      big-server: {key_file: /etc/olla/keys/alice-big-server.key}
      workstation: {shared: true}
```

## Routing Response Headers

Routing decisions are exposed via response headers:

| Header | Description |
|--------|-------------|
| `X-Olla-Routing-Strategy` | Strategy used (strict/optimistic/discovery) |
| `X-Olla-Routing-Decision` | Action taken (routed/fallback/rejected) |
| `X-Olla-Routing-Reason` | Human-readable reason for decision |
| `X-Olla-Degraded` | `min=<tier> got=<tier>` when the answer is below the requested [quality tier](../concepts/quality-tiers.md) |

The routing strategy itself is configured under `model_registry.routing_strategy`. See [Model Registry Configuration](#model-registry-configuration) above.

## Translators Configuration

API translation settings. Translators enable clients designed for one API format to work with backends that use a different format.

> :memo: **Anthropic Translation** (v0.0.20+)
> Enabled by default. Still actively being improved -- please report any issues or feedback.

### Anthropic Translator

The Anthropic translator enables Claude-compatible clients (Claude Code, OpenCode, Crush CLI) to work with OpenAI-compatible backends.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | Master switch for the Anthropic translator. When `false`, the `/olla/anthropic/v1/*` endpoints do not exist. |
| `passthrough_enabled` | bool | `true` | Optimisation mode (only applies when `enabled: true`). When `true`, requests are forwarded directly to backends with native Anthropic support for zero translation overhead. When `false`, all requests go through the Anthropic-to-OpenAI translation pipeline regardless of backend capabilities. |
| `max_message_size` | int | `10485760` | Maximum request body size in bytes (10MB default). |

#### Two-Level Control: `enabled` + `passthrough_enabled`

The Anthropic translator uses a two-level configuration model:

1. **`enabled`** is the master switch. When `false`, the translator is completely disabled and the `passthrough_enabled` setting has no effect. It is `true` by default.
2. **`passthrough_enabled`** is the optimisation flag. It only takes effect when `enabled: true`.

When both are active, passthrough mode also requires that the backend profile declares native Anthropic support via `api.anthropic_support.enabled: true`. Both conditions must be true for passthrough to activate:

- `translators.anthropic.passthrough_enabled: true` (global configuration)
- Backend profile has `api.anthropic_support.enabled: true` (per-backend profile)

If either condition is false, Olla falls back to translation mode automatically.

#### Examples

**Enable translator with passthrough (recommended for production)**:

```yaml
translators:
  anthropic:
    enabled: true
    passthrough_enabled: true       # Forward directly to backends with native Anthropic support
    max_message_size: 10485760      # 10MB
```

**Enable translator with translation only (useful for debugging/testing)**:

```yaml
translators:
  anthropic:
    enabled: true
    passthrough_enabled: false      # Always translate Anthropic ↔ OpenAI format
    max_message_size: 10485760
```

**Disable translator entirely**:

```yaml
translators:
  anthropic:
    enabled: false
    # passthrough_enabled has no effect when enabled=false
    passthrough_enabled: true
```

#### Performance Implications

| Mode | Overhead | When Used |
|------|----------|-----------|
| **Passthrough** | Near-zero (~0ms) | `passthrough_enabled: true` and backend has native Anthropic support |
| **Translation** | ~1-5ms per request | `passthrough_enabled: false`, or backend lacks native Anthropic support |
| **Disabled** | N/A | `enabled: false` -- endpoints return 404 |

#### Detecting the Active Mode

Check the `X-Olla-Mode` response header:

- `X-Olla-Mode: passthrough` -- passthrough mode was used
- Header absent -- translation mode was used

#### Inspector (Development Only)

> :no_entry: **Do not enable in production** -- logs full request/response bodies including potentially sensitive user data.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `inspector.enabled` | bool | `false` | Enable request/response logging |
| `inspector.output_dir` | string | `"logs/inspector/anthropic"` | Directory for log output |
| `inspector.session_header` | string | `"X-Session-ID"` | Header for session grouping |

See [Anthropic Inspector](../notes/anthropic-inspector.md) for details.

## Logging Configuration

Application logging settings.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `level` | string | `"info"` | Log level (`debug`, `info`, `warn`, `error`) |
| `format` | string | `"json"` | Log format (`json` or `text`) |
| `output` | string | `"stdout"` | Output destination |

Example:

```yaml
logging:
  level: "info"
  format: "json"
  output: "stdout"
```

Log levels:

- `debug`: Detailed debugging information
- `info`: Normal operational messages
- `warn`: Warning conditions
- `error`: Error conditions only

An invalid `level`, `format` or `output` value is a config mistake, not a reason to fail startup: Olla logs a warning and falls back to the default for that field.

!!! note "Interactive terminals always get pretty output"
    On an interactive terminal (TTY), Olla always renders coloured/aligned text logs, regardless of `logging.format` in the config file. This is so a developer running `olla` locally doesn't see JSON just because `config.yaml` sets `format: "json"` for production. Off a TTY (piped output, Docker, a service manager), the configured format applies as written.

    Setting the `OLLA_LOGGING_FORMAT` environment variable overrides this in both directions - it forces its value everywhere, TTY or not.

`logging.output: "file"` adds a rotated file handler (see `OLLA_LOG_DIR`, `OLLA_LOG_SIZE_MB`, `OLLA_LOG_MAX_BACKUPS`, `OLLA_LOG_MAX_AGE_DAYS` in [Environment Variables](#environment-variables)) alongside stdout; it does not replace stdout output. There is no `OLLA_LOGGING_OUTPUT` environment variable - `output` is YAML-only.

## Engineering Configuration

Debug and development features.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `show_nerdstats` | bool | `false` | Show memory stats on shutdown |

Example:

```yaml
engineering:
  show_nerdstats: true
```

When enabled, displays:

- Memory allocation statistics
- Garbage collection metrics
- Goroutine counts
- Runtime information

## Environment Variables

Only the variables listed below are recognised. They are each hand-mapped in `internal/config/config.go`; arbitrary `OLLA_*` names are **not** auto-derived from YAML paths. Anything you set that isn't in this list will be silently ignored.

When set, an environment variable overrides the value loaded from the YAML config.

### Bootstrap and Runtime (read in `main.go`)

These control startup behaviour and are read before the YAML config is loaded.

| Variable | Default | Description |
|---|---|---|
| `OLLA_CONFIG_FILE` | _(unset)_ | Path to a YAML config file. CLI flags `-c` / `--config` take precedence. |
| `OLLA_ENABLE_PROFILER` | `false` | When `true`, starts a pprof server on `localhost:19841` (`/debug/pprof/`). Same effect as `--profile`. |
| `OLLA_SHOW_VERSION` | `false` | When `true`, prints the full version banner and exits. Same effect as `--version`. |
| `OLLA_LOG_LEVEL` | `info` | Logger level (`debug`, `info`, `warn`, `error`) for the bootstrap logger only. Active before the YAML config is parsed. Use `OLLA_LOGGING_LEVEL` to set the level for the runtime logger after config load. |
| `OLLA_PRETTY_LOGS` | `true` | When `true`, renders structured logs with colour and aligned columns. Set `false` for plain JSON-friendly output in CI/containers. |
| `OLLA_FILE_OUTPUT` | `true` | When `true`, also writes logs to rotating files under `OLLA_LOG_DIR`. |
| `OLLA_LOG_DIR` | `./logs` | Directory for rotated log files. Created on demand. |
| `OLLA_LOG_SIZE_MB` | `1` | Maximum size of each log file before rotation, in megabytes. |
| `OLLA_LOG_MAX_BACKUPS` | `7` | Number of rotated log files to keep. |
| `OLLA_LOG_MAX_AGE_DAYS` | `14` | Maximum age in days for rotated log files before they're pruned. |
| `OLLA_THEME` | `default` | Console theme name. Affects coloured output of the styled logger. |

`--validate-config` has no environment variable equivalent - it's a CLI flag only. See [Validating configuration](#validating-configuration) below.

### Server

| Variable | Maps to | Notes |
|---|---|---|
| `OLLA_SERVER_HOST` | `server.host` | |
| `OLLA_SERVER_PORT` | `server.port` | |
| `OLLA_SERVER_READ_TIMEOUT` | `server.read_timeout` | Go duration string. |
| `OLLA_SERVER_READ_HEADER_TIMEOUT` | `server.read_header_timeout` | Go duration string. Guards against Slowloris; defaults to `10s`. |
| `OLLA_SERVER_WRITE_TIMEOUT` | `server.write_timeout` | Keep at `0s` for streaming. |
| `OLLA_SERVER_MAX_BODY_SIZE` | `server.request_limits.max_body_size` | Bytes. |
| `OLLA_SERVER_MAX_HEADER_SIZE` | `server.request_limits.max_header_size` | Bytes. |
| `OLLA_SERVER_GLOBAL_RATE_LIMIT` | `server.rate_limits.global_requests_per_minute` | |
| `OLLA_SERVER_PER_IP_RATE_LIMIT` | `server.rate_limits.per_ip_requests_per_minute` | |
| `OLLA_SERVER_RATE_BURST_SIZE` | `server.rate_limits.burst_size` | |
| `OLLA_SERVER_HEALTH_RATE_LIMIT` | `server.rate_limits.health_requests_per_minute` | |
| `OLLA_SERVER_RATE_CLEANUP_INTERVAL` | `server.rate_limits.cleanup_interval` | |
| `OLLA_SERVER_TRUST_PROXY_HEADERS` | `server.rate_limits.trust_proxy_headers` | `true`/`false`. |
| `OLLA_SERVER_TRUSTED_PROXY_CIDRS` | `server.rate_limits.trusted_proxy_cidrs` | Comma-separated CIDRs. |
| `OLLA_SERVER_CORS_ENABLED` | `server.cors.enabled` | `true`/`false`. |
| `OLLA_SERVER_CORS_ALLOWED_ORIGINS` | `server.cors.allowed_origins` | Comma-separated origin URLs. No surrounding spaces. |
| `OLLA_SERVER_CORS_ALLOWED_METHODS` | `server.cors.allowed_methods` | Comma-separated HTTP methods. |
| `OLLA_SERVER_CORS_ALLOWED_HEADERS` | `server.cors.allowed_headers` | Comma-separated header names. |
| `OLLA_SERVER_CORS_EXPOSED_HEADERS` | `server.cors.exposed_headers` | Comma-separated header names. Empty = auto-expose `X-Olla-*` set. |
| `OLLA_SERVER_CORS_ALLOW_CREDENTIALS` | `server.cors.allow_credentials` | `true`/`false`. Incompatible with `allowed_origins: ["*"]`. |
| `OLLA_SERVER_CORS_MAX_AGE` | `server.cors.max_age` | Preflight cache seconds (int). |

### Proxy

| Variable | Maps to | Notes |
|---|---|---|
| `OLLA_PROXY_ENGINE` | `proxy.engine` | `olla` (default) or `sherpa`. |
| `OLLA_PROXY_PROFILE` | `proxy.profile` | `auto`, `streaming`, `standard`. |
| `OLLA_PROXY_PRIORITY_BUSY_THRESHOLD` | `proxy.priority_busy_threshold` | Non-negative integer; `0` disables priority spillover. |
| `OLLA_PROXY_LOAD_BALANCER` | `proxy.load_balancer` | `priority` (default), `least-connections`, `round-robin`. |
| `OLLA_PROXY_RESPONSE_TIMEOUT` | `proxy.response_timeout` | Go duration string. |
| `OLLA_PROXY_READ_TIMEOUT` | `proxy.read_timeout` | Go duration string. |
| `OLLA_PROXY_RESPONSE_HEADER_TIMEOUT` | `proxy.response_header_timeout` | Go duration string. Max wait for a backend's first response header. |
| `OLLA_PROXY_TLS_HANDSHAKE_TIMEOUT` | `proxy.tls_handshake_timeout` | Go duration string. Max time for a TLS handshake with a backend. |
| `OLLA_PROXY_CONNECTION_KEEP_ALIVE` | `proxy.connection_keep_alive` | Go duration string. TCP keep-alive interval for backend connections. |
| `OLLA_PROXY_RETRY_ENABLED` | `proxy.retry.enabled` | `true` (default) or `false`. |
| `OLLA_PROXY_RETRY_MAX_ATTEMPTS` | `proxy.retry.max_attempts` | Integer. `0` tries every eligible endpoint once. |
| `OLLA_PROXY_RETRY_NON_IDEMPOTENT` | `proxy.retry.non_idempotent` | `true` (default) or `false`. |
| `OLLA_PROXY_STICKY_SESSIONS_ENABLED` | `proxy.sticky_sessions.enabled` | Only the master switch is exposed. Other sticky-session fields are YAML-only. |

### Logging and Diagnostics

The variables below override the `logging:` config section and take effect **after** the YAML config is parsed. For the bootstrap logger (before config load), use `OLLA_LOG_LEVEL` and the `OLLA_LOG_*` file-rotation vars in the [Bootstrap and Runtime](#bootstrap-and-runtime-read-in-maingo) table above.

| Variable | Maps to | Notes |
|---|---|---|
| `OLLA_LOGGING_LEVEL` | `logging.level` | Runtime log level. Overrides `logging.level` in YAML. |
| `OLLA_LOGGING_FORMAT` | `logging.format` | `json` or `text`. Overrides `logging.format` in YAML. |
| `OLLA_SHOW_NERD_STATS` | `engineering.show_nerdstats` | `true`/`false`. Prints memory/GC/goroutine stats on shutdown. |

### Model Registry

| Variable | Maps to | Notes |
|---|---|---|
| `OLLA_MODEL_REGISTRY_TYPE` | `model_registry.type` | Currently only `memory`. |
| `OLLA_MODEL_UNIFIER_ENABLED` | `model_registry.enable_unifier` | `true`/`false`. |

### Translators

| Variable | Maps to | Notes |
|---|---|---|
| `OLLA_TRANSLATORS_ANTHROPIC_ENABLED` | `translators.anthropic.enabled` | Master switch for the Anthropic Messages API translator. |
| `OLLA_TRANSLATORS_ANTHROPIC_PASSTHROUGH_ENABLED` | `translators.anthropic.passthrough_enabled` | Set `false` to force every request through the translation pipeline regardless of backend capability. |
| `OLLA_TRANSLATORS_ANTHROPIC_MAX_MESSAGE_SIZE` | `translators.anthropic.max_message_size` | Bytes. |

### Example

```bash
# Run on port 8080 with the Olla engine, profiling enabled, plain text logs for CI.
OLLA_SERVER_PORT=8080 \
OLLA_PROXY_ENGINE=olla \
OLLA_ENABLE_PROFILER=true \
OLLA_PRETTY_LOGS=false \
./olla
```

## Duration Format

Duration values use Go duration syntax:

- `s` - seconds (e.g., `30s`)
- `m` - minutes (e.g., `5m`)
- `h` - hours (e.g., `2h`)
- `ms` - milliseconds (e.g., `500ms`)
- `us` - microseconds (e.g., `100us`)

Examples:

- `30s` - 30 seconds
- `5m` - 5 minutes
- `1h30m` - 1 hour 30 minutes
- `500ms` - 500 milliseconds

## Default Configuration

Complete default configuration:

```yaml
server:
  host: "localhost"
  port: 40114
  read_timeout: 10m
  read_header_timeout: 10s
  write_timeout: 0s
  # idle_timeout: 0s  # Optional (0 = use read_timeout)
  shutdown_timeout: 2s
  root_routes: true
  request_logging: true
  request_limits:
    max_body_size: 104857600   # 100MB; 512MB with clients
    max_header_size: 1048576   # 1MB
  rate_limits:
    global_requests_per_minute: 1000   # 0 (off) with clients
    per_ip_requests_per_minute: 100    # 0 (off) with clients
    health_requests_per_minute: 1000
    burst_size: 50
    cleanup_interval: 5m
    trust_proxy_headers: false
    trusted_proxy_cidrs:
      - "127.0.0.0/8"
      - "10.0.0.0/8"
      - "172.16.0.0/12"
      - "192.168.0.0/16"

proxy:
  engine: "olla"
  profile: "auto"
  load_balancer: "priority"
  connection_timeout: 3s
  response_timeout: 1h
  read_timeout: 1h
  response_header_timeout: 1h
  connection_keep_alive: 5s
  tls_handshake_timeout: 10s
  queue: {enabled: true, max_wait: 20m}
  context_fit: {enabled: true}
  model_affinity: {hot_overflow: 2, swap_protect: 10m, load_empty_at_percent: 50}
  sticky_sessions:
    enabled: true
    idle_ttl_seconds: 14400
    key_sources: ["conversation", "session_header"]
  # retry:
  #   enabled: true
  #   max_attempts: 0         # 0 = every eligible endpoint once
  #   non_idempotent: true    # false = POST/PATCH/DELETE not replayed after a connection failure
  # DEPRECATED - max_retries and retry_backoff do nothing; use retry above
  # stream_buffer_size: 8192  # Unset: the engine default applies (Olla 64KiB, Sherpa 8KiB)

discovery:
  type: "static"
  refresh_interval: 30s
  health_tick_interval: 1s
  model_discovery:
    enabled: true
    interval: 1m
    timeout: 30s
    concurrent_workers: 5
    retry_attempts: 3
    retry_backoff: 1s
  static:
    endpoints: []

model_registry:
  type: "memory"
  enable_unifier: true
  routing_strategy:
    type: "strict"
    options:
      fallback_behavior: "compatible_only"
      discovery_timeout: 2s
      discovery_refresh_on_miss: false
  unification:
    stale_threshold: 24h
    cleanup_interval: 10m

translators:
  anthropic:
    enabled: true
    passthrough_enabled: true
    max_message_size: 10485760   # 10MB
    inspector:
      enabled: false
      output_dir: "logs/inspector/anthropic"
      session_header: "X-Session-ID"

logging:
  level: "info"
  format: "json"
  output: "stdout"

engineering:
  show_nerdstats: false
```

## Validation

Olla validates configuration on startup:

- Required fields are checked
- URLs must be valid
- Durations must parse correctly
- Endpoints must have unique names
- Ports must be in valid range (1-65535)
- CIDR blocks must be valid

Additionally, Olla's `Validate()` method catches dangerous zero or empty configuration values that would cause panics or silent failures at runtime. It runs after all config sources (file, environment overrides) have been merged, so the final state is what gets checked. The following conditions produce clear error messages at startup:

- `proxy.engine` is empty
- `proxy.load_balancer` is empty
- `discovery.type` is empty
- `server.port` is zero or negative
- When `model_discovery.enabled` is `true`: `interval`, `concurrent_workers`, or `timeout` is zero

### Validating configuration

Run `olla --validate-config` (optionally with `-c <path>`) to check `config.yaml`, `config/models.yaml` and every provider profile without starting the server:

```text
Olla Configuration Validation
==============================
[OK]   config.yaml  loaded from config/config.local.yaml
[OK]   models.yaml  loaded from config/models.yaml
[OK]   profiles     11 profile(s) loaded

Result: PASS - all configuration files are valid
```

Each line is `[OK]`, `[WARN]` (usable but with issues, e.g. a `models.yaml` candidate that failed to parse before a later candidate succeeded), or `[FAIL]` (unusable). Exit code is `0` only when everything is clean; `1` if any file that exists fails to parse or is unusable. This is stricter than the running server, which warns and falls back to defaults for the same failures rather than refusing to start. Use it in CI or as a pre-restart check before deploying a config change.

Unknown keys in `config.yaml` (typos, or keys Olla does not read) do not affect the result or exit code. They are listed after the per-source lines so they are easy to spot:

```text
Ignored keys in config/config.yaml (2) - not read by Olla, no effect on the result:
         - proxy.engnie (line 12)
         - server.rate_limit (line 20)
```

Each key is listed once, and at most 100 are shown, followed by `and N more` when there are others. The same keys are logged as a single WARN line when the server starts, capped the same way. Only the main config is checked, not `models.yaml` or profiles. Top-level keys starting with `x-` are skipped, so they can hold YAML anchors.

Lines with `[NOTE]` name the [clients that may use all endpoints](clients.md#all-hosts). They do not affect the result either.

## Next Steps

- [Configuration Examples](examples.md) - Common configurations
- [Best Practices](practices/overview.md) - Production recommendations
- [Environment Variables](#environment-variables) - Override configuration
