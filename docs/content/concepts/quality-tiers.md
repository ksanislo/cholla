---
title: Quality Tiers - Request a Minimum Model Quality
description: Rank models into tiers so clients can ask Olla for any model of at least a given quality, preferring one that is already loaded.
keywords: quality tiers, minimum quality, model class, model fallback, degraded responses
---

# Quality Tiers

> :memo: **Configuration**
> ```yaml
> quality_tiers:            # best first
>   - name: agent
>     models: [large-chat, large-coder]
>   - name: chat
>     models: [medium-chat]
>
> quality:
>   degrade: marker         # marker | reject | fallback
> ```
> **Key Points**:
>
> - Clients ask for `min:agent`, or send `X-Olla-Min-Quality: agent`
> - Any model of that tier or a better one may answer, and a loaded one is preferred
> - Off until `quality_tiers` is set

A client often needs a model that is good enough rather than one in particular. Tiers let it say so, which keeps it working when a host is down and avoids loading a model when another suitable one is already in memory.

To give names such as `coding` to "this model or a better one", and to change the order without a restart, use a [ranking file](model-ranking.md) instead.

## Asking for a Tier

**By model name**, which works with any client:

```json
{"model": "min:agent", "messages": [{"role": "user", "content": "Hello!"}]}
```

**By header**, alongside a model or [alias](model-aliases.md):

```bash
curl http://localhost:40114/olla/proxy/v1/chat/completions \
  -H "X-Olla-Min-Quality: agent" \
  -H "Content-Type: application/json" \
  -d '{"model": "large-coder", "messages": [{"role": "user", "content": "Hello!"}]}'
```

The named model is then a preference. It is used if it meets the minimum and nothing suitable is loaded elsewhere; other models at or above the tier may stand in for it.

Tier names match without regard to case. If both forms are used, the stricter tier applies. An unknown tier is answered with `400`. Both forms work on the proxy, provider and Anthropic routes, and errors use the format of the API being called.

## Which Model Answers

The tier decides which models qualify. The [load balancer](load-balancing.md) then chooses the host as usual. With the `priority` balancer and `loaded_models_url`, a host with **any** qualifying model loaded counts as having the model, so a loaded `chat` model answers `min:chat` before an idle host loads an `agent` one.

On the chosen host the model is, in order:

1. a qualifying model that is already loaded
2. the model or alias the client named, if it qualifies
3. the first model listed in the best tier the host has

The request is rewritten to that model's name and `X-Olla-Model` reports it. With other balancers, or without `loaded_models_url`, steps 2 and 3 apply.

With [sticky sessions](sticky-sessions.md), a conversation keeps its host for as long as the host has a qualifying model, but the model answering it can change if the host loads another one.

### Unranked Models

A model in no tier never answers a request for a tier. Asking for one by name works as usual, and the header then has no effect. This means a client can send the header on every request without its embedding calls being answered by a chat model. An alias is treated the same way when none of its members is ranked; otherwise its unranked members are ignored.

## When Nothing Qualifies

If no healthy endpoint has a model at or above the tier, `quality.degrade` decides:

| Value | Behaviour |
|-------|-----------|
| `marker` (default) | The best tier below the minimum answers, with `X-Olla-Degraded` set |
| `reject` | `503`, with the code `quality_unavailable` on OpenAI-style routes |
| `fallback` | `quality.fallback_model`, an alias or model, answers with `X-Olla-Degraded` set |

`X-Olla-Degraded: min=agent got=chat` gives the tier requested and the tier of the model that answered (`unranked` if a fallback model has none). It is never set on an answer that met the minimum. If the policy finds nothing either, the request gets the same `503`.

A host that is busy still counts as available: Olla shares it rather than lowering the quality.

## Notes

- List model names exactly as the backends report them. A name that no backend has is harmless.
- Ranking a model says it can do the work. Olla does not check that a tier's models support tools, images or a long enough context.
- Once tiers are configured, `min:` is reserved at the start of model names.
