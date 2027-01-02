---
title: Fleet Report API
description: Olla's /olla/fleet endpoint reports loaded models and free capacity on its own hosts to another Olla.
keywords: olla fleet, peer, loaded models, capacity
---

# Fleet Report

`GET /olla/fleet`

What this Olla's own hosts can do for the caller right now. It exists for [peers](../concepts/peers.md), and is also a valid OpenAI model list. Other Ollas behind this one are left out, and hosts are only named for a client that [may see them](#hosts).

With `?after=<revision>&wait=20s` the answer comes as soon as the report differs from the one with that `revision`, or after the wait with the same one. Changes are gathered for 75 ms. The wait is at most 30 seconds and stays below `server.read_timeout` and `server.write_timeout`. A caller can have four requests waiting, and all together 64; one more is answered at once.

| Status | Meaning |
|---|---|
| `200` | At least one model can be served |
| `503` | Nothing is usable. The body is still a valid report, with `available: false` |

```json
{
  "object": "list",
  "version": 1,
  "available": true,
  "free": 5,
  "waits": true,
  "recalls": true,
  "revision": "9f2c41d07ab3e655",
  "cholla_version": "0.10.0",
  "data": [
    {
      "id": "large-chat",
      "object": "model",
      "owned_by": "olla",
      "kind": "model",
      "loaded": true,
      "step": "loaded",
      "free": 2,
      "places": 4,
      "slots": {"loaded": 2, "empty": 0, "overflow": 2, "idle_swap": 3, "busy_swap": 0}
    }
  ]
}
```

