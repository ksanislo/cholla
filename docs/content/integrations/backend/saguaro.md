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
| **Anthropic Messages** | Passthrough. `count_tokens` is answered by a host that has the model loaded, from Saguaro 1.4.5 on, and estimated otherwise |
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
        offline_after: 3
        check_interval: 2s
        check_timeout: 2s
        model_filter:
          exclude: ["*/*", "default"]
        auth:
          type: bearer
          token_file: "/etc/olla/workstation.token"
```

The health check, model list, loaded model and slots need no settings, and the number of slots is the host's [limit](../../concepts/load-balancing.md#limits-from-the-host). Every 2 seconds Olla reads [`/capacity`](#capacity), or on a Saguaro without it:

- **`/health`**: the loaded model, or that it is unloaded. While it reports `loading`, `reloading` or `updating` the host is [paused](../../concepts/load-balancing.md#pausing-an-endpoint) rather than offline: it gets no new requests and is used again within 2 seconds of being ready. After a failed load it counts as unhealthy.
- **`/slots`**, with the endpoint's `auth`: how many requests are running. Those that did not come through Olla count towards `max_active`. Without a valid key this is skipped.

None of these loads a model or restarts Saguaro's idle timer; only generating does.

`model_filter` hides names that only make sense on the host. Olla's own [alias](../../concepts/model-aliases.md) `default` still works, because the host is sent the real model name. A request for a hidden name is a `404` under the default `strict` [routing strategy](../../configuration/reference.md); the others may pass names Olla does not know to any host.

## Capacity {#capacity}

A Saguaro with `GET /capacity` declares what it can take. Olla then asks only this one question, with the endpoint's `auth`:

| Saguaro says | Olla does |
|---|---|
| `state` | Sends new requests only while it is `ready` or `unloaded`. In any other state the host is paused; requests that only it can serve wait in the [queue](../../concepts/queueing.md) |
| `target` | Shows the model that is coming as `coming_model` in the status |
| `slots.advised`, else `slots.total` | Uses it as the host's limit, or `max_active` if that is lower |
| `slots.busy` | Counts requests that did not come through Olla |
| `context.advised` | Relies on it for [tasks with a context](../../concepts/model-ranking.md#context-size) and [long requests](../../concepts/load-balancing.md#context-fit), or on `context_size` if that is lower |
| `context.per_chat` | Without `advised`, which a model has only after its first load: counts like it, or `context.total` if that is lower |
| `context.total`, `context.active` | Holds back a request that does not fit in the rest. Chats that are only kept (`context.kept`) make way, so they do not count |
| `images`, `quant` | Keeps pictures away from a model that cannot read them (see [Installed models](#installed-models)), and shows the format of the weights in the status |
| `idle_s` | Knows for how long nobody has used the host, when one has to load another model |
| `queued`, `paused` | Counts requests that wait there as load too |
| `unloads_in_s` | Uses it for [`only_when_loaded`](#a-desktop-that-must-not-be-woken) instead of asking `/api/ps` |
| `abilities` | Knows what the model can do, see [Abilities](#abilities) |
| `read_tps`, `write_tps` | Uses the reading speed to judge how long a chat may wait for the host that has it cached, and shows both |
| `bytes_per_token` | Estimates the length of a request more closely |
| `load.eta_s`, `load.share` | Waits longer for a load that needs it, and shows how far it is |
| `error` | Shows why the last load failed. The host is not asked for that model again for 5 minutes after `error.at` |
| `blocked` | Pauses the host while it has no room to load anything, and shows the reason. A model that is loaded goes on answering |
| `hardware`, `started_at`, `priority_range` | Shows them as `host` in the [status](../../api-reference/system.md) and the memory on the dashboard |

What is missing counts as unknown. A host that answers in another way, or with a later format, is read as before and asked again after a minute.

## Installed models {#installed-models}

A Saguaro can switch to another installed model when a request names it. Olla asks for the list with `GET /v1/models?installed=1` whenever it looks for models. No setting is needed. All models on the list can then be requested, and Olla knows the context, slots, picture support and load time of each before it is loaded. A Saguaro that is too old for this lists only the model it runs, also while that is unloaded, so that a request can load it again. While it loads, the list is empty. Olla then keeps the last one, or takes the model's name from `/health` if it has none yet. A model is forgotten once the host lists another one. Aliases that stand for whatever is loaded (`default`, and any with a `*`) are left out, so that they mean at Olla what its own settings say. Hide models that Olla should not load with `model_filter`, or set [`only_when_loaded`](#a-desktop-that-must-not-be-woken).

Turn on the [queue](../../concepts/queueing.md) for this. A load takes a minute or more, during which Saguaro turns requests away and closes its port for a moment. With the queue:

- **The client just waits.** The request that caused the load, and others that the model can answer, get their answers when it is ready.
- **The host is not offline.** It shows as `switching` with its `coming_model`. If nothing is heard from it for 5 minutes, the health check decides again.
- **Only one host loads a model** for requests that come together, and each host loads one at a time.
- **A failed load ends the wait.** Another host is tried, or the client gets a `503`. The host is not asked for that model again for 5 minutes.

Without the queue the client gets the `503` with `Retry-After`, or its request goes to another host, which may load the model too.

[Which host loads a model](../../concepts/load-balancing.md#which-host-loads) is decided across all of them. A chat whose model is gone from its host does not bring it back at any price: it counts like a new one.

The status API and the dashboard show per host what else it could load, as `installed_models`.

### Abilities {#abilities}

From 1.4.5 on a Saguaro says of each model whether it reads images, calls tools and thinks. For a [task](../../concepts/model-ranking.md) this decides, host by host:

- A request with images skips models that do not read them, and one with tools those that do not call them. The host's own word counts before `lacks` in the ranking file, which covers what no host says.
- A request that wants no thinking (`chat_template_kwargs.enable_thinking: false`, `reasoning_effort: none`, `thinking.type: disabled`, `think: false`, or a task that sets one of them) prefers loaded models that can do without over those that always think. It never causes a load that would not have happened otherwise, and a running chat keeps its model.

A request that names a model gets that model, whatever it can do.

## Behind llama-swap

llama-swap passes `/v1/messages` on, so use the same type and point `loaded_models_url` at llama-swap:

```yaml
      - name: big-server
        url: "http://big-server.example:8080"
        type: "saguaro"
        priority: 100
        loaded_models_url: "/running"      # llama-swap's list instead of /health
        loaded_models_format: "llama-swap"
        model_slots: true                  # ask each loaded Saguaro itself for its capacity
        offline_after: 3
        check_interval: 2s
        check_timeout: 2s
