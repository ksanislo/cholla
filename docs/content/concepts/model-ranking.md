---
title: Model Ranking and Tasks - This Model or Better
description: Rank your models in one short file and give names such as "coding" to the least model that will do. Olla uses a better one that is loaded and saves a swap.
keywords: model ranking, tasks, model levels, downgrade, model swapping, ranking file, or better
---

# Model Ranking and Tasks

> :memo: **Configuration**
> ```yaml
> model_ranking_file: "ranking.yaml"   # next to this file, or an absolute path
> ```
> ```yaml
> # ranking.yaml
> ranking:                  # best first; equals on one line
>   - large-chat
>   - [medium-chat, medium-coder]
>   - small-chat
>
> tasks:                    # each accepts this model or a better one
>   default: medium-chat
>   coding: medium-coder
> ```
> **Key Points**:
>
> - Clients ask for a task by using its name as the model
> - Changes to the file take effect within seconds, without a restart
> - Off until `model_ranking_file` is set. That one line is enough: what it needs beside it is [on by default](../configuration/reference.md#together)

A host that can hold one large model at a time spends minutes swapping when each client insists on its own. Most of them only need a model that is good enough. The ranking says which models are better than others, and a task names the least one that will do.

Nothing about the order is built in. Task names are free text, and none has a special meaning.

## The File

`ranking` lists levels, best first. A level is a model, or a list of equals in order of preference. Use the names the backends report. `tasks` maps a name to a model of the ranking, or to a longer form:

```yaml
tasks:
  default: medium-chat
  agentic:
    at_least: medium-chat     # the only setting that is required
    load_better: true         # may also load a better model, if a host lacks this one
    prefer: best              # of the loaded ones; "nearest" is the default
    exclude: [medium-coder]   # never these
    order: [large-chat, medium-coder, medium-chat]   # own order instead of the ranking, best first
    requires: [vision]        # only models that can do this: vision, tools
    degrade: true             # rather a worse model than none, marked X-Olla-Degraded
    swap_protect: 45m         # keep a model this long after a chat used it
    context: 262144           # only where a request may be this long, in tokens
    aliases: ["old-model:7b"] # more names for this task
    prefer_hosts: [gpu-2]     # use these first
    rank: 8                   # how important its requests are, 0 to 9, whatever they claim, up to the client's max_rank
    set: {temperature: 0.2}   # request fields, see below

lacks:                        # models that cannot do something
  vision: [medium-coder]
  tools: [small-chat]
```

`lacks` applies to every task. A request with an image skips the models listed under `vision`, and one that offers tools those under `tools`. If that leaves nothing on the task's own level, the nearest better level takes its place. A [Saguaro](../integrations/backend/saguaro.md#installed-models) says itself what its models [can do](../integrations/backend/saguaro.md#abilities), and that counts before `lacks` on that host.

**Models that are not in the ranking** are never chosen for a task. They still answer when asked for by name, so leave embedding and reranking models out.

### Context Size {#context-size}

A chat that outgrows its host has to move or be cut short. Add a size to the name of any task, or of one of its aliases, and it is only answered where a request of that length surely fits. A client can then rely on it from the first message. The number counts in units of 1024 tokens:

| Name | Tokens |
|------|--------|
| `coding` | any host will do |
| `coding-256` | 262144 |
| `coding-384` | 393216 |
| `coding-1024` | 1048576 |

**Use the context limit that is set in the client**, and the same name for the whole session. A chat with a limit of 512K then begins as `coding-512`, and its first short message already goes to a host where it can grow that far, even if a smaller one is free. It never has to move for its length, so what the host has in its cache stays useful.

**Without a size**, `coding` promises no length. Such a chat may begin on any suitable host, and [moves to a larger one](load-balancing.md#context-fit) once it no longer fits, also if only the host itself finds that out and is a Saguaro. The new host then has to read the whole chat again, which takes a while for a long one. With a size it is on the right host from the start.

Nothing has to be written for them: the line for `coding` counts for every size, also after you change it. The size only decides which hosts have the room. The models are the same, a chat that goes from one size to another stays on its host if that has enough, and the statistics count all of them as `coding`.

- Any whole number from 1 to 99999 works, without zeros in front. Model lists only show `-256`, `-512` and `-1024`, and only where a host has the room.
- A name that means something by itself comes first: a task, an alias (also one with a `*`), a model of the ranking, or one that a host here has.

A task can also say itself how much it always needs. The name is free there:

```yaml
tasks:
  reading: {at_least: medium-chat, context: 2097152}
```

`/olla/proxy/v1/models` gives the number as `context_length`.

**Do not write a line for `coding-256` beside one for `coding`**, unless it is to be something else. Such a line still works, but it is then a task of its own: it does not follow when you change `coding`, and a chat that goes from one to the other may change its host. Cholla names such lines in its log when it reads the file.

A host qualifies with a model if the context it [reports](load-balancing.md#limits-from-the-host) for that model is large enough, or else its `context_size`. When both are known the smaller one counts. What a Saguaro declares counts at once, also for a model that it has never loaded: if less turns out to fit, the host says so after the first load and no longer qualifies. Set `context_size` on

- a host that promises more than works in practice
- a host that cannot say, such as a llama-swap whose models have not all been loaded since Olla started. Until a model has been loaded once, `context_size` stands for it. For models that are never reported, make it the smallest that applies

A [linked gateway](peers.md) needs no `context_size`. It says how long a request may be on the best of its hosts, and is told the length with each request for such a task, so that only a host with that much answers there. If one of its hosts does not say how much it has, set `context_size` to what that one takes: it then counts even if the others report less, and only such a host gets the requests that are too long for them. It is also an upper limit for the whole gateway, so it must not be less than the most that any of its hosts reports. Better: set `context_size` for that host at its own gateway, and none here. One before 0.15.0 does neither: set `context_size` to what all of its hosts have.

If every host that qualifies is full, held or down, the request waits or gets a `503` as usual. If none qualifies at all it gets a `404` with the code `context_unavailable` at once, which names the largest size that this client can have, and the task is not listed.

### Several Names for One Task {#aliases}

Programs often have a model name built in. `aliases` makes old names mean the task, without repeating it. They may contain `:`, `/` and `.`, and are listed like tasks. A name that a model on one of your own hosts has is refused.

An alias may end in `*` and then stands for every name that begins like it, in any case:

```yaml
aliases: ["old-model:7b", "old-*"]
```

- Names that mean something by themselves come first: tasks, aliases without `*`, [model aliases](model-aliases.md) and models on hosts that the client may use, even while the host is down. A model that only a [peer](peers.md#names) has and that your ranking does not list does not count. Olla does not know the models of a host that it has not reached since it started. Among patterns the longest wins.
- `*` may only be the last character, and two tasks cannot have the same pattern.
- Patterns only apply to chats and completions. Embedding, reranking and audio requests keep their `404`, so that no chat model gets them.
- Patterns are not in model lists. Through a [peer](peers.md), the first Olla settles the name.

`*` alone is an error. It would answer every client's typing mistakes with the wrong model instead of a `404`. To allow just that, set a [`default_model`](../configuration/reference.md#default-model), or for some programs only, give their client [`any_model`](../configuration/clients.md#any-model).

A task called `default` is the default model by itself: it answers every chat with an unknown name, or with none.

The log has a line for the first use of each such name, and `/internal/status/endpoints` counts them per client under `model_ranking.wildcard_names`, up to 256 since the start.

### Request Fields {#request-fields}

A task can add JSON fields to its requests, for clients that cannot set them:

```yaml
tasks:
  house:
    at_least: small-chat
    aliases: ["some-model:7b-instruct-q4_0"]
    set:                          # unless the client sent it
      temperature: 0.3
    set_for:                      # the same for one model, before "set"
      medium-chat: {temperature: 0.7, top_k: 20}
    force:                        # whatever the client sent
      chat_template_kwargs: {enable_thinking: false}
```

- A task may be answered by several models. Put sampling values that suit only one of them under `set_for`.
- Objects are merged, so other `chat_template_kwargs` of the client stay. A field sent as `null` counts as not sent. `max_tokens` and `max_completion_tokens` count as one.
- `model`, `messages`, `system`, `prompt`, `input`, `stream` and the fields that carry the [rank](ranks.md) cannot be set: `body_field`, and with it `rank` and `priority`. The limit is 16 KiB per task.
- They apply to `/v1/chat/completions` and `/v1/messages`. On the latter only `temperature`, `top_p`, `top_k`, `max_tokens`, `stop_sequences`, `metadata`, `thinking`, `output_config` and `chat_template_kwargs` are added, and the last one not when the client sent `thinking`, unless forced. Whether a backend reads `chat_template_kwargs` there is up to it.
- **Not covered:** `/v1/completions`, `/v1/responses`, embeddings, Ollama's own `/api/` routes, and requests that name a real model or `min:`.

### Preferred Hosts {#preferred-hosts}

For short requests a small fast host can beat a large busy one:

```yaml
tasks:
  voice:
    at_least: small-chat
    prefer_hosts: [gpu-2, gpu-1]
```

Of the hosts that would do equally well by the steps below, the first of these with the model loaded and a free place is used, before priority counts. Olla never waits, loads a model or uses a further level for the sake of it. A chat stays where it is unless that host is full. Then it moves rather than waits. With a [queue](queueing.md), a request of [rank 8 or 9](ranks.md) even [goes ahead of less important ones](queueing.md#preferred-first) on a listed host before it uses a free place further down the list. A name that is no endpoint is only a warning, listed under `unknown_hosts` in the status, so that two Ollas can share a file.

### Through a Peer {#through-a-peer}

The first Olla settles the model and the fields, and sends both to a [peer](peers.md). It sends the task's name along in `X-Olla-Task`, and if the peer has a task of that name, its own `prefer_hosts` apply. The peer's `set`, `force`, `rank` and levels do not. When both have a task of the same name, [yours counts](peers.md#names). A task's `rank` crosses with the request, and the [peer's own limit](peers.md#priority) applies to it.

## Which Model Answers

A request for a real model gets that model. A request for a task gets, in order:

1. A suitable model that is loaded and has a free place: the nearest level first, so that a stronger model stays free for work that needs it. Among equals the host's priority decides.
2. On a host with nothing loaded: the named model, or an equal if the host lacks it. A better one is only loaded with `load_better`.
3. With a [queue](queueing.md), a free place on a host where a suitable model is loaded, however long that takes within `max_wait`.
4. In place of another model that nobody is using.

A model with running requests, or with a chat that was active within `swap_protect`, is not replaced while there is another way, which includes waiting. The turns of a chat itself do not count once that model [cannot answer it any more](load-balancing.md#avoid-swapping-models-that-are-in-use). When `max_wait` is over a recent chat no longer protects a model, but running requests always do, and the client gets a `503` with `Retry-After`. Without a queue there is no waiting, so a request shares a suitable model beyond its limit, and replaces one in use only if there is none.

If only better models would do and none of them is loaded, the request waits in the queue for one in case another request loads it, and otherwise gets a `503`. Set `load_better` for a task whose own level no host has.

**Chats keep their model** while it is loaded, even if a nearer one appears. Afterwards they get another that is good enough, never a worse one. The exception is `degrade`.

### Naming a Model {#names}

A chat that names a ranked model gets that one first. Olla looks for, in this order:

1. a free place where the model is loaded
2. a host that can load it, because it is empty or nobody is using what it has
3. a free place with a better model that is loaded
4. otherwise the request waits

So a name always gets its model loaded, and nobody waits while a better one is free. `X-Olla-Model` says which one has answered. A task is different: it takes a better model that is loaded before it loads anything.

- If a better model is in use all the time, it does not keep the named one away for ever. When the name is asked for again after 30 seconds, its model is loaded even so, as soon as the host allows it.
- A name that is asked for only now and then is remembered as well. Once one of its hosts is free, with nothing running and no chat within `swap_protect`, Olla loads the model there by itself, with a request for one token. It forgets the name when the model has been loaded anywhere, or when nobody has asked for it for 4 hours. If the load fails, or somebody else takes the host back at once, it tries there again after 5 minutes, then 10, and so on. While the better model is busy without a pause, that one goes on answering.
- A conversation that a better model has answered gets the named one as soon as that is possible.
- If all hosts with the model are off, a better one that is loaded answers. Otherwise the client gets a `503`.
- A name that no host has is [unknown](../configuration/reference.md#default-model), even if it is in the ranking.
- Embeddings, requests with [`X-Olla-Min-Quality`](quality-tiers.md) and those from a [linked gateway](peers.md) get what they name.

To give a client exactly what it names, set [`or_better: false`](../configuration/clients.md) for it.

### Asking for a Level

`min:medium-chat`, or the header `X-Olla-Min-Quality: medium-chat`, asks for that model's level as with [quality tiers](quality-tiers.md). With a task the header can only raise the level. `quality.degrade` applies to these requests, and not to tasks.

## Making Room Again

A better model that nothing needs any more makes room after `quality.downgrade_after`. That is 30 minutes with a ranking file; `0s` switches it off:

```yaml
quality:
  downgrade_after: 20m
```

The time runs from when something last **needed** the better model, or from when it was loaded. A request needs it if **the lesser model could not have answered it on that host**:

- It names the better model, or its task asks for more than the lesser one.
- It has pictures or tools, and the lesser one cannot do that there.
- The lesser one has less context there than the task, the [ending](#context-size) of its name or the length of the chat takes.

A running answer counts until its end. A chat that the lesser model could have answered as well does not count, even if it landed on the better one, and the same goes for one from a linked gateway. After a start of Olla, or a change of the ranking, the time begins anew.

**What others do with the model counts as need too,** since Olla cannot know what would have been good enough for them: programs that use the host directly, its own page, or another gateway with the same host. A Saguaro lists such requests, or says when it was last used. Other servers only show them in their slots while they run, so short ones may go unseen. Of a host that says nothing about others, Olla knows only its own requests, and may unload a model that somebody else is using between two requests. If such a host is shared, set `downgrade_after: 0s`.

If the better model is loaded again soon after it was replaced, within the time that it had been kept for, that time is doubled for this host, up to 4 hours. It is normal again once the host has stayed with the lesser model for as long. The log says both.

**With a [`default_model`](../configuration/reference.md#default-model), or a task called `default`,** the host then goes back to that model by itself, even if nobody asks:

1. Requests that need no more than the default model go past the better one from then on, and wait if there is no other place.
2. What is running there goes on to its end.
3. Olla sends a request for one token, which loads the default model. That one is in no statistics.

Anything that needs the better model before the load has begun puts it off for the whole time again. Olla also gives up if the host has loaded something for somebody else meanwhile. One host loads at a time. One that waits for a long answer does not keep another from its turn, and a held one gives up its turn at once. After a failed load a host is left alone for 5 minutes, as after any other, and if it has the better model again by then, for the whole time. The request is not repeated when somebody else has taken the host back. Requests that waited for the load use what the host has then, as soon as it has said that the load came to nothing. Of a host that does not say so, Olla waits up to 30 seconds for it. `swap_protect` does not count here: a chat goes on with the default model, which reads it anew once. If its next turn is more than that model can do, it gets the better one again.

These never go back: hosts with nothing loaded, held ones, those with `only_when_loaded`, models in `alongside_models`, models that are not in the ranking, and hosts behind a linked gateway, which has its own rule. The dashboard says when a host goes back and to what, and the log why.

**With `quality.recent_need`,** the host goes back to the best model that requests needed within that time, and to the default model only when none was. That is 15 minutes only where `downgrade_after` is left to its own default: a config that sets `downgrade_after` gets `0s`, the old behaviour, until it says otherwise:

```yaml
quality:
  recent_need: 15m
```

A request needs the least capable model that would have done for it, since a better one was needed only because that one could not answer. Needs count across all hosts, not only those noted for the loaded model of this one. What that host cannot load is passed over, and so is a model that another of Olla's own hosts already has with a place free, for the next one down. The request for one token then names that model. Nothing else changes: a host never loads a model better than what it has, and a model that is loaded already means that nothing happens and its time runs on.

**Without a default model** Olla does not change a better model by itself, except for one that [was named](#names). Then, and for a task below the default one, it takes the next request for a lesser task to load that task's model. In that case the host must be running nothing, and no chat may have used the model within `swap_protect`, which is the task's if set, else the [client's](../configuration/clients.md), else `proxy.model_affinity.swap_protect`. A chat that already has the better model keeps it then.

## Changing the File

Olla reads the file every 2 seconds and applies a change once it has seen the same content twice. Running requests finish as they began, and chats keep the model they have.

A file that is missing or has an error is **not used**: the last good version stays in force, the log has a warning, and `/internal/status/endpoints` shows the error under `model_ranking`. At startup it is an error, which `--validate-config` finds as well. These are errors:

- a task whose model is not in the ranking
- a model listed twice, or two tasks whose names differ only in case
- a task or alias with the name of a model or of a [model alias](model-aliases.md)
- a negative `context`
- an alias with a `*` anywhere but at its end, or nothing else
- a task called `default` while [`default_model`](../configuration/reference.md#default-model) is set to something else
- no task with the name that a client's `any_model` has
- an unknown setting

A ranked model that no host has is no fault: the file only says which model is better, and what can be used is what the hosts report. Such a name is in no list of models and not on the dashboard. The log names them once after the start, and the status under `missing_models`, in case one is spelled wrong. Whether a task has the name of an unranked model can only be known once the hosts have been asked. A changed file is then refused; one read at startup stays in use, with a warning and the name under `shadowed_models`. This is about your own hosts only. What a [peer](peers.md#names) calls its models and tasks never makes a file invalid: your names count, and the log says which of the peer's are left out.

Olla only needs permission to read the file. In a container, mount its directory rather than the file itself, or an editor that replaces the file goes unnoticed.

`model_ranking_file` replaces `quality_tiers`. Setting both is an error.

## Seeing What Happens

`/internal/status/endpoints` shows for each host that [reports its models](load-balancing.md#avoid-swapping-models-that-are-in-use):

```json
"loaded_models": [{
  "model": "large-chat", "tier": "large-chat",
  "loaded_since": "2026-01-10T09:00:00Z",
  "last_needed": "2026-01-10T09:42:10Z",
  "in_use": false, "downgradable": false
}]
```

`tier` is the level, named after its first model. `last_needed` is when a request last needed that level. `goes_back_at` and `goes_back_to` say when the [default model](#making-room-again) takes its place, and which that is. Clients with a key do not see this. The log has a line with the reason whenever a request replaces a loaded model.

Tasks are listed by `/olla/proxy/v1/models` like [aliases](model-aliases.md), and `X-Olla-Model` names the model that answered.
