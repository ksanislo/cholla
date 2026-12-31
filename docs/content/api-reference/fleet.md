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

## Hosts

With `?hosts=<hosts_revision>` a client with [`show_hosts`](../concepts/peers.md#hosts) also gets the hosts in its keychain, up to 64. Leave the value empty the first time. For everybody else the parameter does nothing.

| Field | Description |
|---|---|
| `hosts_revision` | Names what is said about the hosts. The report's own `revision` does not change with it |
| `hosts` | Absent when the caller has this `hosts_revision` and all details |
| `hosts[].name`, `type`, `status`, `paused`, `coming_model`, `loaded_models` | As for an endpoint in the [status](system.md), without `last_needed`, `tier` and holds |
| `hosts[].places` | `running`, `others`, `max_active` and `reserved_slots`. Absent when places are not counted |
| `hosts[].lists` | What the host's list of models covers: `installed`, or `loaded` for one that lists only what it runs |
| `hosts[].revision` | Names what `details` says |
| `hosts[].details` | `host`, what it says about itself, and `models`, up to 200. Absent when the caller has them |

Name the details that you have in `details=<revision>.<revision>`, and only those of hosts that have changed are sent. One report has at most about 128 KiB of them; the others follow when you ask again. With `wait`, news that is only about hosts is held back until 2 seconds after the request began.
