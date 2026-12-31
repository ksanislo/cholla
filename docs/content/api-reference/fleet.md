---
title: Fleet Report API
description: Olla's /olla/fleet endpoint reports loaded models and free capacity on its own hosts to another Olla.
keywords: olla fleet, peer, loaded models, capacity
---

# Fleet Report

`GET /olla/fleet`

What this Olla's own hosts can do for the caller right now. It exists for [peers](../concepts/peers.md), and is also a valid OpenAI model list. Hosts are not named, and other Ollas behind this one are left out.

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
| `data[].id` | A name requests may use |
| `data[].kind` | `model`, `alias` ([model alias](../concepts/model-aliases.md) or task; one that lists itself is a `model`) or `quality` (`min:<tier>`, see [quality tiers](../concepts/quality-tiers.md)) |
| `data[].loaded` | Whether a host has it loaded. Absent when no host with the model reports what it has loaded |
| `data[].step` | The cheapest step the next request could take, see below |
| `data[].free` | Slots at that step; `-1` for no limit |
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
