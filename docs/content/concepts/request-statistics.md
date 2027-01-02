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
- the machine that answered, when the request went to a [linked gateway](peers.md#hosts) and that gateway says which of its machines it was (`behind`)
- time spent waiting, reading the prompt, writing, and paused
- tokens of the prompt, how many of them were cached, and tokens of the output, with thinking apart where the backend reports it
- how it ended: `answer`, `tool_call`, `token_limit`, `error`, `client_gone` or `unknown`
- a chat's name, made up anew at each start, so that the turns of a chat can be added up

Text of prompts and answers is never recorded, nor are keys. These records are in memory only: the last 20,000 requests, and none after a restart. What stays is the [history](#history), which has sums and no single request. A request that is tried on a second host counts once, for the host that answered. One that never got to a host, because the [queue](queueing.md) refused it or the client left while it waited, is not recorded, only [counted](queueing.md#watching-it).

What is not known is left out and never counted as 0. Olla does not change a request to learn more, so:

- A streamed OpenAI answer has token counts only if the client asked for them (`stream_options.include_usage`) or the backend sends them anyway.
- An answer in one piece has times for reading and writing only if the backend reports them.
- Compressed answers, and those over 8 MiB in one piece, are not read.
- Chats are known only with [sticky sessions](sticky-sessions.md) on. Sub-agents that share a session with their main agent count as the same chat.

## How it is added up

There is a line for each model on each host, and one for each task. Every machine behind a [linked gateway](peers.md#hosts) has a line of its own. Requests that failed, were given up, or whose end is not known are counted, and left out of everything else.

- **Time per turn** runs from the arrival of a request to the end of its answer.
- **Waiting** ends when a host begins with the request, if the host says when that was. If not, it ends when the request is sent. It includes attempts on hosts that failed. Only requests that reached a host count, so when the queue is so full that requests are refused or given up, the real waiting is worse than shown here. How many those were, by client, and who waits now is at [`GET /internal/stats/queue`](queueing.md#watching-it).
- **Reading** is what the host measured. From a host that reports nothing, it is the time from sending to the first token of a stream. Any queue inside that host is then part of it, so such times are marked (`read_may_wait`, or "≤" on the dashboard) and left out of the reading speed and the estimate.
- **Pauses** are in neither the reading nor the writing time of a Saguaro, so its speeds are those while it worked. If it reports a pause but not both of these times, the times measured here are left out, because the pause is part of them. If a host that can pause answers reports nothing, or the request went to a [peer](peers.md), the writing time is marked like the reading time (`write_may_pause`) and left out of the writing speed and the estimate. So a peer has a writing speed only if the answers carry the backend's own timings.
- **Speeds** are all tokens divided by all the time they took. Reading counts only the part of the prompt that was not cached.
- **Classes** split a line by how much of the prompt had to be read: under 8k tokens, 8 to 64k, over 64k, and unknown.

A request is recorded under the spelling the host that answered has for the model, not under the name a client asked for. Two names that differ only by case, or by a name the host takes for the model, count as one model; two that differ by more than that count as two. The lists of models follow the same spelling: `/olla/models`, and the hosts behind a linked gateway, name a model as the host that has it lists it.

## Estimate

For each model and host there is an estimate of a turn with the model's usual prompt:

```
usual waiting + uncached prompt / reading speed + usual output / writing speed
```

Pauses are not part of it. How much a model writes per turn is taken from all hosts, the speeds and the waiting from the one host. With fewer than five turns for any part there is no estimate, so a host that does not report its reading times has none.

## History {#history}

The **History** page of the dashboard and [`GET /internal/stats/history`](../api-reference/system.md#get-internalstatshistory) say which group of requests got slower, since when, on which host, and where the time went. A group is any combination of task, client, [rank](ranks.md), host and model: voice on one host against voice on the other, or rank 2 against rank 9. Grouping by host tells the endpoints behind one [linked gateway](peers.md) apart, each on a row of its own: a gateway answers nothing itself, so counting it would count a machine twice over and hide the one that answered.

For each group there are, over 24 hours, 7 or 30 days:

- median and 90 % of the time per turn
- where the time of a mean turn went: **waiting here**, **waiting at the endpoint**, **reading**, **writing** and **paused**. What no endpoint and no answer tells is **not known**
- how the requests ended, and how many were refused and why, tried again on another host, [went ahead](queueing.md#overtake) or were paused. Unlike above, requests count that never got to a host. They are under "no host"

**Changes** compares the running hour and the one before it with the week before. It names a group that is clearly slower, such as "p90 2.1 s, before 0.9 s, mostly reading", or that fails or is refused more often. It needs 20 requests now and 50 before, at least four that failed if it is about failures, and a difference that chance gives in hardly one of 700 looks. So a group with little to do is never named. The last day before is left out if the others say enough, since a change that began yesterday would otherwise soon look normal. A busy time that comes every day is not named slower: with 20 requests at the same time of the day on at least three days, it also has to be clearly slower than most of those. So a job that has become slow only at the same hours is named for about four days, and then counts as usual. Requests that fail are named all the same. Nobody is notified.

Times are counted in steps of 9 %, so a median or 90 % is off by less than a tenth, also over many days.

### Where it is kept {#history-folder}

One file a day, with one line per hour and group: numbers, and names of tasks, clients, hosts and models. Never text, keys, addresses or chats. A model name that no host has is counted as `(other)`, whoever asks for it.

There is usually nothing to set. Olla uses the first of these:

1. [`history_folder`](../configuration/reference.md#history-folder), if it is set
2. the folder that systemd gives with `StateDirectory=`. The container image uses `/app/data`: mount a volume there, or the history is gone with the container
3. a folder beside the config file, named after it: `config-history` for `config.yaml`

If it may not write in the last one, the history is in memory only and is lost at a restart. The log says so once, and how to change it.

- Files are kept for 90 days and 64 MB in all. The oldest go first, one at a time, and the days count from the last one before today: a clock that is wrong for a day deletes next to nothing. A group takes 1 to 2 KB for each hour in which it has requests, so with more than some 20 groups in every hour, day and night, it is less than 90 days.
- It is written every two minutes and at the end, so a crash loses little. A damaged line is skipped, the rest counts.
- With a full disk or a folder that it cannot write to, Olla warns once, goes on in memory, and writes again when it can. No request waits for it.
- Two Ollas never share a folder. The second one warns and keeps its own in memory.
- An hour has at most 200 groups. Further ones are added up as `(other)`.

The same folder has `hosts-v1.json`, with the names and the models that the hosts [last listed](health-checking.md#at-the-start). It has no addresses or keys.

Delete the files to forget it all, with Olla stopped.

## Hosts that say more

A Saguaro that has `GET /requests` is asked every two seconds for the state of its requests, as long as some of them came from this Olla. Olla finds its own by the name it gives each attempt in `X-Saguaro-Request-Id`; a client cannot choose that name. This tells apart requests that wait there, are read, written or paused, and gives the host's own times. Older ones without the list work as before.

For other backends the live state is `waiting`, `reading` or `writing` for a stream, and `running` for an answer in one piece. A request sent to a [peer](peers.md) counts for the peer, without the state on its host.

## Who sees what

A client's key shows the requests of that client only. Everybody else who may read the status API sees all of them, including the names of clients. The [history](#history) is not for clients at all: every client key and every linked gateway gets a `403`.
