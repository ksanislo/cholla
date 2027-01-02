---
title: Peers - Sharing Hosts Between Two Ollas
description: Let two Olla gateways use each other's hosts, with shared knowledge of loaded models and free capacity, no loops and automatic failover.
keywords: olla peers, federation, multi-site llm gateway, olla to olla
---

# Peers

Two people or sites can each run an Olla over their own hosts and lend each other capacity. Each lists the other as a single endpoint:

```yaml
discovery:
  static:
    endpoints:
      - name: gpu-1                       # your own host
        url: "http://gpu-1:8080"
        type: "openai-compatible"
        priority: 100
        max_active: 4
        loaded_models_url: "/running"

      - name: other-site                  # the other Olla
        url: "https://llm.other-site.example"
        peer: true
        priority: 50
        max_active: 4                     # optional: the most you will send
```

The address is all a peer needs. Its type is always `openai-compatible`, requests go to `/olla/openai`, and `/olla/fleet` provides its health, models and free capacity. If the other Olla is served under a path, include it: `https://example.com/llm`. Use the `priority` load balancer: the others ignore what a peer reports about its capacity.

## How a peer is ranked

Every 2 seconds Olla reads the peer's [fleet report](../api-reference/fleet.md), which says for each model what serving it would take there: a free slot where it is loaded, a load, or evicting something. The peer then takes its place in the [same steps](load-balancing.md#avoid-swapping-models-that-are-in-use) as your own hosts, by `priority` within a step. With the peer at a lower priority:

- A model loaded at both places runs on your host while that has a free slot.
- A model loaded only on the peer runs there rather than being swapped in at home.
- A peer with no free slot gets nothing that one of your hosts can take at the same step or a cheaper one.

Between reports Olla subtracts what it has sent since, so a burst does not all go to the peer on old numbers. An [alias](model-aliases.md) or [quality class](quality-tiers.md) can be answered by whichever of its models is best placed on the peer.

If the peer's hosts have nothing loaded, for example after a restart, it gets nothing while a loaded host has a free place. [`load_empty_at_percent`](load-balancing.md#load-empty-hosts) has the model loaded there when the peer's turn comes. Set it on the side that sends the requests.

If the report cannot be read, the peer is treated like any endpoint that does not say what it has loaded.

## Names that both sides use {#names}

A peer also offers its [tasks](model-ranking.md), [aliases](model-aliases.md) and `min:` levels, so you can use one that you have not defined. It never changes what a name means at your side:

| The peer offers | It is left out when your side has |
|---|---|
| A task or alias | A task, alias or ranked model of that name, an alias with `*` that it fits, or the name as a model on another host or peer |
| A `min:` level | Any ranking: levels are then always yours |
| A real model | A task or alias of that name, unless the alias lists the model itself, or an alias with `*` that it fits, unless the model is in your ranking or on one of your own hosts |

So a real model that both sides have works through the peer as before.

The log names each name that is left out once per peer. Requests for it are answered by your own definition, which may still use the peer for the models behind it. A name that you give up is the peer's again within seconds. If two peers have a task of the same name and you do not, either may answer.

Which models a host here has is only known once it has been reached. Until then a peer's task of the same name can answer, unless your ranking lists the model, and an alias with `*` covers a model that only your host and the peer have.

### The same model under another name {#other-name}

If the peer has your model under another name and offers yours only as an alias, it is no longer asked for that model: an alias may stand for anything. The log then warns once and gives the line to write, with `NAME-THERE` in place of the peer's own name for the model. Say so in your config, with your name first. For a model called `big-model-long-name` here and `big-model` there:

```yaml
model_aliases:
  big-model-long-name: ["big-model-long-name", "big-model"]
```

This needs a restart. If you have a [ranking file](model-ranking.md), put both on one level as well, or tasks do not use the peer's:

```yaml
ranking:
  - ["big-model-long-name", "big-model"]
```

