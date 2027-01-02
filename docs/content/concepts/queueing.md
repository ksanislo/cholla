---
title: Queueing and Limits - Share a Fleet Between People and Agents
description: Let requests wait for a free place instead of failing, limit how many a client may run at once, and keep places free for more important requests.
keywords: olla queue, max_concurrent, reserved_slots, backpressure, agents, waiting requests
---

# Queueing and Limits

> :memo: **Default Configuration**
> ```yaml
> proxy:
>   queue:
>     enabled: true
>     max_wait: 20m
>     retry_after: 1m
>     age_step: 1m
>     max_queued: 200
>     max_queued_per_client: 50
>     max_queued_bytes: 268435456   # 256 MiB
> ```
> **Key Points**:
>
> - On by default. With `enabled: false`, a request that finds every host full goes to one anyway
> - `clients[].max_concurrent` and `reserved_slots` work with or without the queue
> - The queue and `reserved_slots` need the `priority` balancer

Programs that send many requests, such as coding agents, can fill every host and leave people waiting behind them. Three settings prevent that. Clients need no changes: they keep an ordinary URL, key and model name.

```yaml
proxy:
  load_balancer: "priority"
  queue:
    enabled: true

discovery:
  static:
    endpoints:
      - name: big-server
        max_active: 16
        reserved_slots: 1        # low ranks see 15 places
        # ...
      - name: workstation
        max_active: 2
        reserved_slots: 1
        # ...

clients:
  - name: alice                  # no limit but that of rank 5
    key_file: /etc/olla/clients/alice.key
    keychain:
      big-server: {shared: true}
      workstation: {shared: true}
  - name: agents
    key_file: /etc/olla/clients/agents.key
    max_rank: 2                  # always low
    max_concurrent: 12
    keychain:
      big-server: {shared: true}
      workstation: {shared: true, max_concurrent: 1}
```

## Limits per client

`max_concurrent` is how many of a client's requests may run at once, over all endpoints. In a keychain entry it is the limit on that endpoint. A request counts from when it is given to a host until its answer ends, for whatever reason. One that waits does not count.