| Field | Description |
|---|---|
| `version` | Format version. Readers must ignore a version they do not know; added fields do not change it |
| `revision` | Names what this report says. It changes with everything the caller could notice, and with a restart |
| `cholla_version` | Version of the program that reports. Absent before 0.10.0. The other side only shows it |
| `held_ms` | How long the request had been waiting when the report was written |
| `free` (top level) | Free slots over all hosts; `-1` when a host has no limit |
| `waits` | A request may [wait here for a place](../concepts/queueing.md#with-peers) if the caller asks for it. Absent when not |
| `recalls` | A request that waits here can be [asked back](#asking-for-a-request-back). Absent when not, and before 0.11.1 |
| `data[].id` | A name requests may use |
| `data[].kind` | `model`, `alias` ([model alias](../concepts/model-aliases.md) or task; one that lists itself is a `model`) or `quality` (`min:<tier>`, see [quality tiers](../concepts/quality-tiers.md)) |
| `data[].loaded` | Whether a host has it loaded. Absent when no host with the model reports what it has loaded |
| `data[].step` | The cheapest step the next request could take, see below |
| `data[].free` | Slots at that step; `-1` for no limit |
| `data[].places` | How many requests can run at once, free or not, on the hosts that have it loaded, or on all that could load it if none has; `-1` for no limit. Absent before 0.11.1 |
| `data[].context` | How long a request may surely be, in tokens, on the host that takes the longest. Hosts that are held or down for now count, and so does `context_size`. Absent when none says, and before 0.15.0 |
| `data[].context_open` | `true` if a host with it does not say how long a request may be. A `context_size` that the other side has set for this Olla stands for that host |
| `data[].slots` | Slots at each step |
| `data[].overtake` | How many requests of each rank, 0 to 9, a full host would take by letting [less important ones wait](../concepts/queueing.md#overtake), up to the caller's `max_rank`. Absent when none |

The steps, cheapest first:

| Step | The next request would |
|---|---|
| `loaded` | Take a free slot where the model is loaded |
| `empty` | Load it on a host with nothing loaded, or one that does not report |
| `overflow` | Share the loaded model, up to `hot_overflow` over the limit |
| `idle_swap` | Load it in place of an idle model |
| `shared` | Share the loaded model further over the limit |
| `busy_swap` | Load it in place of a model in use |
| `full` | Find every host at its limit and the model loaded nowhere |

Models on different hosts share those hosts' slots, so do not add up the slots of several models.

## Asking for a request back

`POST /olla/fleet?recall=<id>`

Ends the wait of a request that the caller sent with `X-Olla-Peer-Wait: <longest>; id=<id>`, using the same key. The answer is `{"given_back": true}` if it was waiting. The request itself then gets a `503` with `X-Olla-Unserved: waiting`, which is what says that no host was given it. With `{"given_back": false}` it does not wait: it has begun, has ended or has not arrived yet, and nothing changes. It does not count for the client's `requests_per_minute`.

## How long a request may be {#min-context}

A request for a [task with a `context`](../concepts/model-ranking.md#context-size) comes here with the name of the model and `X-Olla-Min-Context: <tokens>`. Only hosts whose context is known to be that large answer it. If they are full, held or down, it waits or gets a `503`, and goes to no other meanwhile. If no host here is known to be large enough, those that do not say how much they have may answer, as somebody has set a `context_size` for this Olla on the other side. While all of those are held or down it gets a `503` too. Only if there is none it gets a `404` with the code `context_unavailable`. All of these have `X-Olla-Unserved`, so the other Olla may try elsewhere. The header is only read from another Olla, and never passed on.

## Hosts

With `?hosts=<hosts_revision>` a client with [`show_hosts`](../concepts/peers.md#hosts) also gets the hosts that it may use, up to 64. Leave the value empty the first time. For everybody else the parameter does nothing. A client with `show_hosts: "limited"` gets each host without its `places`, `loaded_models` and `details.host`, and with only `name`, `type`, `status`, `paused`, `revision`, its `for_you` and `details.models` without `slots` or `load_s`; the report itself then has no `free`, and no `slots`, `free`, `places` or `overtake` on its models. A client with `show_hosts: false` gets none of the hosts.

| Field | Description |
|---|---|
| `hosts_revision` | Names what is said about the hosts. The report's own `revision` does not change with it |
| `hosts` | Absent when the caller has this `hosts_revision` and all details |
| `hosts[].name`, `type`, `status`, `paused`, `coming_model`, `loaded_models` | As for an endpoint in the [status](system.md), without `last_needed`, `goes_back_at`, `goes_back_to`, `tier` and holds |
| `hosts[].places` | `running`, `others`, `max_active` and `reserved_slots`. Absent when places are not counted |
| `hosts[].recent` | What the host did over the last 5 minutes, as `recent` for an endpoint in the [status](system.md). Absent for a host with no request history. The numbers are the host's own and cover the requests of every client, not only of the caller: a `show_hosts` key sees them, and the caller that gets the hosts in full sees the numbers of a host behind a link as that gateway reports them |
| `hosts[].lists` | What the host's list of models covers: `installed`, or `loaded` for one that lists only what it runs |
| `hosts[].revision` | Names what `details` says |
| `hosts[].details` | `host`, what it says about itself, and `models`, up to 200. Absent when the caller has them |

Name the details that you have in `details=<revision>.<revision>`, and only those of hosts that have changed are sent. One report has at most about 128 KiB of them; the others follow when you ask again. With `wait`, news that is only about hosts is held back until 2 seconds after the request began.

### For choosing a host

With `states=` next to `hosts`, also empty the first time, the same client gets what it needs to choose among these hosts itself. All of it is as things are for its own key:

| Field | Description |
|---|---|
| `abilities` | What this version can do for such a caller. `host`: it takes requests [for named hosts](#named-hosts) |
| `host_names` | All hosts that the client may use, since `hosts` has only those that have changed. One that is not in it is gone |
| `hosts[].state` | Names all that is said about the host but its `details` |
| `hosts[].for_you.free` | How many more requests of this client could begin there now: free places without those kept for more important requests than it may send, within the `max_concurrent` of the client and of its keychain entry. `-1` for no limit, `0` while the host is on hold, loading or down |
| `hosts[].for_you.places` | How many it could have there at most, busy or not |
| `hosts[].for_you.overtake` | How many of each rank, 0 to 9, the full host would take by letting less important ones wait. Absent when none |
| `hosts[].for_you.queued` | Requests that wait inside the host |
| `hosts[].for_you.context_total`, `context_active` | Tokens that fit in its memory, and those of running requests |

With `share=` next to `hosts`, also empty the first time, the caller gets `for_you` of each host and nothing else changes. This is for display: the gateway asks for it to say on the card of each host behind a peer what may be used of it from there.

`for_you` is absent when places are not counted. The limit of the client counts for all its hosts together, so do not add up `free`. The limits of a [`limit_group`](../configuration/clients.md#limit-groups) count as the client's own.

Name the states that you have in `states=<state>.<state>`, and only hosts that have changed since are sent. The `revision` of this report also changes with places, holds, loaded models and the queue of each host, so a request with `wait` ends at once then. Memory, context and the progress of a load change all the time. They come with the next answer, and context only when it has moved by about a sixteenth.

## Requests for named hosts {#named-hosts}

A client with `show_hosts` can say which hosts may answer a request:

```
X-Olla-Host: gpu-1, gpu-2
```

- One header with 1 to 64 names of hosts that it may use, separated by commas. Write a comma, a space, `%` or anything but printable ASCII in a name as `%2C` and so on.
- Names that it may not use are ignored as long as one is left. The request stands in the queue once, and the first of the hosts that has a place for it takes it.
- If none is left, the answer is a `404`, the same for a host that does not exist and one that the client may not use. If the request came through another Olla, it has `X-Olla-Unserved: no-host`. A list that cannot be read is a `400`. A linked Olla is never one of these hosts.
- The header counts for everything that the client asks for with its key, not only for requests to a model: the lists of models, `/olla/places` and `/olla/fleet` then cover only the named hosts, and even `/version` is a `404` if none is left.
- For any other client, and without `clients`, the header is dropped and changes nothing. It is never passed on to a host or another Olla.
