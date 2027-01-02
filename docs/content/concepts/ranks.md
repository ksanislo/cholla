---
title: Ranks - Which Request Goes First
description: What the ranks 0 to 9 of a request mean in Olla and on its hosts, who sets them, and how 7 differs from 8 and 9.
keywords: olla rank, priority, max_rank, urgent requests, first token, pause, queue order
---

# Ranks

A rank says how important a request is, from 0 to 9. A higher number goes first.

| Rank | Meaning | Examples |
|------|---------|----------|
| 9 | Somebody is waiting for this answer right now, and every second counts | A spoken answer |
| 8 | Somebody is waiting right now, but a second or two does not matter | A chat on the phone |
| 7 | Important, but nobody sits and waits | A job that should be done before the normal ones |
| 5 | The default | Everything that says nothing |
| 1 to 6 | Normal work. Whoever waits rises here, up to 6 | Agents at 5, a long job over night at 2 |
| 0 | Only in idle time | See [below](#zero) |

Without any setting every request counts as 5, so all are equal and the first one comes first.

Most of this needs the [queue](queueing.md). Without it nobody waits in Olla, and it lets nobody go ahead on a host that is at its limit. Ranks then only keep low ones out of the way, with [rank routing](load-balancing.md#route-by-request-rank) or [`reserved_slots`](queueing.md#places-kept-free). A host that knows ranks still goes by them: it orders its own line, and a Saguaro also pauses less important answers by itself.

## 7 against 8 and 9

| Situation | 7 | 8 and 9 |
|-----------|---|---------|
| In the line | Ahead of everything lower | The same, and 9 is ahead of 8 |
| The first of the task's `prefer_hosts` is full, another host has a free place | Takes the free place, and nobody is paused | [Go ahead](queueing.md#preferred-first) of a less important answer on the preferred host. Without `prefer_hosts` they take the free place too |
| Everything is full | [Goes ahead](queueing.md#overtake) of an answer with a lower rank, which is paused and goes on later | The same. 9 also pauses an 8, and nobody pauses a 9 |
| Others have waited for a host for long | Comes before all that were sent with 6 or less, however long they have waited | The same. Nobody rises to 7, 8 or 9 by waiting |
| An older Saguaro, without `priority_range` | Pauses nobody | Pause answers up to 7. 9 does not pause an 8 |
| Several hosts have a free place and hold the model | The order of the day decides | The host that would give the first token soonest takes it. See [below](#soonest) |

Waiting raises a request by one rank a minute ([`age_step`](queueing.md#the-queue)), but only up to 6. One of rank 2 that has waited for four minutes is therefore equal to a new 6 and comes first, while a new 7 comes before both. One that was sent with 7, 8 or 9 keeps its rank, so those three are only ever given on purpose. If enough requests of rank 7 to 9 come to keep every host busy, the others wait until `max_wait` is over and then get a `503`.

Pausing needs a [Saguaro](../integrations/backend/saguaro.md#priority), where the key that Olla uses may reach that rank, and an answer that is streamed. Which answer pauses, and how soon after it has last gone on, is up to the host.

Keep 8 and 9 for requests that somebody waits for. If everything is urgent, nothing is.

## The host that answers soonest {#soonest}

An urgent request (8 or 9) does not always go to the host that the order of the day would name. When several of them have a free place and hold the model, Olla asks what the requests that already ran on each host cost, and sends it where the first token would come soonest. Somebody waits for that answer, so there the time before it counts more than the order.

The guess for one host is the time to read what is not already cached, at the speed the requests there have shown, plus the wait that a host of that busyness has shown. Nothing is guessed from a host's name, its priority or a setting: only what its own requests took, over the last ten minutes.

The order of the day is kept unless the other host is clearly better: more than 0.3 seconds sooner and more than a quarter of what the order would have taken. Two hosts near one another would otherwise take turns with every request. Where fewer than five requests of that model have run on the host the order would have chosen, nothing is changed either, as there is not enough there to go by. Only a chat that a host is known to hold is counted as read there, so a chat that goes back to the host it was on stays there; a chat that nobody has seen is read in full everywhere, however much of the prompts of other chats a host has read.

`prefer_hosts` and a [client's](clients.md) own order of hosts still come first, and so does a host that is paused or held back: this only picks among the hosts the rest have already left. Ranks 0 to 7 are never affected.

The answer says which host took it, in `X-Olla-Routing-Reason`, as `soonest_first_token: 0.42s of 1.90s`: how soon the first token would have come there, and on the host the order named.

## Who sets it

From strongest to weakest:

1. A rank in an endpoint's own [`headers`](../configuration/reference.md#custom-outbound-headers-headers). It counts on that host for everybody, even above a `max_rank`. In Olla's line it changes nothing.
2. The client's [`max_rank`](../configuration/clients.md#capping-priority), 5 if not set. It only lowers.
3. The [task's](model-ranking.md) `rank`, whatever the request says.
4. The request itself, in a header or a body field.
5. `default_rank`, 5 unless changed. It counts here only. The host is told nothing then and uses its own default, unless the client's `max_rank` is below `default_rank`: then the host is told that limit.

A host may limit the rank further for the key that it gets. Behind a [linked gateway](peers.md#priority) the limits of both count.

A request says its rank as a whole number, or as one of the words `low` (1), `normal` (5) and `high` (9) in any case. Olla uses the first that it can read from the top-level `body_field`, then from `headers` in order. With a Saguaro or a peer among the endpoints, the field `rank` and the header `X-Saguaro-Rank` come before those, numbers only. Anything else is ignored, never an error. The names are [settings](../configuration/reference.md) under `proxy.rank_routing` and count without `enabled: true` as well.

## Rank 0 {#zero}

In Olla's line 0 comes last, and rises with the wait like any other.

A Saguaro runs rank 0 only while nobody else is there, so that it might never finish. Olla therefore sends 1 instead, which is the lowest that gets its turn. Whoever wants the host's own 0 for everything that Olla sends to an endpoint can set `X-Saguaro-Rank: "0"` in its `headers`. A linked gateway is told the 0 and does the same with its own hosts.

## Hosts without ranks

Most backends have none. Olla's line, the choice of a host and `reserved_slots` work all the same, but nothing is paused there. Such a host gets the header and the body field as the client sent them, lowered to its `max_rank`, and never the rank of a task.
