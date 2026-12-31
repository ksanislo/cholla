---
title: Request Statistics - What Requests Do and How Long Turns Take
description: See every running request, and compare models and hosts by the time a turn takes instead of by tokens per second.
keywords: olla statistics, time per turn, tokens per second, live requests, latency by model
---

# Request Statistics

Olla remembers how long each request took and where the time went. The numbers are on the **Requests** page of the [dashboard](../configuration/dashboard.md) and at [`GET /internal/stats/requests`](../api-reference/system.md#get-internalstatsrequests). There is nothing to configure.

Models are compared by **time per turn**, not by tokens per second. A model that thinks less can answer sooner although it writes fewer tokens per second.

Nothing is routed by these numbers yet.

## What is recorded

For each request that was sent to a host:

- model, host, client name, and the [task](model-ranking.md) or alias it asked for
- time spent waiting, reading the prompt, writing, and paused
- tokens of the prompt, how many of them were cached, and tokens of the output, with thinking apart where the backend reports it
- how it ended: `answer`, `tool_call`, `token_limit`, `error`, `client_gone` or `unknown`
- a chat's name, made up anew at each start, so that the turns of a chat can be added up

Text of prompts and answers is never recorded, nor are keys. All of it is in memory only: the last 20,000 requests, and none after a restart. A request that is tried on a second host counts once, for the host that answered. One that never got to a host, because the [queue](queueing.md) refused it or the client left while it waited, is not recorded, only [counted](queueing.md#watching-it).

What is not known is left out and never counted as 0. Olla does not change a request to learn more, so:

- A streamed OpenAI answer has token counts only if the client asked for them (`stream_options.include_usage`) or the backend sends them anyway.
- An answer in one piece has times for reading and writing only if the backend reports them.
- Compressed answers, and those over 8 MiB in one piece, are not read.
- Chats are known only with [sticky sessions](sticky-sessions.md) on. Sub-agents that share a session with their main agent count as the same chat.

## How it is added up

There is a line for each model on each host, and one for each task. Requests that failed, were given up, or whose end is not known are counted, and left out of everything else.

- **Time per turn** runs from the arrival of a request to the end of its answer.
- **Waiting** ends when a host begins with the request, if the host says when that was. If not, it ends when the request is sent. It includes attempts on hosts that failed. Only requests that reached a host count, so when the queue is so full that requests are refused or given up, the real waiting is worse than shown here. How many those were, by client, and who waits now is at [`GET /internal/stats/queue`](queueing.md#watching-it).
- **Reading** is what the host measured. From a host that reports nothing, it is the time from sending to the first token of a stream. Any queue inside that host is then part of it, so such times are marked (`read_may_wait`, or "≤" on the dashboard) and left out of the reading speed and the estimate.
- **Pauses** are in neither the reading nor the writing time of a Saguaro, so its speeds are those while it worked. If it reports a pause but not both of these times, the times measured here are left out, because the pause is part of them. If a host that can pause answers reports nothing, or the request went to a [peer](peers.md), the writing time is marked like the reading time (`write_may_pause`) and left out of the writing speed and the estimate. So a peer has a writing speed only if the answers carry the backend's own timings.
- **Speeds** are all tokens divided by all the time they took. Reading counts only the part of the prompt that was not cached.
- **Classes** split a line by how much of the prompt had to be read: under 8k tokens, 8 to 64k, over 64k, and unknown.

Two names for one model count as two models.

## Estimate

For each model and host there is an estimate of a turn with the model's usual prompt:

```
usual waiting + uncached prompt / reading speed + usual output / writing speed
```

Pauses are not part of it. How much a model writes per turn is taken from all hosts, the speeds and the waiting from the one host. With fewer than five turns for any part there is no estimate, so a host that does not report its reading times has none.

## Hosts that say more

A Saguaro that has `GET /requests` is asked every two seconds for the state of its requests, as long as some of them came from this Olla. Olla finds its own by the name it gives each attempt in `X-Saguaro-Request-Id`; a client cannot choose that name. This tells apart requests that wait there, are read, written or paused, and gives the host's own times. Older ones without the list work as before.

For other backends the live state is `waiting`, `reading` or `writing` for a stream, and `running` for an answer in one piece. A request sent to a [peer](peers.md) counts for the peer, without the state on its host.

## Who sees what

A client's key shows the requests of that client only. Everybody else who may read the status API sees all of them, including the names of clients.
