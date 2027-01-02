---
title: Places API
description: Olla's /olla/places endpoint tells a client how many requests it can run at once and on which hosts, and whether a held host is drained.
keywords: olla places, capacity, concurrency, agents, drain
---

# Places

`GET /olla/places`

How many requests the caller can have running at once, for programs that adapt how many agents they start. It also says when a held host has finished its last request.

```json
{
  "places_total": 6,
  "places_for_you": 5,
  "running": 2,
  "waiting": 0,
  "hosts": [
    {"name": "gpu-1", "places": 4, "running": 2, "state": "ready", "drained": false},
    {"name": "gpu-2", "places": 0, "running": 0, "state": "held", "drained": true},
    {"name": "other-site", "places": 2, "running": 0, "state": "ready", "drained": false}
  ]
}
```

| Field | Description |
|---|---|
| `places_total` | The sum of `places` |
| `places_for_you` | The smaller of that and the client's `max_concurrent`, less its [`leave_free`](../configuration/clients.md), but not below 0 |
| `running`, `waiting` | The caller's own requests. Absent for a client when neither the [queue](../concepts/queueing.md) nor a `max_concurrent` is configured, because nobody counts then |
| `hosts[].places` | How many the caller could run there: the smallest of the slots the host reports, its `max_active`, and the client's `max_concurrent` on it. `0` unless the state is `ready` or `unloaded`. Absent, and not in the total, when no limit is known |
| `hosts[].state` | `ready`, `held`, `switching`, `loading`, `unloaded` (a request makes it load a model) or `offline` |
| `hosts[].drained` | The host is held and runs nothing, for this Olla or [anybody else](../concepts/load-balancing.md#requests-from-elsewhere). `false` when Olla cannot tell |

The `max_concurrent` of a [`limit_group`](../configuration/clients.md#limit-groups) that the client is in counts as its own here, over all the clients of the group together.

**This is advice.** It neither reserves a place nor affects routing, limits or the queue, and that goes for `leave_free` too. Places are shared: other clients may be using them, and some may be [reserved for higher ranks](../concepts/queueing.md). `places` is the size of a host, not what is free on it.

For a [peer](../concepts/peers.md), `places` is what it last reported free, plus the caller's own requests there. It is up to a few seconds old. A peer without limits has no `places`.

## Who May Read It

With [clients](../configuration/clients.md) configured, a client's key or a trusted network, as for other `/olla/` routes. The answer has only the hosts that the client may use, without addresses, models, the reason of a hold or other clients. A [viewer key](../configuration/dashboard.md#behind-a-reverse-proxy-that-does-the-login) shows all hosts and counts everybody's requests, as does Olla without clients.