Several clients can share one limit with [`limit_group`](../configuration/clients.md#limit-groups), which counts over all of them together.

Without the queue, a request over the limit gets `429` with `Retry-After: 5`. With it, the request waits. One that is over the limit of one endpoint only goes to another.

## Places kept free

`reserved_slots` keeps that many of an endpoint's `max_active` places for requests above the low band ([rank](ranks.md) 4 and up, unless `rank_routing.low_max` says otherwise). It uses the rank after a client's `max_rank`, and does not need `rank_routing.enabled`: the settings under `rank_routing` still say where the rank is read from.

- It must be less than `max_active`.
- If a host [reports fewer places](load-balancing.md#limits-from-the-host) than are to be kept, one stays open to everybody.
- Low requests of a pinned chat count like others: they wait for a place that is not reserved.
- Without the queue it is a preference, like `max_active`: when no host has a place left, low requests share one.

## The queue

A request that finds no free place waits until there is one. This makes `max_active` a real limit for requests that produce text.

- **Order:** highest [rank](ranks.md) first, then first come, first served. Each `age_step` of waiting raises a request by one rank, up to 6, so low ones get their turn among normal work. One sent with 7 or more keeps its rank. `0` turns that off.
- **Nobody holds up others.** A request that can only use a busy host does not delay one that can use another.
- **It reacts at once** when a request ends, and within a quarter of a second to a hold that ended, a host that came back or a report of free slots.
- **[Chats](sticky-sessions.md) wait for their own host** while it is only full, because it has their history in memory. If it is held, down or declines, the chat moves at once. If it stays full, the chat moves [after a limited wait](sticky-sessions.md#full-host) to a host that is free. It does not move back.
- **Loaded models:** a waiting request may [replace a model](load-balancing.md) nobody uses. One that is running requests is only replaced after a wait of 30 seconds, and only if the wanted model is loaded nowhere. `hot_overflow` has no effect.
- **A host that answers `503` with `Retry-After`** did not take the request, which keeps its turn and stays away from that host for as long as it asked. `retry.unavailable_wait` has no effect.

### Ahead of a running request {#overtake}

When a host is full, a request does not have to wait if a [Saguaro](../integrations/backend/saguaro.md#priority) can let a less important answer pause for it. Olla then sends it although the host is at its limit.

- **Who can go ahead:** a request whose [rank](ranks.md) is higher than that of one that is running there, whether this Olla sent it or somebody else did: another gateway, or a program that asks the host directly. With 16 requests of rank 2 on 16 places, one of rank 8 makes 17: 16 answer and one waits on the host, until another ends.
- **Never more than can wait:** each request over the limit needs a less important one that makes way. Those sent there a moment ago count at once, so several that come together do not all count on the same one.
- **Requests from elsewhere** are read from the host's own list (`GET /requests`), every two seconds while there are any. None is expected to make way if the host has no such list, has not given it for five seconds, or does not say what rank the request has. Two gateways that send at the same moment do not know of each other yet: both can go ahead of the same ones, and up to as many requests too many as the host runs at once wait there until others end.
- **Only streamed answers are made to pause.** The client of an answer in one piece hears nothing meanwhile, and the wait for its headers (`response_header_timeout`) could run out. A host pauses the least important answer first, so nobody goes ahead of one that is not streamed, nor of those that rank higher than it.
- **Not past who waits here.** Nobody goes ahead on a host that a request of the same or a higher rank already waits for. Because waiting raises the rank up to 6, a steady stream of requests up to that rank cannot keep a less important one waiting for ever. Ranks 7 to 9 only stay behind others that were sent with as much, and a steady stream of them can keep the rest waiting until `max_wait`. Keep them for the few requests that need it, such as a voice assistant's, and cap the rest with `max_rank`.
- **Only when nothing is free**, except for [urgent requests with preferred hosts](#preferred-first). The order is: a free place, then going ahead, then waiting.
    - A free place on any allowed host comes first, even on one of lower priority. Both requests are answered then, while going ahead only changes which one waits. A request that is not to go to a slow host needs a client or a task without it.
    - A chat goes ahead on its own host, which has its history in memory.
    - Going ahead comes before waiting, since whoever is ahead waits for no answer to end.
    - Among several full hosts, the one with the least important running request is taken.
- **Only on a host that is really full.** A Saguaro pauses an answer when all its slots are taken. While it has one left, because of a `max_active` below its number of slots or because it advises fewer than it has, it would run one more instead. So the limit is kept and the request waits here.
- **`max_active` counts requests that are being answered**. At most that many of the request's rank or a higher one are there at once. With all slots in use the ones that wait on the host come on top of it. `max_concurrent` of a client stays a hard limit, and the one that waits still counts.
- An older Saguaro, without `priority_range`, does this only for ranks 8 and 9 over ranks up to 7. Other backends never pause an answer, so nothing changes for them.

#### Preferred hosts first {#preferred-first}

An urgent request, of rank 8 or 9, of a [task with `prefer_hosts`](model-ranking.md#preferred-hosts) goes ahead on a host of that list before it takes a free place further down the list or on a host that is not in it. Somebody waits for such an answer, a voice assistant's for example, and the list says where it comes soonest. Less important answers that pause for it only lose time.

Olla goes through the list from the start and takes the first host where the request finds a free place or can go ahead. If there is none, everything is as for other requests: a free place anywhere, then going ahead, then waiting.

| Case | What happens | Why |
|------|--------------|-----|
| Rank 7 and lower | A free place anywhere comes first | With a free place elsewhere both can be answered now. Agents would otherwise pause each other for a preference |
| The running answers are as important, or not streamed | The next host | They would not pause, so the request would only wait there |
| The preferred host is full, but a place will soon be free | It goes ahead if it can, else to the next host | Nobody can tell when an answer ends. Olla does not wait for it |
| The preferred host is still loading the model | The next host | A load can take minutes |
| One that waits for the preferred host has its turn first | The next host. Only one sent with the same rank or a higher one has | As [above](#overtake) |
| Several at once | Each needs an answer of its own that makes way, then the next host | Those sent a moment ago count at once |
| A free host has a model that suits the task better | That host | The list decides between hosts that do equally well |
| A host that is not in the list | Only after every free place | Nothing says that it is faster |
| No `prefer_hosts` | As for every request | |
| A chat | It stays on its host while that has a place | Its history is in memory there |

It needs no setting besides the list and the rank, which the task can have itself: `rank: 9`. With `clients` configured, the client that asks needs a [`max_rank`](../configuration/clients.md#capping-priority) that allows it. Linked gateways can be in the list too. Without the queue nobody goes ahead.

- **The key that Olla uses at a Saguaro needs `"max_priority": 9`** in that host's settings. Otherwise an urgent request has rank 5 at most there, and no agent of rank 5 pauses for it. Olla notices from the host's list of requests, counts with the lower rank from then on, and logs a warning that names the endpoint, the client and both ranks. The first request may have waited in the host by then. After the setting has changed, the next request with a higher rank shows it. A rank that the config fixes in the endpoint's `headers` counts from the start.
- **Two gateways at the same moment** can count on the same answer. One of the two requests then waits in the host, although a place is free elsewhere.
- **When nothing is free anywhere,** the list decides alone, so the request may go ahead on a listed host whose model suits the task less well than that of another full host.

### When it does not wait

| Case | Answer |
|------|--------|
| Still no place after `max_wait` | `503`, `Retry-After` is `retry_after` |
| `max_queued` requests or `max_queued_bytes` of request bodies already wait | the same, at once |
| The client has `max_queued_per_client` waiting | `429`, `Retry-After` is `retry_after` |
| Every host that has the model is down, or none may load it | `503` at once, as without a queue |
| Olla is shutting down | `503`, `Retry-After: 5` |

None of these reached a host, so sending the request again is safe. If the chat comes back after its wait ran out, it counts as waiting since the first try.

Embeddings, reranking, token counts and model lists neither wait nor count towards `max_concurrent`.

### Client timeouts

A waiting request gets no bytes at all, so the client's time limit for the start of an answer must be longer than `max_wait`. So must that of a reverse proxy in between (nginx: `proxy_read_timeout`) and Olla's own `server.write_timeout`, unless it is `0`. Olla does not send keep-alive comments while a request waits: they would commit it to a `200`, and an error or another host would no longer be possible.

### With peers

A request without a place waits at the Olla that its client uses, which hears [at once](peers.md#how-soon-a-change-is-known) when a place is free at a [peer](peers.md). Turn the queue on at both.

At a full peer that is not enough: others wait there too, and a freed place is theirs before anybody else can ask for it. So when your Olla has no place at all for a request, because its own hosts are held, down or full, it hands the request to the peer to wait in the queue there:

- **By its rank there**, as far as its key allows. It stands with the peer's own requests, rises with time like them, and may [go ahead of a running one](#overtake) like them.
- **Until there is a place for it, there or here.** A request in line there keeps its rank and arrival among those that wait at your side. When one of your hosts has a place and it is this request's turn, your Olla keeps the place for it and asks the peer to give it back. The peer does so only while the request waits, and refuses it with a mark that says so. If it has begun there, its answer comes from there and the place goes to the next one. If it has not even arrived there yet, your Olla asks again after 50 milliseconds, and then less and less often, up to every 32 seconds, since it may also have begun. So a request may begin a little after a younger one of its rank, also because a place at the peer goes to one that is in line there already. An answer is never produced twice. A chat that the peer has in memory stays in line there for as long as it would wait for any other host.
- **One for each place there.** Only as many requests stand in line as the peer has places for the model, or as many as its `max_active` at your side if that is less. Every place that comes free there then finds one of yours, and all others wait here, where they can take whatever is free first. A more important request, or an equal one that came earlier, does not count those behind it and joins them. Of answers that come in one piece your Olla cannot tell when they have begun, so as many of those as the peer has places count as running.
- **For at most 20 seconds at a time.** Then the peer gives it back anyway, with nothing started. Your Olla looks at its own hosts first and otherwise hands it over again, and it has the same turn there as before. In all it waits no longer than your own `max_wait`.
- **A peer older than 0.11.1 cannot be asked for it.** The three most important requests are then away for 5 seconds at a time if you have a host for them that is up or held, and the first of those that wait for your running hosts stays at home for as long before it goes. Such a peer does not say how many places it has either. As many as your requests occupy there are assumed, and at least one. A peer that could not be asked, for example because a reverse proxy lets only `GET` through to `/olla/fleet`, is treated the same for a minute.
- **In one queue at a time.** Of several peers the one with the highest `priority` that takes it is asked, and the same one again.
- **It counts as waiting at both.** `max_queued`, `max_queued_per_client` and `max_queued_bytes` apply at each. If the peer's queue is full, the request waits here.
- **It counts for its key's `max_concurrent`** all the time, so that this limit always holds. So with one key for everything, a less important request in line at the peer can hold up a more important one of the same key for up to 20 seconds once `max_concurrent` is reached. Give urgent work a key of its own. For the peer's `max_active` at your side it counts only from when it begins, so that less important requests in line there never keep another client's more important one from joining. When several begin, more can then run there than your `max_active` for the peer, but never more than the peer itself allows.
- **Each time is a new request to the peer**, with its whole body: 3 a minute, or up to 12 for each of the three at an older peer. A body of 1 MB is then sent as 12 MB a minute. They count for the peer's [request limits](../configuration/reference.md). One that these refuse waits at your side until the peer's `Retry-After` is over.
- **When the client leaves**, both forget it at once. If that happens in the first 22 seconds and before the answer begins, your Olla counts the request as given up and names no host for it, even if one at the peer had just begun.
- **When your Olla stops**, the client gets a `503` with `Retry-After` at once, as if it had waited here. When the peer stops, the request goes on waiting at your side.
- **When the connection breaks** while it waits there, the request goes to another host if one is left, since nothing of the answer had reached the client. Only where there is none does the client get a `502` that says a host may have begun it.

A free place anywhere comes first, and a chat still waits for its own host as long as that is worth it. A peer that is too old for this, or has no queue, refuses with `Retry-After: 2` when it is full, as does yours when an older one asks. The request then waits at your side only.

`/olla/fleet` reports free places without the reserved ones to an Olla whose key has a low `max_rank`, how many requests could [go ahead of a running one](#overtake), which the peer then accepts although it is full, and with `waits` that requests may wait there.

## Watching it

- `X-Olla-Queue-Time: 1500ms` on answers to requests that waited, and `queue_ms` in the log.
- `GET /internal/stats/queue` shows who runs and waits. A client sees its own numbers only.

```json
{
  "clients": [{"name": "agents", "running": 12, "waiting": 3, "max_concurrent": 12, "longest_wait_ms": 42000, "refused": 8, "given_up": 2,
               "endpoints": {"workstation": {"running": 1, "max_concurrent": 1}}}],
  "endpoints": [{"name": "big-server", "running": 11, "others": 0, "max_active": 16, "reserved_slots": 1}],
  "max_wait": "10m0s", "waiting": 3, "longest_wait_ms": 42000, "queued_bytes": 182044, "enabled": true,
  "since": "2026-01-15T08:00:00Z", "refused": 8, "given_up": 2
}
```

`refused` and `given_up` count the requests that never started, in total and by client, since the start (`since`, which is missing while neither the queue nor a client's `max_concurrent` is on, as nothing counts then). A refused one was told to come back later (`503`, or `429` for a client over its limits); one that was given up left while it waited. Refusals to another Olla are not counted, because it tries elsewhere and counts for its own clients. The Requests page shows the same.

`others` are requests that did not come through this Olla, for endpoints where it can [see them](load-balancing.md#requests-from-elsewhere).