```

Use this only if every model behind that llama-swap speaks the Anthropic API. llama-swap does not relay `/capacity` or `/slots`, so `model_slots` asks the model's own server, which has to be [within reach](../../concepts/load-balancing.md#requests-from-elsewhere) and must not ask for a key. Without it, set `max_active`; requests that bypass Olla are then not counted.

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

From 1.4.5 on Saguaro says with every `5xx` whether it had `started` on the request. If not, another host gets it, and if so the client gets the error, because it may be the request's fault. If no other host is free, the [queue](../../concepts/queueing.md) keeps a request that got a `503`.

Older versions do not say it, and send the same `503` with `Retry-After` when a request ends halfway, for example because the engine got stuck. Olla then goes by the message: a request moves to another host only if the message says that the model is starting, loading or reloading, that Saguaro is updating, or that a card has too little memory free for the load. Any other `503` goes to the client.

Olla also tries another host when

- the host does not have the model after all (`404` `model_not_found`). Its list is then read again, and it stays healthy.
- the host's cards are reserved for a while (`cards_held`, or a `404` from 1.4.4). No load is expected there, and the next request may ask it again. A request about something only this host has gets the refusal as its answer, as with the `409` below.
- the host has the model but does not switch to it for a request (`409`), for example because its model is pinned. It stays healthy. If no other host can take the request, the client gets the `409` at once. A `409` about something only this host has goes to the client as it is: when a request goes on from an answer kept there (`previous_response_id`), or asks to unload the model (`keep_alive: 0` without a prompt). It is the same with a linked Olla from 0.10.0 on: when a host there refuses and none of its own takes over, your other hosts are tried. An older one passes the `409` on as an answer, which goes to the client. To keep Olla from asking for such models, hide them with `model_filter` or set [`only_when_loaded`](#a-desktop-that-must-not-be-woken).
- the request is too long (`400` `context_length_exceeded`) and another host is known to have room for it. Otherwise the client gets the `400`.

Two are passed on instead: `wait_expired`, because the client's own `X-Saguaro-Max-Wait` ran out, and an engine that stopped unexpectedly, because the same request might stop the next one. See [Retry Behaviour](../../configuration/reference.md#retry-behaviour).

### What Olla's key may do {#key}

For requests that need another model than the one loaded, the key that Olla uses needs `"manage": "load"` in Saguaro's settings, next to `"max_priority": 9` for the [priority](#priority). Without it Saguaro answers them with a `403` (`model_load_not_allowed`). Olla then tries another host, as with the `409` [above](#when-a-host-says-no), and warns about the key in its log. Any other `403` goes to the client. If the key is not to load models, set [`only_when_loaded`](#a-desktop-that-must-not-be-woken), so that Olla only asks for what is loaded.

## Cards that others use too {#shared-cards}

A Saguaro from 1.4.5 on reports how much memory other programs hold on its cards. `pause_when_vram_other_gb: 6` on the endpoint keeps new requests away while that is more than 6 GiB on any card, for example during a game. It is off by default. The change has to last for about 10 seconds, both ways. Running answers go on, and the [status](../../api-reference/system.md) shows `cards in use by another program`. A Saguaro that does not report this is never paused, and one that stops reporting it is used again after a minute.

## Priority {#priority}

A request's [rank](../../concepts/ranks.md) goes to Saguaro as `X-Saguaro-Rank`, after the client's `max_rank`. Every other way to name a priority there (`X-Saguaro-Priority` and the body fields `rank` and `priority`) is read by Olla and then taken out, so nobody gets past the limit. A request that claims nothing is sent without one, and the default of Olla's key counts. A rank in the endpoint's own `headers` replaces all of this.

- Higher ranks go first in Saguaro's waiting line. A host that reports a `priority_range` also lets a request with a higher rank take the place of a running answer with a lower one, which goes on afterwards. With the [queue](../../concepts/queueing.md#overtake), Olla sends such a request although all places are taken.
- A rank of 0 is [sent as 1](../../concepts/ranks.md#zero).
- An older Saguaro uses the rank for its waiting line only. Ranks 8 and 9 are sent as `X-Saguaro-Priority: high` as well there.
- **The key that Olla uses needs `"max_priority": 9` in Saguaro's settings.** Without it everything above 5 counts as 5. Olla logs a warning when it sees that, and no longer counts on [going ahead](../../concepts/queueing.md#preferred-first) of others with the full rank. From 1.4.5 on this one setting is enough, for the priority and the rank alike. To let requests load another model, the key needs [one more](#key).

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

Olla also sends a name of its own for each conversation, `X-Saguaro-Chat-Tag`. A version that reports `chats_rev` lists the names of the chats it keeps at `/chats`, and Olla then [finds them again after a restart](../../concepts/sticky-sessions.md#kept-chats) and lets go of those that the host has dropped. A client's own header of that name is dropped, and peers and other backends never get one.

Saguaro is also told the [client's](../../configuration/clients.md) configured name as `X-Saguaro-Client`, for its own overview. What a client sends under that name is dropped, and it does not go to peers.

These, `X-Parent-Session-Id`, `X-Title`, `User-Agent`, `X-Saguaro-Max-Wait`, `user` and `metadata` reach the host unchanged. When Olla has to translate an Anthropic request, `metadata.user_id` becomes `user`.
