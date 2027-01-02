# System Endpoints

Internal endpoints for health monitoring, system status, and process information.

> :memo: For a glanceable view of most of this data, see the [Admin Dashboard](../configuration/dashboard.md), a read-only web UI served at `/`.

## Endpoints Overview

| Method | URI | Description |
|--------|-----|-------------|
| GET | `/version` | Get Olla version information |
| GET | `/internal/health` | Health check endpoint |
| GET | `/internal/status` | System status and statistics |
| GET | `/internal/metrics` | Prometheus metrics (same data as `/internal/status` and `/internal/stats/models`) |
| GET | `/internal/status/endpoints` | Detailed endpoint status |
| GET | `/internal/status/models` | Model registry status |
| GET | `/internal/stats/models` | Model usage statistics |
| GET | `/internal/stats/translators` | Translator usage and performance statistics |
| GET | `/internal/stats/queue` | [Running and waiting requests](../concepts/queueing.md#watching-it), only a client's own with a client key |
| GET | `/internal/stats/requests` | [What requests do and how long turns take](#get-internalstatsrequests), only a client's own with a client key |
| GET | `/internal/stats/history` | [What groups of requests took over time](#get-internalstatshistory), never with a client key |
| GET | `/internal/stats/sticky` | Sticky session statistics (returns `{"enabled":false}` when sticky sessions are disabled) |
| GET | `/internal/process` | Process information and metrics |

---

## GET /version

Get version information about the running Olla instance.

### Request

```bash
curl -X GET http://localhost:40114/version
```

### Response

```json
{
  "name": "Cholla",
  "version": "0.10.0",
  "based_on": "Olla 0.2.0",
  "edition": "Community",
  "description": "The AI Proxy for your LLMs",
  "build": {
    "commit": "abc123def",
    "date": "2026-04-15T10:00:00Z",
    "go_version": "go1.27.4",
    "platform": "linux/amd64"
  },
  "capabilities": ["load_balancing", "health_checking", "rate_limiting"],
  "capabilities_experimental": ["translation_anthropic"],
  "supported_backends": ["ollama", "lm_studio", "vllm", "llamacpp"],
  "api": {
    "version": "v1",
    "endpoints": {
      "health": "/internal/health",
      "metrics": "/internal/metrics",
      "status": "/internal/status",
      "process": "/internal/process",
      "version": "/version"
    }
  },
  "links": {
    "homepage": "https://github.com/ksanislo/cholla",
    "documentation": "https://github.com/ksanislo/cholla#readme",
    "releases": "https://github.com/ksanislo/cholla/releases",
    "upstream": "https://github.com/thushan/olla"
  }
}
```

### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Application name |
| `version` | string | Cholla's [version](../about/versions.md) |
| `based_on` | string | The program that Cholla is a fork of, with its version |
| `edition` | string | Build edition |
| `description` | string | Application description |
| `build` | object | Build metadata |
| `build.commit` | string | Git commit hash |
| `build.date` | string | Build timestamp |
| `build.go_version` | string | Go toolchain version used to build |
| `build.platform` | string | OS/arch the binary is running on |
| `capabilities` | array | Stable capabilities advertised by this build |
| `capabilities_experimental` | array | Experimental capabilities advertised by this build |
| `supported_backends` | array | Backend types this build supports |
| `api` | object | API metadata |
| `api.version` | string | Public API version |
| `api.endpoints` | object | Map of named endpoints to their paths |
| `links` | object | Project links (homepage, documentation, releases, upstream) |

---

## GET /internal/health

Health check endpoint for monitoring Olla's availability and backend connectivity.

### Request

```bash
curl -X GET http://localhost:40114/internal/health
```

### Response

```json
{
  "status": "healthy"
}
```

### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `status` | string | Always `"healthy"` when the process is responding. The endpoint always returns HTTP 200 with this body; it confirms the process is alive but does not reflect backend health. |

> :memo: For per-endpoint health, request statistics, and proxy configuration, use [`/internal/status`](#get-internalstatus) or `/internal/status/endpoints`.

---

## GET /internal/status

Detailed system status including statistics, configuration, and model information.

### Request

```bash
curl -X GET http://localhost:40114/internal/status
```

### Response

```json
{
  "timestamp": "2026-04-15T10:30:00Z",
  "endpoints": [
    {
      "id": "7k1la9",
      "name": "local-ollama",
      "url": "http://localhost:11434",
      "status": "healthy",
      "priority": 100,
      "success_rate": "99.6%",
      "avg_latency": "120ms",
      "avg_latency_ms": 120,
      "min_latency_ms": 85,
      "max_latency_ms": 240,
      "traffic": "1.2 GB",
      "connections": 2,
      "requests": 1200,
      "last_check": "2 seconds ago",
      "health_check_at": "2026-04-15T10:29:58Z",
      "next_check": "in 3 seconds",
      "next_check_at": "2026-04-15T10:30:03Z",
      "issues": "",
      "models": { "last_updated": "2026-04-15T10:25:00Z", "count": 3 }
    }
  ],
  "proxy": {
    "engine": "olla",
    "profile": "auto",
    "balancer": "least-connections"
  },
  "security": {
    "status": "normal",
    "blocked_ips": 0,
    "violations": { "rate_limits": 0, "size_limits": 0 }
  },
  "system": {
    "status": "healthy",
    "endpoints_up": "2/2",
    "success_rate": "99.2%",
    "avg_latency": "125ms",
    "total_traffic": "1.5 GB",
    "uptime": "2h30m15s",
    "start_time": "2026-04-15T08:00:00Z",
    "version": "0.10.0",
    "commit": "abc123de",
    "based_on": "Olla 0.2.0",
    "active_connections": 3,
    "security_violations": 0,
    "total_requests": 1523,
    "total_failures": 12,
    "has_traffic": true
  }
}
```

### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `timestamp` | string | RFC3339 timestamp at which the response was generated. Excluded from the ETag hash so it does not churn every poll |
| `endpoints` | array | Per-endpoint runtime view (see below) |
| `proxy` | object | Active proxy configuration: `engine`, `profile`, `balancer` |
| `security` | object | Security posture: `status`, `blocked_ips`, `violations.{rate_limits, size_limits}` |
| `system` | object | Aggregate system summary (see below) |

**`endpoints[]` fields**:

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Opaque identifier derived from the sanitised URL (scheme+host+port+path). Stable across restarts and credential rotation for endpoints with a distinct name or a distinct sanitised URL. Siblings that share a sanitised form get a positional `-N` suffix, which can renumber if such a sibling is later added, removed, or renamed. Treat it as a process/config-relative anchor for the dashboard, not a durable database identifier |
| `name` | string | Endpoint name from config |
| `url` | string | Sanitised endpoint URL. Userinfo, query string, and fragment are stripped before this is surfaced, so credentials configured via `auth:` never appear here |
| `status` | string | Endpoint health: `healthy`, `unhealthy`, `offline` |
| `priority` | integer | Configured priority (higher is preferred) |
| `success_rate` | string | Human-readable success percentage, or `"N/A"` when the endpoint has handled no traffic. A backend `5xx` counts as a failure; a `4xx` (including `429`) does not |
| `avg_latency` | string | Human-readable average latency |
| `avg_latency_ms` | integer \| omitted | Average proxy latency in milliseconds. Omitted when the endpoint has no traffic |
| `min_latency_ms` | integer | Minimum proxy latency in milliseconds. `0` when the endpoint has no traffic |
| `max_latency_ms` | integer | Maximum proxy latency in milliseconds. `0` when the endpoint has no traffic |
| `traffic` | string | Human-readable total bytes proxied (`"0 B"` with no traffic) |
| `connections` | integer | Active connections to this endpoint |
| `requests` | integer | Total proxy requests routed to this endpoint |
| `last_check` | string | Human-readable relative time since the last health check (e.g. `"2 seconds ago"`) |
| `health_check_at` | string \| omitted | RFC3339 timestamp of the last health check. Omitted until the first check runs |
| `next_check` | string | Human-readable relative time until the next scheduled health check |
| `next_check_at` | string \| omitted | RFC3339 timestamp of the next scheduled health check |
| `issues` | string | Comma-separated issue summary (`unavailable`, `unstable`, `low success rate`, `high latency`), or empty when healthy |
| `models.last_updated` | string | RFC3339 timestamp of the last model discovery sync |
| `models.count` | integer | Number of models discovered on this endpoint |

The `last_check`, `next_check`, and relative strings on every status payload render with one-second granularity and are excluded from the ETag hash; the corresponding `*_at` absolute timestamps are the stable fields to diff against.

**`system` fields**:

| Field | Type | Description |
|-------|------|-------------|
| `status` | string | Aggregate status: `healthy`, `degraded`, `critical`. With no proxy traffic, derived purely from endpoint health so a healthy fresh boot no longer reports `critical` |
| `endpoints_up` | string | Healthy / total endpoint count, human-readable |
| `success_rate` | string | Aggregate proxy success percentage, or `"N/A"` when `has_traffic` is false. A backend `5xx` counts as a failure; a `4xx` (including `429`) does not |
| `avg_latency` | string | Human-readable average proxy latency |
| `total_traffic` | string | Human-readable total bytes proxied |
| `uptime` | string | Human-readable process uptime (relative, excluded from the ETag hash) |
| `start_time` | string | RFC3339 process start time (absolute, hashed) |
| `version` | string | Cholla's [version](../about/versions.md) |
| `commit` | string | Commit it was built from |
| `based_on` | string | The program that Cholla is a fork of, with its version |
| `active_connections` | integer | Total active connections across all endpoints |
| `security_violations` | integer | Total rate-limit + size-limit violations |
| `total_requests` | integer | Total proxy requests since startup |
| `total_failures` | integer | Total failed proxy requests since startup: connection, timeout and streaming errors, plus responses where the backend returned a `5xx` |
| `has_traffic` | boolean | Always present. `false` on a fresh boot or when `total_requests` is zero; lets clients branch on the no-traffic state without parsing `success_rate` |

### Conditional requests and compression

The `/internal/status`, `/internal/status/endpoints`, and `/internal/status/models` JSON routes all participate in conditional GET:

- **Weak ETag.** Every `200` response carries an `ETag` header of the form `W/"<base36>"`, a 64-bit FNV-1a hash rendered in base36. It is a **weak** validator per RFC 7232: the hash covers the operator-visible state but deliberately excludes every per-second relative string (`uptime`, `last_check`, `next_check`, `last_seen`, `last_model_sync`) and the top-level `timestamp`. Two payloads a second apart under unchanged state hash identically, but the hash is not a byte-for-byte content identity.
- **`If-None-Match` uses weak comparison.** Echo the previously seen `ETag` value verbatim (including the `W/` prefix) and a matching value returns a bare `304` with no body and no `Content-Encoding`. The `*` wildcard and a list of validators are accepted; oversized `If-None-Match` headers (over 1 KiB) are treated as no-match to bound parsing.
- **`Cache-Control: private, no-cache`.** Both the `200` and `304` responses carry this header. `private` marks the payload unsuitable for any shared cache; `no-cache` (not `no-store`) permits the client to store the body but requires revalidation before reuse, which is exactly the `If-None-Match` round trip above - a client stores the last `200`, then revalidates on the next poll and gets a bare `304` when nothing changed.
- **gzip.** Send `Accept-Encoding: gzip` with a non-zero q-value and responses above 256 bytes are compressed, with `Content-Encoding: gzip` set and `Content-Length` dropped. `Vary: Accept-Encoding` is set on **every** response from a gzip-wrapped route, including identity responses, so a shared cache cannot serve a gzipped representation to a client that did not negotiate one. `304` responses and `text/event-stream` responses are never gzipped.
- **Embedded dashboard assets use a separate strong ETag.** Files under `/internal/ui/` carry a quoted SHA-256 prefix (`"<hex>"`, no `W/`) derived from the embedded bytes; this is a true content identity because `embed.FS` is immutable for the life of the process. Do not confuse the two schemes: status JSON is weak, dashboard assets are strong.

---

## GET /internal/status/endpoints

Per-endpoint runtime view, focused on health, latency, and model discovery. Carries the same `id`, `url`, and weak-ETag semantics as `/internal/status` (see [Conditional requests and compression](#conditional-requests-and-compression)).

### Request

```bash
curl -X GET http://localhost:40114/internal/status/endpoints
```

### Response

```json
{
  "timestamp": "2026-04-15T10:30:00Z",
  "total_count": 3,
  "healthy_count": 3,
  "routable_count": 3,
  "endpoints": [
    {
      "id": "7k1la9",
      "name": "local-ollama",
      "url": "http://localhost:11434",
      "type": "ollama",
      "status": "healthy",
      "priority": 100,
      "model_count": 3,
      "request_count": 1200,
      "success_rate": "99.6%",
      "min_latency_ms": 85,
      "max_latency_ms": 240,
      "avg_latency_ms": 120,
      "active_connections": 2,
      "health_check": "2 seconds ago",
      "health_check_at": "2026-04-15T10:29:58Z",
      "response_time": "85ms",
      "next_check_at": "2026-04-15T10:30:03Z",
      "last_model_sync": "5 minutes ago",
      "last_model_sync_at": "2026-04-15T10:25:00Z",
      "issues": ""
    }
  ]
}
```

An endpoint that reports its loaded models also has `loaded_models`, which is empty when none is loaded, and with a ranking file the response has `model_ranking`: the ranking and tasks in force, and what is wrong with the file, if anything. See [Model Ranking and Tasks](../concepts/model-ranking.md#seeing-what-happens). `config` says when the clients and endpoints in force were read (`loaded_at`) from which `file`, the `error` that keeps the file as it is now from being used, and which changed settings [need a restart](../configuration/clients.md#changes) (`needs_restart`). `unknown_names` says what answers chats with a name that nothing knows (`answered_by`, see [Default Model](../configuration/reference.md#default-model)), whether no host has that (`unavailable`), and which such `names` were used. A Saguaro that [lists its models](../integrations/backend/saguaro.md#installed-models) has `installed_models`: those it could load, with what is known of them. From 1.4.5 on it also has `host`: `started_at`, the last load `error`, a `load` under way, why it is `blocked`, its `hardware` (cards and memory in bytes, `vram_other` is what other programs use) and `priority_range`. `host` also has the `program` and `version` that a Saguaro or a [linked gateway](../concepts/peers.md) reports, and `version_differs` when a gateway's version differs from this one's in the first two numbers. Each endpoint has `recent`: what it did over the last 5 minutes. `window_s` are the seconds the rates cover, `turns` and `turns_per_min` the requests that ended with an answer, `read_tps` the prompt tokens really read, without the cached ones, over the time spent reading them and summed over the window, not a mean of means, `write_tps` the same for the output tokens, what one chat gets, and `total_write_tps` what the endpoint wrote in all per second, running answers included, where several answers ran at once. A rate that nothing was measured for is left out, never 0. `last` holds the last known speeds and when, for a window with nothing in it. Requests that others sent to the endpoint directly count only where this Olla asks the endpoint for its list of requests, which it does when it routes to the endpoint, when others have ranks running there or when the ranking watches one of its models; an endpoint that never comes into any of those shows nothing of them. A linked gateway has none; its hosts carry their own. Clients with a key see none of these.

A linked gateway has `peer: true`. One that [shows its hosts](../concepts/peers.md#hosts) has them in `hosts`, each with `id`, `name`, `type`, `status`, `places` and the same fields about its models and machine as an endpoint. They are not counted as endpoints, and a client does not see them. `join_at_percent` is there where it is set.

### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `timestamp` | string | RFC3339 timestamp at which the snapshot was taken |
| `total_count` | integer | Configured endpoint count |
| `healthy_count` | integer | Healthy endpoint count |
| `routable_count` | integer | Endpoints eligible to receive traffic |
| `endpoints[]` | array | Per-endpoint summary (see below) |

**`endpoints[]` fields**:

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Opaque identifier derived from the sanitised URL; identical to the `id` on `/internal/status` and to the matching entry in `endpoint_ids` on `/internal/status/models` for the same endpoint from the same snapshot. Stable across restarts and credential rotation for endpoints with a distinct name or a distinct sanitised URL, but positional `-N` suffixes can renumber when sanitised-URL siblings are added, removed, or renamed |
| `name` | string | Endpoint name from config |
| `url` | string | Sanitised endpoint URL (userinfo, query, and fragment stripped) |
| `type` | string | Backend profile type (e.g. `ollama`, `vllm`, `lm-studio`) |
| `status` | string | `healthy`, `unhealthy`, or `offline` |
| `priority` | integer | Configured priority (higher is preferred) |
| `model_count` | integer | Number of models discovered on this endpoint |
| `request_count` | integer | Total proxy requests routed to this endpoint |
| `success_rate` | string | Human-readable success percentage, or `"N/A"` with no traffic |
| `min_latency_ms` | integer | Minimum proxy latency in milliseconds. `0` with no traffic |
| `max_latency_ms` | integer | Maximum proxy latency in milliseconds. `0` with no traffic |
| `avg_latency_ms` | integer \| omitted | Average proxy latency in milliseconds. Omitted when the endpoint has no traffic |
| `active_connections` | integer | Active connections to this endpoint |
| `health_check` | string | Human-readable relative time since the last health check. Omitted until the first check runs |
| `health_check_at` | string \| omitted | RFC3339 timestamp of the last health check |
| `response_time` | string \| omitted | Human-readable latency of the most recent health probe. Omitted when no probe has completed |
| `next_check_at` | string \| omitted | RFC3339 timestamp of the next scheduled health check |
| `last_model_sync` | string \| omitted | Human-readable relative time since the last model discovery sync |
| `last_model_sync_at` | string \| omitted | RFC3339 timestamp of the last model discovery sync |
| `issues` | string \| omitted | Issue summary (`unavailable`, `unstable`, `low success rate`), or omitted when healthy |

Endpoints are sorted by priority (descending), then health (healthy first), then name, then `id`, so equal-priority endpoints do not reshuffle between polls under map iteration randomisation.

---

## GET /internal/status/models

Discovered model inventory, optionally grouped by family. Carries the same weak-ETag semantics as the other status routes (see [Conditional requests and compression](#conditional-requests-and-compression)).

### Request

```bash
curl -X GET http://localhost:40114/internal/status/models
curl -X GET "http://localhost:40114/internal/status/models?detailed=true&group=family"
curl -X GET "http://localhost:40114/internal/status/models?catalogue=true"
```

Query parameters:

- `detailed=true` together with `group=family` adds a `model_groups` array grouping models by family with per-group endpoint lists.
- `catalogue=true` adds a [`catalogue`](#model-catalogue) of every model and what each endpoint has of it. The dashboard's Models page is made from it.
- Without those parameters, only `recent_models` and `models_by_family` are returned.

### Response

```json
{
  "timestamp": "2026-04-15T10:30:00Z",
  "total_models": 12,
  "total_families": 3,
  "total_endpoints": 3,
  "models_by_family": {
    "llama": ["llama3.2", "llama3.2:1b"],
    "qwen": ["qwen2.5:7b"],
    "unknown": ["custom-model"]
  },
  "recent_models": [
    {
      "name": "llama3.2",
      "type": "llm",
      "family": "llama",
      "params": "3B",
      "quant": "Q4_0",
      "size": "1.8 GB",
      "last_seen": "5 minutes ago",
      "last_seen_at": "2026-04-15T10:25:00Z",
      "endpoints": ["local-ollama"],
      "endpoint_ids": ["7k1la9"],
      "aliases": ["llama3"],
      "capabilities": ["text_generation", "chat"]
    }
  ]
}
```

### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `timestamp` | string | RFC3339 timestamp at which the snapshot was taken |
| `total_models` | integer | Distinct model count across all endpoints |
| `total_families` | integer | Distinct model family count |
| `total_endpoints` | integer | Endpoints that reported at least one model |
| `models_by_family` | object | Family name to sorted list of model names. A family that no backend reports is read from the name; what is left goes under `"unknown"` |
| `recent_models` | array | Up to 10 models sorted by descending `last_seen_at` |
| `catalogue` | object \| omitted | [Every model against every endpoint](#model-catalogue). Only present when `catalogue=true` |
| `model_groups` | array \| omitted | Per-family groups with detailed model records. Only present when `detailed=true&group=family` |

**`recent_models[]` / `model_groups[].models[]` fields**:

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Model name as reported by the backend |
| `type` | string \| omitted | Model type (`llm`, `vlm`, `embeddings`, `reranker`, `classifier`) when the backend reports one |
| `family` | string \| omitted | Inferred model family |
| `params` | string \| omitted | Parameter size label |
| `quant` | string \| omitted | Quantisation label |
| `size` | string \| omitted | Human-readable size on disk |
| `last_seen` | string | Human-readable relative time since the model was last seen (excluded from the ETag hash) |
| `last_seen_at` | string \| omitted | RFC3339 timestamp the model was last seen (absolute, hashed). When the same model is hosted on several endpoints, the newest `last_seen_at` wins |
| `endpoints` | []string | Sorted display names of every endpoint hosting this model |
| `endpoint_ids` | []string \| omitted | Opaque, process/config-relative endpoint anchors for every endpoint hosting this model, positionally paired with `endpoints`. Not durable database identifiers - the value is derived from the sanitised URL and positional `-N` suffixes can renumber when sanitised-URL siblings are added, removed, or renamed (see the [ID derivation contract](../about/release-notes.md#breaking-endpoint-id-derivation-changed)). Use this slice (not the names) as the click-through key to `/internal/status/endpoints`, since two endpoints can share a display name |
| `aliases` | []string \| omitted | Other identifiers for the same unified model (alias names plus the canonical unified ID). Empty when the registry has no unified view or the model has a single identifier |
| `capabilities` | []string \| omitted | Inferred capabilities (`text_generation`, `chat`, `vision`, `multimodal`, `embeddings`, `vector_search`, `rerank`, `classification`, `long_context`, `high_precision`) |
| `active_params` | string \| omitted | Parameters used per token, for a mixture of experts |
| `guessed` | []string \| omitted | Which of `family`, `params`, `active_params` and `quant` were read from the model's name, because no endpoint gave them |
| `images` | boolean \| omitted | Whether an endpoint reads images with it |
| `level` | integer \| omitted | Place in the ranking, 1 for the best |
| `tasks` | []string \| omitted | Tasks that the model may answer |
| `hosts` | array \| omitted | Per endpoint: `name`, `id` (as in `endpoint_ids`), `state` (`loaded`, `installed`, `loading` or `offline`; omitted if the endpoint does not say), `paused`, `quant`, `context`, `slots`, `images`, `video`, `tools`, `thinking`, `thinking_levels`, `read_tps`, `write_tps`, `load_s`, `load_failed`, `error` |

#### Model catalogue

`catalogue`, only there with `catalogue=true`, sets every model against every endpoint. It also has the models that a [`model_filter`](../configuration/filters.md) keeps away, and those that only the ranking names:

```json
"catalogue": {
  "hosts": [
    {"name": "workstation", "id": "k3x9q", "status": "healthy", "lists": "installed", "clients": ["agents", "voice"],
     "model_filter": {"exclude": ["*-uncut"]}},
    {"name": "old-box", "id": "b7t2m", "status": "healthy", "paused": "held", "lists": "loaded", "clients": ["agents"]}
  ],
  "models": [
    {"name": "Qwen3-32B-Q4_K_M", "params": "32B", "level": 1, "tasks": ["coding"],
     "marks": [{"state": "loaded", "free": 3}, {"state": "unknown"}]}
  ]
}
```

| Field | Description |
|-------|-------------|
| `hosts[].lists` | What the endpoint's list of models covers: `installed`, everything it can run; `loaded`, only the model that it runs, as with a Saguaro before 1.4.5; `offered`, what a [linked Olla](../concepts/peers.md) can do with all of its hosts. Omitted if it has not sent a list |
| `hosts[].status`, `paused`, `only_when_loaded`, `model_filter`, `peer` | Health, why it takes no new requests, and its settings |
| `hosts[].clients` | Names of the clients that may use it. Omitted without client keys |
| `hosts[].all_clients` | `true` if these are all clients that there are. Omitted otherwise |
| `models[]` | As in `recent_models[]`, best level first. A model has one row, whatever other names endpoints have for it; names of tasks have none |
| `models[].marks[]` | One for each of `hosts`, in that order |
| `marks[].state` | `loaded`, `installed`, `loading`, `offline`, `available` (listed, and the endpoint does not say whether it is loaded), `absent`, or `unknown`, where the endpoint does not list what it has |
| `marks[].free` | How many requests a loaded model could take now. Omitted without a limit, and while the endpoint is paused |
| `marks[].kept_away` | Why requests do not get the model there: `model_filter`, with the part of the filter in `rule`; `own_name`, for a name of a linked Olla that [means something else here](../concepts/peers.md#names); `only_when_loaded`; or `load_failed`, for a while after a failed load |

A host behind a [linked gateway](../concepts/peers.md#hosts) comes after it in `hosts`, with the gateway's name in `via` and its `id` in `via_id`. A client does not get those.

A [client](../configuration/clients.md) sees only its own endpoints, without `images`, `level`, `tasks` and `hosts`, and `params`, `quant` and `size` only from discovery or the name. Its `catalogue` has no `clients`, `model_filter` and `rule`, and none of the models that it cannot use on any endpoint. What a filter keeps away counts for it as not there, also a filtered name of a model that it may use.

A model hosted on several endpoints has its scalar metadata (`family`, `params`, `quant`, `capabilities`, `size`) merged prefer-non-empty: the endpoint with the lowest sorted URL populates each empty field, and conflicting non-empty values keep the one already on the summary. This keeps the ETag stable across polls despite randomised map iteration.

**`model_groups[]` fields**:

| Field | Type | Description |
|-------|------|-------------|
| `family` | string | Family name, or `"unknown"` |
| `models` | array | Detailed model records in this family |
| `endpoints` | []string | Sorted display names of every endpoint hosting any model in this family |
| `model_count` | integer | Number of models in this family |

---

## GET /internal/metrics

Prometheus text exposition of the same operational data as [`/internal/status`](#get-internalstatus) and [`/internal/stats/models`](#get-internalstatsmodels). Use this endpoint for Prometheus, Grafana Agent, or VictoriaMetrics scraping.

### Request

```bash
curl -X GET http://localhost:40114/internal/metrics
```

### Response

Content-Type: `text/plain; version=0.0.4; charset=utf-8`

```text
# HELP olla_requests_total Total proxy requests processed
# TYPE olla_requests_total counter
olla_requests_total 1523
# HELP olla_endpoints_healthy Number of healthy endpoints
# TYPE olla_endpoints_healthy gauge
olla_endpoints_healthy 2
# HELP olla_model_requests_total Total requests for a model
# TYPE olla_model_requests_total counter
olla_model_requests_total{model="llama3.2"} 1200
```

### Metrics exposed

| Metric | Type | Description |
|--------|------|-------------|
| `olla_info` | gauge | Build and proxy config (`version`, `commit`, `engine`, `profile`, `balancer` labels) |
| `olla_system_status` | gauge | Overall status: `2`=healthy, `1`=degraded, `0`=critical |
| `olla_endpoints_total` | gauge | Total configured endpoints |
| `olla_endpoints_healthy` | gauge | Healthy endpoint count |
| `olla_success_rate_percent` | gauge | Proxy success rate |
| `olla_avg_latency_ms` | gauge | Average proxy latency (ms) |
| `olla_total_traffic_bytes` | gauge | Total traffic (bytes) |
| `olla_uptime_seconds` | gauge | Process uptime |
| `olla_active_connections` | gauge | Active connections |
| `olla_requests_total` | counter | Total proxy requests |
| `olla_failures_total` | counter | Total failed requests, backend `5xx` responses included |
| `olla_security_*` | gauge/counter | Security posture and violations |
| `olla_endpoint_up` | gauge | Endpoint health (`endpoint`, `status` labels; value `1`=up) |
| `olla_endpoint_*` | gauge/counter | Per-endpoint stats (`endpoint` label only) |
| `olla_models_*` | gauge/counter | Aggregate model stats (same summary as `/internal/stats/models`) |
| `olla_model_*` | gauge/counter | Per-model stats (`model` label) |
| `olla_model_endpoint_*` | gauge/counter | Per-model, per-endpoint stats (`model`, `endpoint` labels) |

> :memo: Translator-specific metrics remain on [`/internal/stats/translators`](#get-internalstatstranslators). Model routing and usage metrics from `/internal/stats/models` are included in `/internal/metrics`; scrape `/internal/stats/translators` separately if you need translation passthrough rates.

### Prometheus scrape config

```yaml
scrape_configs:
  - job_name: olla
    static_configs:
      - targets: ['localhost:40114']
    metrics_path: /internal/metrics
```

> :memo: When running Olla in Docker, bind the server to all interfaces (`server.host: "0.0.0.0"` or `OLLA_SERVER_HOST=0.0.0.0`) so published ports are reachable from the host.

---

## GET /internal/stats/models

Model usage statistics including per-model request counts, latency, routing effectiveness, and optional per-endpoint breakdowns. The same data is exposed in Prometheus format on [`/internal/metrics`](#get-internalmetrics) as `olla_models_*`, `olla_model_*`, and `olla_model_endpoint_*` series.

### Request

```bash
curl -X GET http://localhost:40114/internal/stats/models
curl -X GET "http://localhost:40114/internal/stats/models?include_endpoints=true&include_summary=true"
```

Query parameters: `include_endpoints=true` adds per-endpoint breakdown per model; `include_summary=true` adds aggregated endpoint summaries.

---

## GET /internal/stats/requests

Running requests, how long turns take per model and host and per task, and the last requests that ended. [Request statistics](../concepts/request-statistics.md) explains the numbers. A client's key shows that client's requests only.

### Request

```bash
curl "http://localhost:40114/internal/stats/requests?recent=10"
```

`recent` is how many ended requests are listed, from 0 to 500. Default: 50. The sums (`models`, `tasks`, `kept`) are worked out at most every two seconds for each client.

### Response

```json
{
  "since": "2026-12-30T08:00:00Z",
  "live": [
    {"started": "2026-12-30T10:00:00Z", "id": "brave_llama_1", "state": "writing", "model": "coder", "host": "gpu-1", "client": "alice",
     "task": "coding", "chat": "3f9c", "wait_s": 0.1, "write_tps": 41.5, "prompt_tokens": 52000, "cached_tokens": 50000,
     "output_tokens": 310, "total_s": 9.4, "attempts": 1}
  ],
  "models": [
    {"model": "coder", "host": "gpu-1", "count": 210, "ends": {"answer": 60, "tool_call": 145, "client_gone": 5},
     "turn_s": {"mean": 14.2, "median": 9.8, "p90": 31, "samples": 205},
     "wait_s": {"mean": 0.6, "median": 0.1, "p90": 1.2, "samples": 205},
     "output_tokens": {"mean": 420, "median": 260, "p90": 980, "samples": 205},
     "uncached_tokens": {"mean": 2900, "median": 1100, "p90": 7600, "samples": 205},
     "read_tps": 910, "write_tps": 40.2,
     "turns_per_chat": {"mean": 20.5, "median": 18, "p90": 40, "samples": 10},
     "chat_s": {"mean": 291, "median": 250, "p90": 600, "samples": 10},
     "estimate": {"seconds": 14.2, "samples": 205},
     "classes": [{"class": "<8k", "count": 190, "ends": {"answer": 50, "tool_call": 140}}]}
  ],
  "tasks": [],
  "kept": 210,
  "recent": [],
  "limit": 20000
}
```

### Response Fields

A number that is not known is left out.

| Field | Description |
|-------|-------------|
| `since` | When this Olla began to count |
| `kept`, `limit` | How many requests the numbers are about, and how many are remembered at most, of all clients together |
| `wait_s` | Only of requests that reached a host. Those that the queue refused, or whose client left while waiting, are not recorded |
| `live[].state` | `waiting`, `reading`, `writing`, `paused`, or `running` where the host does not say more |
| `live[].waits_for` | Only while a request waits for recent chats of others to be over: `host`, the `model` there that cannot answer it, and `until` when that is protected, unless one of them goes on. See [models in use](../concepts/load-balancing.md#avoid-swapping-models-that-are-in-use) |
| `live[].write_tps` | Output tokens per second over the last seconds, from hosts that report it |
| `behind` | The machine that answered, when a linked gateway says which of its machines it was; `host` is then the gateway. Left out until the answer says so, and from a client's key. The dashboard names it, with the gateway below it |
| `models[]`, `tasks[]` | One entry per model and host, and per task. Every machine behind a [linked gateway](../concepts/peers.md#hosts) has a line of its own. `turn_s` and the rest leave out requests that ended with `error`, `client_gone` or `unknown` |
| `models[].estimate` | A turn with the model's usual prompt. `seconds` is missing with fewer than five samples |
| `classes[]` | The same measures by how much of the prompt had to be read: `<8k`, `8-64k`, `>64k`, `unknown` |
| `recent[]` | Newest first: the fields of a live request except `state`, and `ended`, `end`, `stream`, `read_s`, `write_s`, `paused_s`, `thinking_tokens`. `read_may_wait` is set when the host did not report `read_s`, which may then include waiting there. `write_may_pause` is set when `write_s` may include pauses that the host did not report; otherwise `read_s` and `write_s` do not include `paused_s`. From a Saguaro also `cached_from` (`card`, `ram` or `file`) and `others_running` |

---

## GET /internal/stats/history

What groups of requests took, hour by hour, and what has changed. [History](../concepts/request-statistics.md#history) explains it. It is for whoever runs this Olla: a client's key and a linked gateway get a `403`.

### Request

```bash
curl "http://localhost:40114/internal/stats/history?from=2026-12-24T00:00:00Z&step=3h&by=host,rank&task=voice"
```

| Parameter | Default | Description |
|-----------|---------|-------------|
| `from` | 24 hours ago | RFC 3339, rounded down to the hour. Files go back 90 days |
| `step` | `1h` | Length of a point in time, in full hours. At most 200 points |
| `by` | `task,host` | What a group is made of: `task`, `client`, `rank`, `host`, `model`. Grouping by `host` tells the endpoints behind one [linked gateway](peers.md) apart, and each such row says which one answered in `behind` |
| `task`, `client`, `rank`, `host`, `model` | | Only requests with this value. An empty one means those without any |

Any other parameter is a `400`, and so is one that is given twice. An answer is at most 30 seconds old. Two questions are answered at once, and whoever asks the same as one of them gets its answer. Others wait for up to three seconds and then get a `503` with `Retry-After`, as does everybody while Olla stops.

### Response

```json
{
  "from": "2026-12-24T00:00:00Z", "to": "2026-12-31T10:12:00Z", "since": "2026-11-02T00:00:00Z", "step_s": 10800,
  "by": ["host", "rank"], "on_disk": true, "more_groups": 0,
  "groups": [
    {"host": "gpu-1", "rank": "9", "count": 840, "ends": {"answer": 829, "refused": 11}, "refused": {"queue_full": 11},
     "retried": 2, "went_ahead": 61, "paused": 0, "read_may_wait": 0,
     "turn_s": {"mean": 1.1, "median": 0.9, "p90": 2.1, "samples": 829},
     "split": {"line": 0.02, "queue": 0.05, "read": 0.6, "write": 0.43, "pause": 0, "unknown": 0},
     "uncached_tokens": 610, "output_tokens": 38, "read_tps": 1010, "write_tps": 88,
     "points": [{"t": "2026-12-24T00:00:00Z", "count": 15, "turns": 15, "lost": 0, "median": 0.9, "p90": 1.9,
                 "split": {"line": 0.02, "queue": 0.05, "read": 0.6, "write": 0.4, "pause": 0, "unknown": 0}}]},
    {"host": "north", "behind": "box-gtx1080", "rank": "5", "count": 310, "ends": {"answer": 310},
     "turn_s": {"mean": 2.4, "median": 2.2, "p90": 4.1, "samples": 310}, "points": []}
  ],
  "changes": [
    {"host": "gpu-1", "rank": "9", "kind": "slower", "since": "2026-12-31T07:00:00Z", "now": 2.1, "before": 0.9,
     "now_samples": 44, "before_samples": 760, "mostly": "reading",
     "text": "p90 2.1 s, before 0.9 s, mostly reading"}
  ]
}
```

### Response Fields

| Field | Description |
|-------|-------------|
| `since` | The oldest day or hour that anything is known of |
| `on_disk`, `problem` | `false` while everything is lost at a restart, and why, if something is wrong |
| `groups[]` | The 40 with the most requests, and `more_groups` that are not listed. An empty name means none, and `(other)` names that no host has or that were too many. A question adds up 200 groups, those of today first |
| `behind` | The endpoint that answered, when `host` is a [linked gateway](../concepts/peers.md). Omitted while it is not known, which is also the case for what was kept before it was told apart. A gateway answers nothing itself, so two endpoints of one machine behind it are two rows |
| `ends`, `refused` | How requests ended, as in [`/internal/stats/requests`](#get-internalstatsrequests), with `refused` for those that this Olla turned away, by reason |
| `turn_s`, `line_s`, `queue_s`, `read_s`, `write_s`, `pause_s` | Of requests that ended with an answer: in all, waiting here, waiting at the endpoint, reading, writing, and the pause of those that were paused |
| `split` | The same as shares of a mean turn, in seconds. `unknown` is what nobody reported |
| `read_may_wait` | How many had a reading time that may include waiting at the endpoint |
| `points[]` | Steps in which something happened. `turns` is how many the times are of, `lost` how many failed or were refused |
| `changes[]` | `kind` is `slower`, with the 90 % in seconds as `now` and `before`, or `failing`, with the shares of requests. They do not depend on `from` |

---

## GET /internal/process

Process information and resource metrics.

### Request

```bash
curl -X GET http://localhost:40114/internal/process
```

### Response

```json
{
  "timestamp": "2026-04-15T10:30:00Z",
  "memory": {
    "heap_alloc": "45.2 MB",
    "heap_sys": "72.3 MB",
    "heap_inuse": "50.1 MB",
    "heap_released": "12.0 MB",
    "stack_inuse": "1.5 MB",
    "total_alloc": "512.8 MB",
    "memory_pressure": "low"
  },
  "garbage_collection": {
    "last_gc": "2026-04-15T10:29:50Z",
    "total_gc_time": "120ms",
    "avg_gc_pause": "2.9ms",
    "gc_cpu_fraction": 0.00021,
    "num_gc_cycles": 42
  },
  "goroutines": {
    "health_status": "healthy",
    "count": 28,
    "cgo_calls": 0
  },
  "runtime": {
    "uptime": "2h30m15s",
    "go_version": "go1.27.4",
    "num_cpu": 8,
    "gomaxprocs": 8
  },
  "allocations": {
    "total_mallocs": 1532411,
    "total_frees": 1406979,
    "net_objects": 125432
  }
}
```

### Response Fields

| Field | Type | Description |
|-------|------|-------------|
| `timestamp` | string | RFC3339 timestamp at which the snapshot was taken |
| `memory.heap_alloc` | string | Currently allocated heap, human-readable |
| `memory.heap_sys` | string | Heap memory obtained from OS |
| `memory.heap_inuse` | string | Heap memory currently in use |
| `memory.heap_released` | string | Heap memory released back to OS |
| `memory.stack_inuse` | string | Stack memory in use |
| `memory.total_alloc` | string | Cumulative bytes allocated for heap objects |
| `memory.memory_pressure` | string | Derived pressure indicator (low/medium/high) |
| `garbage_collection.last_gc` | string | RFC3339 timestamp of last GC (omitted if none yet) |
| `garbage_collection.total_gc_time` | string | Cumulative GC time, human-readable |
| `garbage_collection.avg_gc_pause` | string | Average pause per GC cycle |
| `garbage_collection.gc_cpu_fraction` | float | Fraction of CPU time spent in GC |
| `garbage_collection.num_gc_cycles` | integer | Total GC cycles since start |
| `goroutines.health_status` | string | Derived goroutine health (healthy/elevated/critical) |
| `goroutines.count` | integer | Active goroutines |
| `goroutines.cgo_calls` | integer | Total cgo calls |
| `runtime.uptime` | string | Process uptime, human-readable |
| `runtime.go_version` | string | Go toolchain version |
| `runtime.num_cpu` | integer | Logical CPUs reported by runtime |
| `runtime.gomaxprocs` | integer | Current GOMAXPROCS |
| `allocations.total_mallocs` | integer | Cumulative malloc count |
| `allocations.total_frees` | integer | Cumulative free count |
| `allocations.net_objects` | integer | Net live objects (mallocs - frees) |

## GET /internal/stats/translators

Translator usage and performance statistics. Provides per-translator metrics and an aggregate summary, useful for monitoring API translation behaviour, passthrough efficiency, and fallback reasons.

### Request

```bash
curl -X GET http://localhost:40114/internal/stats/translators
```

### Response

```json
{
  "timestamp": "2026-02-13T10:30:00Z",
  "translators": [
    {
      "translator_name": "anthropic",
      "total_requests": 1500,
      "successful_requests": 1450,
      "failed_requests": 50,
      "success_rate": "96.7%",
      "passthrough_rate": "80.0%",
      "passthrough_requests": 1200,
      "translation_requests": 300,
      "streaming_requests": 800,
      "non_streaming_requests": 700,
      "fallback_no_compatible_endpoints": 5,
      "fallback_translator_does_not_support_passthrough": 0,
      "fallback_cannot_passthrough": 295,
      "average_latency": "245ms"
    }
  ],
  "summary": {
    "total_translators": 1,
    "active_translators": 1,
    "total_requests": 1500,
    "overall_success_rate": "96.7%",
    "total_passthrough": 1200,
    "total_translations": 300,
    "overall_passthrough_rate": "80.0%",
    "total_streaming": 800,
    "total_non_streaming": 700
  }
}
```

### Response Fields

#### Top-level

| Field | Type | Description |
|-------|------|-------------|
| `timestamp` | string | Current timestamp in RFC3339 format |
| `translators` | array | Per-translator statistics, sorted by request count (most active first) |
| `summary` | object | Aggregate statistics across all translators |

#### Translator Entry (`translators[]`)

| Field | Type | Description |
|-------|------|-------------|
| `translator_name` | string | Translator identifier (e.g., "anthropic") |
| `total_requests` | integer | Total requests processed by this translator |
| `successful_requests` | integer | Requests that completed successfully |
| `failed_requests` | integer | Requests that failed, including those where the backend returned a `5xx` |
| `success_rate` | string | Human-readable success percentage |
| `passthrough_rate` | string | Human-readable passthrough percentage |
| `passthrough_requests` | integer | Requests forwarded directly in native format |
| `translation_requests` | integer | Requests that required format conversion |
| `streaming_requests` | integer | Streaming (SSE) requests |
| `non_streaming_requests` | integer | Non-streaming requests |
| `fallback_no_compatible_endpoints` | integer | Fallbacks due to no healthy endpoints available |
| `fallback_translator_does_not_support_passthrough` | integer | Fallbacks because the translator lacks passthrough capability |
| `fallback_cannot_passthrough` | integer | Fallbacks because no compatible backend declares native support |
| `average_latency` | string | Human-readable average request latency |

#### Summary

| Field | Type | Description |
|-------|------|-------------|
| `total_translators` | integer | Total number of registered translators |
| `active_translators` | integer | Translators that have processed at least one request |
| `total_requests` | integer | Total requests across all translators |
| `overall_success_rate` | string | Aggregate success percentage |
| `total_passthrough` | integer | Total passthrough requests across all translators |
| `total_translations` | integer | Total translation requests across all translators |
| `overall_passthrough_rate` | string | Aggregate passthrough percentage |
| `total_streaming` | integer | Total streaming requests across all translators |
| `total_non_streaming` | integer | Total non-streaming requests across all translators |

### Key Metrics for Monitoring

**Passthrough Rate**: A high `passthrough_rate` indicates backends are being used optimally in their native format, avoiding translation overhead.

**Fallback Reasons**: The three `fallback_*` fields help diagnose why passthrough is not being used:

- `fallback_no_compatible_endpoints`: No healthy endpoints available (operational issue, check health endpoint)
- `fallback_cannot_passthrough`: No compatible backend declares native support for the translator's format
- `fallback_translator_does_not_support_passthrough`: Expected for translators without passthrough capability

**Success Rate**: A declining `success_rate` may indicate backend issues or incompatible request formats.

---

## Rate Limits

System endpoints (`/internal/*`, `/version`) are not rate limited, so monitoring systems can poll as often as they like. Rate limits apply only to proxied requests; see [Rate Limits](../configuration/reference.md#rate-limiting) for the list of routes.