Nothing has to change at the peer, and its version does not matter. An alias there that [lists itself](model-aliases.md#self-referencing-aliases) helps only if one of its hosts really has a model of that name. It then counts as the model from version 0.10.0 on, and any model on the alias's list may answer for it.

## Different versions

Each side shows the other's version in the peers section of its [dashboard](../configuration/dashboard.md), with a warning when the first two numbers differ. That is only a hint: two gateways never refuse to work together because of their versions, and one that is too old to tell its version simply shows none. See [Versions and Releases](../about/versions.md).

## See the hosts behind a peer {#hosts}

The dashboard can show each host behind a peer like one of your own: a card with its models, places, memory, version and errors, a column on the Models page, and its place in the ranking's list. A marker such as "via peer other-site" tells it apart. The operator of the other gateway has to allow it, for the client whose key your `peer` endpoint uses:

```yaml
clients:
  - name: north-gateway
    key_file: /etc/olla/clients/north-gateway.key
    show_hosts: true          # true (the default), "limited", or false
    keychain:
      gpu-1: {key_file: /etc/olla/keys/north@gpu-1.key}
```

Without `clients` nothing is sent. Both sides need version 0.11.0. A version before that does not start with `show_hosts` in its config, so take it out before you go back to one.

`show_hosts` says how much of it that gateway sees:

- **`true`, and nothing written** (the default since 0.17.0): all of it, as listed below. Writing nothing gives no more than this: such a client still may not [ask for a host by name](../api-reference/fleet.md#named-hosts), which needs `true`.
- **`"limited"`**: each host with its name, its state and whether it takes requests, the models this client may use with their abilities and context, and [its own share](../api-reference/fleet.md#for-choosing-a-host) of the host. Nothing of all its places, of what others run there, or of the machine.
- **`false`**: none of them, as before 0.17.0. This is the line that puts a client back to seeing nothing.

The [Requests](request-statistics.md) page names the machine that answered a request that went through the peer, with "via peer NAME" below it. Only where the report lists the peer's hosts, so `show_hosts` is needed for it too. A client's key is told neither the hosts nor which machine answered.

**What the other side sees**, of the hosts that this client may use and no others:

- The name, type and state of the host: whether it is healthy, on hold, loading and what, or offline.
- How many places it has, and how many are busy with requests of any client. With neither the [queue](queueing.md) nor a client's `max_concurrent` in use, places are not counted and not sent.
- Its loaded models, since when, and whether they are in use.
- The models it could load, with their other names, size, format, context, places, abilities, speed and load time.
- What it says about itself: program, version, start time, memory and cards with their use, the progress of a load, why it cannot load, and its last errors in its own words, without addresses and with only the last part of absolute paths. A text that names a filtered model is left out, and only the error's code is sent.
- With `?share=` next to `hosts`, what that client may use of each host: how many places it could have there and how many more it could begin on now. Your own dashboard uses this to say, on the card of each host behind a peer, how much of it is in use.

**What the other side may ask for.** With `show_hosts` that client may also send a request for one of these hosts by name, or for the first of several that has a place. It gets no host that it could not get before: its keychain, limits, `max_rank`, `model_filter` and your holds count as always. If none of the named hosts may take the request, it waits or is refused, and no other host gets it. Cholla does not send such requests itself yet. The format is in [the API reference](../api-reference/fleet.md#named-hosts).

**What is never sent:** addresses, keys, headers, the files and notes of holds, names of clients, anything about single requests, when a model was last needed, and models that a [`model_filter`](../configuration/filters.md) keeps away. Whoever has the client's key can read all this, not only the other gateway's dashboard.

- **Only one gateway deep.** A gateway passes on its own hosts, never those of its peers, so two that list each other do not get their own back.
- **It is for display.** Requests still go to the peer as one endpoint, and the gateway there picks the host. What you set for the peer here, such as `max_active` or a hold, counts for all its hosts together. The dashboard shows it on the card of each host, with "shared by 2 hosts" at a limit that several have together. Beside it, when the peer tells one, is what this Olla may use there: `2 / 4 in use of the places allowed here`.
- **Names may be the same on both sides,** also those of a gateway and a host behind it. To put a link on such a host's card, write `endpoint: other-site/gpu-1` in [`dashboard.links`](../configuration/dashboard.md#title-and-links).
- **On your side, clients do not see these hosts,** only those who may see the whole dashboard.
- **If the peer is silent,** its hosts show as `unknown` within about 35 seconds, or sooner once it counts as down. A peer whose hosts are all held or loading gets no requests, but is still asked about them every 5 seconds.

## What keeps two Ollas from going in circles

- **A request is forwarded once.** Olla never sends a peer a request that already came through an Olla, whatever the configuration. It recognises them by the `Via` and `X-Proxied-By` headers. A proxy between the two must not remove both.
- **Reports cover own hosts only.** Models and hosts do not echo back, and two Ollas whose hosts are all down do not keep each other looking healthy.

## With client keys

When the other Olla requires [client keys](../configuration/clients.md), each of your users needs an account there:

- The other Olla lists your user under `clients`, with keys for its own hosts and, if you like, a `max_rank`. It needs no keychain entry for your Olla, since a request that came through an Olla goes to own hosts only.
- **A client for somebody else's Olla that may use [all hosts](../configuration/clients.md#all-hosts) should have your linked gateways excluded.** Its operator has the key and can use it directly, without the headers of a forwarded request, and then reaches your other links on your account there. Write `hosts: all` and `other-site: {excluded: true}` in the keychain.
- Your Olla puts that account's key in the user's keychain under the peer's name. A user who may use all endpoints and has no such entry goes there with the peer endpoint's own `auth`.
- The peer endpoint needs an `auth` key too. Olla uses it for the report, health checks and model list, so it decides which of the peer's hosts you see. Use an account with the same keychain as your users.

Hosts behind the peer then see which of your users a request is for, and limits set per key apply across both.

## When the peer cannot serve

A peer with nothing usable answers its report with `503` and is taken out of rotation at the next health check. If its hosts fail between checks, it answers with an error marked `X-Olla-Unserved`, meaning no host was given the request, and Olla tries your other endpoints. The same goes for a request the peer turns down itself, such as over the user's request limit there or with a key it does not know. If nothing else can serve the request, the client gets the peer's answer, including `Retry-After`. Errors without the mark are passed on: a host may already have run the request.

A peer that turned a request down is asked again for the next one. The refusal costs one round trip, and its limit is per user, so avoiding the peer could waste capacity.

### When the link breaks

A link can die without a word, for example when a tunnel or router goes down. Olla notices when the other machine no longer acknowledges data or keep-alive probes, usually within 15 seconds. A request without an answer so far then goes to another endpoint, and a reply that had already begun ends with an error. A machine that is slow but alive keeps its requests, because its operating system acknowledges them however busy the model is. Behind a reverse proxy this only covers the link to the proxy. All endpoints are watched this way; unacknowledged data is only noticed early on Linux, and [`connection_keep_alive`](../configuration/reference.md) sets how soon a quiet connection is probed.

### How soon a change is known

Your Olla keeps one request to `/olla/fleet` open at each peer. The peer answers it when a place there is taken or freed, or when a host loads a model, is held or goes down, as far as your key may use that host. A waiting request at your side then gets a freed place within a fraction of a second. After 20 quiet seconds the request is renewed, so a proxy in between should allow an answer to take at least 25 seconds. The default of nginx, 60 seconds, is enough. If requests are cut off earlier twice in a row, your Olla asks for shorter ones. A peer that is too old for this is asked every two seconds.

The same limit matters for a request that [waits at the peer](queueing.md#with-peers): nothing comes back until its answer begins. The peer gives it back after 20 seconds, [when your Olla asks for it](queueing.md#with-peers) with a `POST` to `/olla/fleet`, or sooner where the requests above had to be shorter, so a proxy has to allow that long and then the time that a host takes to begin an answer. If a proxy cuts a request off all the same, Olla sends it to another host, since nothing of the answer had reached the client; where there is none left, its error goes to the client. Olla's own `response_header_timeout` leaves room for the wait.

A peer keeps up to four such requests open per client, and 64 in all. Without client keys it counts per address, so every Olla behind the same reverse proxy shares four. Those beyond that are answered at once and ask again every two seconds.

What your Olla has sent since the last report is subtracted from it, and the peer refuses what no longer fits, so two sides that act at the same moment never overfill a host.

A peer without a usable host answers its health check with `503` and gets no requests. It is still asked at every `check_interval`, so it is back in use shortly after its first host.

### Priority {#priority}

Each Olla applies its own `max_rank` to the user behind a request, so the lower limit of the two always wins: a rank of 9 from a user whose entry at the peer has `max_rank: 5` counts as 5 there, in the peer's queue and on its hosts, and a rank of 2 stays 2. Your Olla states the rank in the headers `X-Saguaro-Rank` and `X-Priority-Rank`, and in those your [`rank_routing`](../configuration/reference.md) names, in place of whatever the client sent, so it does not matter which of them the peer reads. A rank in the peer endpoint's own `headers` is sent instead, if there is one. A peer whose entry for you has no `max_rank` lets your users claim up to 9 on its hosts, so set one unless that is what you want.

## Conversations

[Sticky sessions](sticky-sessions.md) with the `conversation` source work across both: your Olla keeps the chat on the peer, and the peer keeps it on one of its hosts. Enable it on both sides. Clients need no changes, on the OpenAI or the Anthropic API.

## Things to know

- **With the [queue](queueing.md)**, enable it on both sides. A request that has no place at the Olla its client uses [waits at the peer](queueing.md#with-peers), by its rank there.
- **`X-Olla-Endpoint` names the peer,** not the host behind it. The same goes for the other `X-Olla-*` headers, which always describe your own Olla.
- **New models on a running peer** can take up to `model_discovery.interval` to become routable. Models that disappear stop being chosen within seconds.
- **[Tasks](model-ranking.md#through-a-peer) are settled by the first Olla**, with their request fields. The peer only applies its own `prefer_hosts` for a task of the same name, and keeps to the [length](model-ranking.md#context-size) that the task promises. Take a host that is gone for good out of the config there. As long as it may be the one that is large enough, a client waits for it up to `max_wait` before it gets its `503`.
- **`X-Olla-Min-Quality` is settled by the first Olla** and not forwarded.
- **A peer that is too old to have `/olla/fleet`** needs explicit `health_check_url`, `model_url` and `loaded_models_url` values. It then counts as an endpoint that does not report, and can loop: do not let it point back.
- **Use HTTPS between sites.** Prompts and keys cross the link.

A configuration for each side is in [`examples/olla-peers`](https://github.com/thushan/olla/tree/main/examples/olla-peers).
