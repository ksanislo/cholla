---
title: Saguaro Integration - Olla in Front of Single-Model Hosts
description: Configure Saguaro hosts with Olla proxy, directly or behind llama-swap. Native Anthropic passthrough, load and unload awareness, holds and desktops that must not be woken.
keywords: Saguaro, Olla proxy, llama-swap, Anthropic, passthrough, hold file, idle unload
---

# Saguaro Integration

Saguaro serves one model at a time on one machine. It speaks the OpenAI and Anthropic APIs and part of the Ollama API natively.

| | |
|---|---|
| **Type** | `saguaro` |
| **Profile** | `config/profiles/saguaro.yaml` |
| **Prefix** | `/olla/saguaro/` |
| **Anthropic Messages** | Passthrough. Olla counts tokens itself, because Saguaro has no `/v1/messages/count_tokens` |
| **Not available** | Embeddings, legacy `/v1/completions` |

The type comes from the profile file, so `config/profiles/saguaro.yaml` must be in the deployed `config/profiles`. It is not auto-detected.

## A host reached directly

```yaml
translators:
  anthropic:
    enabled: true
    passthrough_enabled: true

discovery:
  static:
    endpoints:
      - name: workstation
        url: "http://workstation.example:8080"
        type: "saguaro"
        priority: 90
        max_active: 2
        offline_after: 3
        check_interval: 2s
        check_timeout: 2s
        model_filter:
          exclude: ["*/*", "default"]
        auth:
          type: bearer
          token_file: "/etc/olla/workstation.token"
```

The health check, model list, loaded model and slots need no settings. Every 2 seconds Olla reads:

- **`/health`**: the loaded model, or that it is unloaded. While it reports `loading`, `reloading` or `updating` the host is [paused](../../concepts/load-balancing.md#pausing-an-endpoint) rather than offline: it gets no new requests and is used again within 2 seconds of being ready. After a failed load it counts as unhealthy.
- **`/slots`**, with the endpoint's `auth`: how many requests are running. Those that did not come through Olla count towards `max_active`. Without a valid key this is skipped.

Neither loads a model or restarts Saguaro's idle timer; only generating does.

`model_filter` hides names that only make sense on the host. Olla's own [alias](../../concepts/model-aliases.md) `default` still works, because the host is sent the real model name. A request for a hidden name is a `404` under the default `strict` [routing strategy](../../configuration/reference.md); the others may pass names Olla does not know to any host.

## Behind llama-swap

llama-swap passes `/v1/messages` on, so use the same type and point `loaded_models_url` at llama-swap:

```yaml
      - name: big-server
        url: "http://big-server.example:8080"
        type: "saguaro"
        priority: 100
        max_active: 8
        loaded_models_url: "/running"      # llama-swap's list instead of /health
        loaded_models_format: "llama-swap"
        offline_after: 3
        check_interval: 2s
        check_timeout: 2s
```

Use this only if every model behind that llama-swap speaks the Anthropic API. llama-swap does not relay `/slots`, so requests that bypass Olla are not counted.

## A desktop that must not be woken

```yaml
      - name: gaming-pc
        url: "http://gaming-pc.example:8080"
        type: "saguaro"
        priority: 50
        max_active: 1
        only_when_loaded: true
        idle_unload: 10m                   # Saguaro's own setting, as a fallback
        hold_files: ["/run/olla/gaming-pc.hold"]
        offline_after: 3
```

Olla then sends requests only while the wanted model is loaded, and stops a minute before Saguaro would unload it. The time comes from `/api/ps`; `idle_unload` is used when model management is switched off there. See [Only when loaded](../../concepts/load-balancing.md#only-when-loaded).

## When a host says no

A `503` with a `Retry-After` header, such as while Saguaro loads a model, sends the request to another host. Two are passed on instead: `wait_expired`, because the client's own `X-Saguaro-Max-Wait` ran out, and an engine that stopped unexpectedly, because the same request might stop the next one. See [Retry Behaviour](../../configuration/reference.md#retry-behaviour).

## Keeping chats on one host

Saguaro names conversations by `X-Session-Id`, `X-Session-Affinity` or `prompt_cache_key`. Olla can pin by the same IDs:

```yaml
proxy:
  sticky_sessions:
    enabled: true
    key_sources: ["conversation", "session_header"]
    session_headers: ["X-Olla-Session-ID", "X-Session-Id", "X-Session-Affinity"]
    session_body_fields: ["prompt_cache_key"]
```

These, `X-Parent-Session-Id`, `X-Title`, `User-Agent`, `X-Saguaro-Max-Wait`, `user` and `metadata` reach the host unchanged. When Olla has to translate an Anthropic request, `metadata.user_id` becomes `user`.
