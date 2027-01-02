# Load Balancing

!!! warning "The container image here is Olla's"
    Examples on this page that run `ghcr.io/thushan/olla:latest` (or `thushan/olla`) get the original Olla, without anything that Cholla adds. For Cholla, [build an image](../getting-started/installation.md#installation-methods) and use its tag.

> :memo: **Default Configuration**
> ```yaml
> proxy:
>   load_balancer: "priority"  # priority, least-connections, or round-robin
> ```
> **Supported**:
> 
> - `priority` _(default)_ - Routes to highest priority endpoint, the least busy one among equals
> - `least-connections` - Routes to least busy endpoint
> - `round-robin` - Cycles through endpoints evenly
> 
> With `priority`, the queue, sticky sessions and more [are on as well](../configuration/reference.md#together).
> 
> **Environment Variable**: `OLLA_PROXY_LOAD_BALANCER`

Olla provides multiple load balancing strategies to distribute requests across backend endpoints efficiently. Each strategy has specific use cases and characteristics to optimise for different deployment scenarios.

For multi-turn LLM workloads, combine any strategy with [Sticky Sessions](sticky-sessions.md) to preserve KV-cache affinity across turns.

## Overview

Load balancing determines which backend endpoint receives each incoming request. The strategy you choose affects:

- **Request distribution** - How evenly load spreads across endpoints
- **Failover behaviour** - How quickly traffic shifts from unhealthy endpoints
- **Resource utilisation** - How efficiently backend resources are used
- **Response times** - Latency based on endpoint selection

## Available Strategies

### Priority (Recommended)

Priority-based selection routes to the highest-priority healthy endpoint first.

**How it works:**

1. Endpoints assigned priority values (0-100, higher = preferred)
2. Selects from highest priority tier only
3. Within same priority, uses weighted random selection
4. Automatically falls back to lower priorities if higher ones fail

**Best for:**

- Production deployments with primary/backup servers
- GPU vs CPU server hierarchies
- Geographic or network-based preferences
- Cost-optimised deployments (prefer cheaper endpoints)

**Configuration:**
```yaml
proxy:
  load_balancer: "priority"

discovery:
  static:
    endpoints:
      - url: "http://gpu-server:11434"
        name: "primary-gpu"
        type: "ollama"
        priority: 100  # Highest priority
        
      - url: "http://backup-gpu:11434"
        name: "backup-gpu"
        type: "ollama"
        priority: 90   # Second choice
        
      - url: "http://cpu-server:11434"
        name: "cpu-fallback"
        type: "ollama"
        priority: 50   # Last resort
```

#### Spill over when a priority tier is busy

By default, priority selection keeps sending requests to the highest-priority
routable tier, even while it is processing other requests. To use spare capacity
on a lower-priority backend, set a positive busy threshold:

```yaml
proxy:
  load_balancer: "priority"
  priority_busy_threshold: 1
```

With `1`, a new request prefers the highest-priority tier containing an endpoint
with no active requests. With `2`, an endpoint stays eligible until Olla tracks two
active requests on it. When a request finishes, that endpoint is eligible
again. If every compatible routable endpoint meets the threshold, selection falls
back to normal priority routing, so the setting does not reject requests.

Backends rarely have the same capacity, so an endpoint can set its own limit with
`max_active`. It overrides the global threshold for that endpoint and works with the
global threshold left at `0`:

```yaml
discovery:
  static:
    endpoints:
      - url: "http://big-gpu:8080"
        name: "big-gpu"
        type: "openai-compatible"
        priority: 100
        max_active: 8
      - url: "http://small-gpu:8080"
        name: "small-gpu"
        type: "openai-compatible"
        priority: 90
        max_active: 2
```

An endpoint without `max_active` (or with `0`) uses `priority_busy_threshold`. When
both are `0` the endpoint has no limit and never counts as busy, unless it
[says how many slots it has](#limits-from-the-host).

**Endpoints of the same priority** are filled evenly once all their limits are known: a
new request goes to the one with the smallest share of its places in use, so with 5 of 12
against 0 of 2 it goes to the second. At an equal share the smaller one goes first, such as
with 8 of 16 against 1 of 2. Idle ones, and tiers where a limit is not known, use the
status-weighted choice. Pins, loaded models and
[ranking levels](model-ranking.md) come first: among equals, one that would have to load
the model gets nothing while another that has it loaded has a free place. Simultaneous
requests are counted one by one with the [queue](queueing.md) on.

The default `0` disables this behaviour. The environment override is
`OLLA_PROXY_PRIORITY_BUSY_THRESHOLD`. Negative values are rejected. Other load
balancer strategies ignore this setting.

Counts include only requests currently proxied by this Olla process, including
open streams, plus the busy slots of others on endpoints with a `slots_url`
(llama.cpp's `/slots` format). They do not measure a backend's own queue or GPU
utilisation. Selection and connection accounting are separate,
so simultaneous requests may exceed the threshold: this is a routing preference,
not a concurrency limit. Existing sticky-session pins keep their endpoint; the
threshold applies when the priority selector chooses an endpoint for a new pin
or an unpinned request.

#### Let a host join before the others are full {#join-at-percent}

An endpoint with a lower priority normally gets work only when the others have no place left. With `join_at_percent` it joins them earlier:

```yaml
      - url: "http://big-gpu:8080"
        name: "big-gpu"
        priority: 100
        max_active: 16
      - url: "http://second-gpu:8080"
        name: "second-gpu"
        priority: 60
        max_active: 2
        join_at_percent: 50        # from 8 requests on big-gpu
        return_to_priority: false  # chats that began here stay
```

- **Below the mark it gets nothing new.** What counts are the running requests on all endpoints with a higher priority, divided by their places. Only endpoints that this request could use count: healthy, not paused, allowed for the key, with a suitable model loaded and room for the context. If there is none, the endpoint is used at once.
- **Every endpoint has to say what it has loaded.** Set `loaded_models_url` or `slots_url` on the endpoint and on those with a higher priority. A Saguaro and a peer report it without that. One that says nothing is not counted, and does not join before the others are full, as soon as any endpoint reports its models or a [ranking](model-ranking.md) is used. Olla warns about such endpoints at start.
- **From the mark on, the emptiest wins.** The endpoint is compared with the others by the share of places in use. The one with the higher priority wins if they are equal, or if the model has to be loaded first. Of several endpoints that have joined, the one with the higher priority goes first, and it counts as one of the others for the next.
- **It fills up one place at a time.** The first place of such an endpoint opens for a new chat at `join_at_percent`, each further one halfway from the mark before it to full, and the last one only when the endpoints before it have no place left for that request. With `join_at_percent: 50` that is 50 and 100 per cent for two places, 50, 75 and 100 for three, and 50, 75, 87.5 and 100 for four. So a slow host is full only when all are. Its places are those for its loaded model, at most `max_active`. What counts is what runs there now, requests of others included, plus the new chat. It never makes a request wait: where no other endpoint could take it, the place is open.
- **Better reasons come first**, as always: a loaded model over one that would have to be loaded, the [nearest level](model-ranking.md) of a ranking, and a task's `prefer_hosts` among those that may be used.
- **Chats stay.** A pinned chat goes on there below the mark as well. With the [queue](queueing.md) it [goes back](sticky-sessions.md#return) once the others are more than 10 points below the mark. A lower priority does not have to mean slower: `return_to_priority: false` on the endpoint keeps its chats there, which saves reading them again.
- An endpoint without any limit is never filled, so nobody joins it.
- For a [peer](peers.md), the places are those that it has free for you and those your requests have there.
- An endpoint that has nothing loaded does not join by itself while others have a free place. [`load_empty_at_percent`](#load-empty-hosts) has it load the model at its mark.

`/olla/places` and `max_active` work as before.

#### Classes of hosts {#load-class}

A priority and a mark say the same thing twice: which hosts get new chats first. `load_class` says it in one word per endpoint, and takes the place of both:

```yaml
discovery:
  static:
    endpoints:
      - url: "http://fast-1:8080"
        name: "fast-1"
        type: "saguaro"
        load_class: all-first       # every new chat while it has a place
      - url: "http://fast-2:8080"
        name: "fast-2"
        type: "saguaro"
        load_class: all-first
      - url: "http://normal-1:8080"
        name: "normal-1"
        type: "saguaro"
        load_class: normal          # the default, and what an endpoint without one is
      - url: "http://old-1:8080"
        name: "old-1"
        type: "saguaro"
        load_class: rear-loaded     # joins once those before it are half full
```

A place of an endpoint opens for a new chat by how full the other endpoints are, the ones a request could not use left out. With four places:

| `load_class` | its places open when |
| --- | --- |
| `all-first` | always, and no other class gets a chat while one of its places is free |
| `front-loaded` | the normal ones are 0, 12.5, 25 and 50 per cent full |
| `normal` | an equal share of the fill among the normal ones |
| `rear-loaded` | those before it are 50, 75, 87.5 and 100 per cent full |
| `all-last` | every endpoint before it is full |

Front-loaded is the mirror of rear-loaded: with `n` places, place `k` opens at 50 / 2<sup>n-k</sup> per cent, the first at 0 and the last at 50. It is the class for a host that is quicker than most but not the one to spend first, and its marks are the ones those of the normal class fill.

- **The class comes before the priority, and the priority decides within it.** Endpoints of one class and one priority fill evenly, as always: the emptiest goes first, and on a tie the smaller one. Several endpoints of one class share equally.
- **It never makes a request wait or fail.** What a request needs comes first, as always: a loaded model over one that would have to be loaded, the [nearest level](model-ranking.md) of a ranking, the room for a context, a task's `prefer_hosts`. Where no endpoint of another class could take the request, the place is open.
- **Chats stay where they began**, by the [sticky rules](sticky-sessions.md) of today, whatever the class. A pinned chat of a rear-loaded host goes back to the ones before it as `join_at_percent` would have it.
- **A linked gateway has a class like any other endpoint**, and its hosts are counted together as [today](peers.md).
- **`priority` and `join_at_percent` keep working** for every endpoint without a `load_class`. An endpoint that has a `load_class` and one of them is an error at the start, which names the endpoint: the two do not mix.

Nothing here comes from a measured speed yet: a class is what the operator says it is. `/internal/status/endpoints` names the class of every endpoint.

#### Avoid swapping models that are in use

Backends that load models on demand, such as [llama-swap](https://github.com/mostlygeek/llama-swap), evict one model to serve another. Spreading requests without looking at what is loaded can make them swap constantly. Give the priority balancer each endpoint's list of loaded models and it steers around that:

```yaml
proxy:
  load_balancer: "priority"
  model_affinity:
    hot_overflow: 2
    swap_protect: 10m

discovery:
  static:
    endpoints:
      - url: "http://gpu-1:8080"
        name: "gpu-1"
        type: "openai-compatible"
        priority: 100
        max_active: 4
        loaded_models_url: "/running"
```

Each new request takes the first of these that exists, by priority within a step:

1. The model is loaded and the endpoint is below its limit.
2. Nothing is loaded, or the endpoint does not report, and it is below its limit.
3. The model is loaded and the endpoint is less than `hot_overflow` requests above its limit.
4. Another model is loaded but not in use, and the endpoint is below its limit. That model is evicted.
5. The model is loaded, however busy the endpoint is.
6. The model is loaded nowhere, and every endpoint below its limit has another model in use: the one of those used least recently.
7. Every endpoint is at its limit: strict priority.

With a [ranking file](model-ranking.md), a request may name a task instead of a model, and any loaded model that is good enough then counts.

##### Load an empty host before it is needed {#load-empty-hosts}

By these steps an endpoint with nothing loaded, for example after a restart or when it unloads its model after a while, gets no work as long as a loaded one has a free place, whatever its priority. With `load_empty_at_percent` Olla has it loaded in time:

```yaml
proxy:
  model_affinity:
    load_empty_at_percent: 50    # the default; 0: never
```

- **When it happens:** a new request comes, and the loaded endpoints with the same or a higher priority have this share of their places in use, all taken together and without that request. With 16 places on one host that is from 8 running requests on. An endpoint with [`join_at_percent`](#join-at-percent) goes by its own mark instead, and only those with a higher priority count. One with a [`load_class`](#load-class) goes by the mark of its class, and a front-loaded one, whose first place opens at once, by this setting: it waits for those of its own class and those before it, or for the normal ones where no other host of its class or before it can answer the request. If all work goes to endpoints with a lower priority, those count.
- **Nobody waits for it.** Olla sends a request of its own that asks for a single token, with the key of the client whose request came. That one and all others go to loaded endpoints until the model is there. If those have no place left, a request goes to the loading one and waits there, as without this setting. The host counts the small request like any other.
- **With little work the endpoint stays empty.** Below the mark nothing is loaded, and nothing is kept loaded.
- **Nothing is replaced.** An endpoint with any model loaded is left alone, and so is one that is [paused](#pausing-an-endpoint), has `only_when_loaded`, does not say what it has loaded, or could not load the model in the last 5 minutes.
- **One load at a time** per endpoint. After one that worked the next is an hour later at the earliest, so that an endpoint which unloads after a few quiet minutes is not loaded over and over, and after a failed one or a restart 5 minutes. A load that a request causes itself is not held up by that.
- An endpoint with a lower priority and without `join_at_percent` gets work only when the others are full, so it is not loaded ahead.
- A [peer](peers.md) is asked in the same way when it has the model loaded nowhere and a host with nothing loaded. An endpoint without any limit is never filled, so nothing is loaded because of it.

It works for chat requests in the formats of OpenAI, Anthropic and Ollama.

##### Which host loads a model {#which-host-loads}

When no loaded model will do, one endpoint has to load one. Of those that have the model and may load it, Olla takes:

1. One with nothing loaded.
2. One whose model is not in use: no request is running or waiting there, and no chat has used it within `swap_protect`.
3. Of several, the one that has been idle for longest, to the minute. Then the one that loads the model fastest, if all of them say how long it takes. Then the one with the highest priority.

An endpoint that holds the only loaded model for a [task of the ranking](model-ranking.md) comes last, as long as another one could load instead. While a [Saguaro](../integrations/backend/saguaro.md#installed-models) is already loading a suitable model, no other endpoint loads one: the requests wait for it, or use one that has it loaded.

A model is in use while its endpoint has active requests, and for `swap_protect` after the last turn of a conversation held there by [sticky sessions](sticky-sessions.md). Existing pins always win, so a pinned conversation can still cause a swap.

A conversation does not stand in its own way. If nothing that the endpoint has loaded can answer its next request, for example because of a picture or its length, its own turns do not protect that model. Those of others do. The request then goes to another endpoint if one can take it, and waits otherwise. What it waits for is in the log, on the dashboard, and under [`waits_for`](../api-reference/system.md#get-internalstatsrequests). Conversations are told apart by their history or the ID of their session, for each client separately, so those with one session ID are one. If neither is known, as with the client's address as the key, all turns count as those of others. A conversation protects the model that it used last.

If a backend keeps small helper models loaded next to the main one, for example a llama-swap group with `swap: false` and `exclusive: false`, list them in `model_affinity.alongside_models`. Otherwise a loaded helper makes the endpoint look occupied by another model, and new requests avoid it.

`loaded_models_url` must answer in llama-swap's `/running` format, or with `loaded_models_format: saguaro` in that of Saguaro's `/health`. Olla reads it every 2 seconds with the endpoint's `auth` and `headers`. Endpoints without it count as step 2, and if no candidate has it these steps are skipped. The names must match the ones requests are routed with, so request models by their llama-swap ID (or an Olla [model alias](model-aliases.md) that maps to it) rather than by an alias defined inside llama-swap.

Another Olla can be ranked by the same steps, one model at a time: see [Peers](peers.md).

#### Pausing an endpoint {#pausing-an-endpoint}

`hold_files` keeps new requests away from an endpoint while a file exists, for example during a game or a training run on that machine. It works with every balancer:

```yaml
      - url: "http://gpu-1:8080"
        name: "gpu-1"
        type: "openai-compatible"
        hold_files:
          - "/run/olla/gpu-1.hold"     # held while this file exists
          - "/run/holds.d"             # held while this directory has a live *.json
```

- **Nothing new is sent there**, whether by a pin, a failover, overflow, a request without a model or a peer. Running requests finish. Olla notices a hold within half a second.
- **Chats move and stay moved.** A chat that did not speak during the hold keeps its place.
- **With no other host**, clients get a `503` with `Retry-After: 30`.
- **A hold never ends by age.** A JSON file in a directory may have an `until` time (RFC 3339), after which it is over. If it names a process on this machine (`host` and `pid`, and best also `pid_start`, field 22 of `/proc/<pid>/stat`), it is over when that process has ended. In a container, where that cannot be seen, it stays. Files starting with a dot are ignored.
- **When in doubt, it is held:** a path that exists but cannot be read counts as a hold. Only a missing one does not.
- **To find a forgotten hold**, look at `/internal/status/endpoints`: `paused` and `holds` with the path, age and first line of the file (or `who`, `reason` and `until` from JSON). `host_paused` is what the host itself says it is doing meanwhile, such as `loading`. The dashboard shows a hold as "paused from here", because it only counts for this Olla: others may still use the host. Clients with a [key](../configuration/clients.md) see `paused` but not the holds. The log has a line for each change.
- **To wait until a held host is free**, poll [`/olla/places`](../api-reference/places.md) for `"drained": true` at that endpoint. It means that the host is held and runs nothing, neither for Olla nor for anybody else. It is only ever true where Olla can see [requests from elsewhere](#requests-from-elsewhere), and is up to a few seconds old, so wait a moment after placing the hold.

Olla warns at startup about a directory that does not exist, and about paths in `/tmp` when systemd's `PrivateTmp` hides them.

The paths are on the machine Olla runs on. A backend can also pause itself: see [Saguaro](../integrations/backend/saguaro.md).

#### Only when loaded {#only-when-loaded}

`only_when_loaded: true` never sends a request that would make the backend load a model, for a desktop whose GPU is also used for other things:

```yaml
      - url: "http://desktop:8080"
        name: "desktop"
        type: "openai-compatible"
        loaded_models_url: "/running"
        only_when_loaded: true
        idle_unload: 10m
```

- The endpoint gets a request only if the wanted model was reported ready within the last 3 seconds. Unknown means no, pins included. Requests without a model never go there.
- Set `idle_unload` to the backend's own idle timeout. The model could otherwise unload between Olla's check and the request, so the endpoint stops counting as loaded one minute early (halfway, if the timeout is under two minutes). After Olla restarts it is not used until Olla sees a request running or a model being loaded there.
- With no other host, clients get a `503` with `Retry-After: 30`.

#### Requests from elsewhere {#requests-from-elsewhere}

`max_active` normally counts Olla's own requests only. If others use a host directly, let Olla look at its slots:

- **llama.cpp or Saguaro:** set `slots_url` (Saguaro has it by default). For `llama-server` that is all: Olla takes its one model as loaded, and places and context from the slots.
- **llama-swap in front of one:** set `model_slots: true`. Olla asks the server of each loaded model, at the address llama-swap's `/running` gives, for its `/slots`. It works when llama-swap runs on the same machine as Olla or gives an address on its own host. Olla sends no credentials there, follows no redirect, and never asks through llama-swap, which could load a model.

```yaml
      - url: "http://127.0.0.1:8080"
        name: "gpu-1"
        type: "openai-compatible"
        max_active: 4
        loaded_models_url: "/running"
        model_slots: true
```

A model that others are using is not swapped out either.

#### Limits from the host {#limits-from-the-host}

An endpoint whose slots Olla can read (see above) needs no `max_active`. The number of slots is then its limit, and follows the loaded model: a server with 16 slots for one model and 8 for another gets as many requests as fit at the time.

- **`max_active` is an upper limit**, as is `priority_busy_threshold`. The smaller of it and the host's number counts.
- **`reserved_slots`** still applies. If the host has no more places than that, one stays open to everybody.
- **A model whose slots are not known yet**, because it was never loaded since Olla started, gets one request to load it. The rest wait in the queue, or go elsewhere. With `max_active` set, that number is used instead.
- **A host that stops reporting** keeps its last number.

[Saguaro](../integrations/backend/saguaro.md#capacity) says more than its slots: how many it advises, what context fits, and how full its memory is.

#### Leave out hosts with too small a context {#context-fit}

On by default. A long request skips hosts whose context cannot hold it, as long as another host can:

```yaml
proxy:
  context_fit:
    enabled: true
    bytes_per_token: 3.5
```

Olla knows a host's context from its slots (see above), or from `context_size` on the endpoint. The smaller one counts, and a host with neither is never left out. What a host said about a model is remembered after it unloads. The size of a request is its text divided by `bytes_per_token`, plus the answer length it allows (`max_tokens`). That is an estimate, on the large side for English. Text in other scripts or dense code has fewer bytes per token: use a lower number for them.

A chat is counted better than that once its host has answered one turn of it. The answer says how long its own prompt was, and that number is kept with the [pin](sticky-sessions.md) of the conversation, so the next, longer turn is measured from it: what the host said, plus what the body has grown by since, divided by `bytes_per_token`. A chat of 172,000 tokens that a host has just answered is then known to be near 172,000 rather than the 230,000 the ratio gives, and stays on the host that read it instead of being read again from the beginning elsewhere. The number is kept as long as the pin, is used for the same conversation and model and never for another client's, is never below a sixth of a byte per token nor above the estimate, and is dropped when the conversation becomes shorter or a host says the request was too long for it. All of this needs sticky sessions: with `sticky_sessions.enabled: false` there is no pin for the number to live with, so the chat is counted by the ratio alone while `context_fit` still works. A body is only read for this when it is long enough for the length to matter, and no setting is needed.

Hosts may also share one memory between all chats. If a host reports how much is taken by running chats, a request that does not fit in the rest is treated as if the host were full: it goes elsewhere or waits in the [queue](queueing.md), which this needs. A host that is running nothing always takes it.

To choose hosts by context size rather than by the length of a request, give a [task a `context`](model-ranking.md#context-size).

If it seems to fit nowhere, the request goes to the hosts with the largest context. The backend's own error is then what the client sees, which coding agents need to shorten the chat.

#### Route by request rank

Off by default. When enabled, the priority balancer looks at the [rank](ranks.md) of each request, which says how important it is, and sends unimportant ones out of the way when endpoints are full:

```yaml
proxy:
  load_balancer: "priority"
  rank_routing:
    enabled: true
    headers: ["X-Priority-Rank", "X-Saguaro-Priority"]
    body_field: "priority"
    default_rank: 5
    low_max: 3
    normal_max: 6
```

[Ranks](ranks.md) has what the numbers mean, who sets them and which one counts. This section is about the choice of a host only.

| Band | Default ranks | While an endpoint has a free slot | When every endpoint is at its limit |
|---|---|---|---|
| high | 7 to 9 | The usual order | The usual order: an endpoint with the model loaded, otherwise strict priority |
| normal | 4 to 6 | Same as high | Same as high |
| low | 0 to 3 | Takes free slots only, without the `hot_overflow` allowance | The lowest-priority endpoint, or with `loaded_models_url` the lowest-priority one it can share without evicting a model |

- **High and normal are routed identically.** The difference between them is for the backend to act on: Olla forwards the header and body field unchanged, except to a [Saguaro](../integrations/backend/saguaro.md#priority), which gets the resulting rank. The [queue](queueing.md), if enabled, serves higher ranks first.
- **Low does not evict models in use** while the model it wants is loaded somewhere. With `loaded_models_url`, it goes over the limit on the lowest-priority endpoint it can share instead.
- **Existing sticky pins win at every rank.**
- **Limits matter.** Without `max_active` or `priority_busy_threshold` no endpoint is ever full, so ranks change nothing.
- **An endpoint's own `headers`** come before anything the client sent or Olla made of it. If they contain a rank, such as `X-Saguaro-Priority: low`, every other rank header and the body fields `rank`, `priority` and `body_field` are taken out for that endpoint, also with `body_field: ""`. Routing still uses what the client sent.
- **Check your clients first.** Some backends give a `priority` field another meaning, for example lower is more important. A value from 0 to 9 would be read as a rank. Set `body_field: ""` to use headers only.
- **Ranks are not authenticated.** Without `clients` anybody can claim any rank. With them each has a [`max_rank`](../configuration/clients.md#capping-priority), 5 unless set.

The rank used is returned in `X-Olla-Rank` and logged as `rank` and `rank_band`.

### Round Robin

Distributes requests evenly across all healthy endpoints in sequence.

**How it works:**

1. Maintains internal counter
2. Selects next endpoint in rotation
3. Skips unhealthy endpoints
4. Wraps around at end of list

**Best for:**

- Homogeneous server deployments
- Equal capacity endpoints
- Development and testing
- Simple load distribution

**Configuration:**
```yaml
proxy:
  load_balancer: "round-robin"

discovery:
  static:
    endpoints:
      - url: "http://server1:11434"
        name: "ollama-1"
        type: "ollama"
        
      - url: "http://server2:11434"
        name: "ollama-2"
        type: "ollama"
        
      - url: "http://server3:11434"
        name: "ollama-3"
        type: "ollama"
```

### Least Connections

Routes to the endpoint with the fewest active connections.

**How it works:**

1. Tracks active connections per endpoint
2. Selects endpoint with minimum connections
3. Updates count on connection start/end
4. Ideal for long-running requests

**Best for:**

- Variable request durations
- Streaming responses
- Mixed model sizes
- Preventing endpoint overload

**Configuration:**
```yaml
proxy:
  load_balancer: "least-connections"

discovery:
  static:
    endpoints:
      - url: "http://fast-server:8000"
        name: "vllm-fast"
        type: "vllm"
        
      - url: "http://slow-server:8000"
        name: "vllm-slow"
        type: "vllm"
```

## Strategy Comparison

| Strategy | Distribution | Failover Speed | Best Use Case | Complexity |
|----------|-------------|----------------|---------------|------------|
| Priority | Weighted by tier | Fast | Production with primary/backup | Low |
| Round Robin | Equal | Moderate | Homogeneous servers | Low |
| Least Connections | Dynamic | Fast | Variable workloads | Medium |

## Health-Aware Routing

All strategies respect endpoint health status:

### Health States

| Status | Routable | Weight | Description |
|--------|----------|--------|-------------|
| Healthy | ✅ Yes | 1.0 | Fully operational |
| Busy | ✅ Yes | 0.3 | Responding but slow |
| Warming | ✅ Yes | 0.1 | Coming back online |
| Unhealthy | ❌ No | 0.0 | Failed health checks |
| Unknown | ❌ No | 0.0 | Not yet checked |
| Offline | ❌ No | 0.0 | Network/connection error |
| ConfigError | ❌ No | 0.0 | Credentials rejected (401/403) |
| RateLimited | ❌ No | 0.0 | Endpoint returned 429 |

### Circuit Breaker Integration

Olla includes built-in circuit breaker functionality to prevent cascading failures. The circuit breaker automatically manages endpoint health without requiring configuration.

**Circuit states:**

- **Closed** - Normal operation, requests pass through
- **Open** - Endpoint marked unhealthy after consecutive failures
- **Half-Open** - Testing recovery with limited requests

!!! note "Circuit Breaker Behaviour"
    The Olla proxy engine has a circuit breaker for each endpoint (threshold: 5 consecutive transport failures, timeout: 30s) that gates live request traffic. Sherpa has none, and health checks do not go through one. It is hardcoded and not configurable via YAML. It trips only on transport-level errors (connection refused, reset, timeout) and ignores backend HTTP responses, whatever their status.

## Advanced Configurations

### Multi-Tier Priority

Create sophisticated failover hierarchies:

```yaml
discovery:
  static:
    endpoints:
      # Tier 1: Local GPU servers
      - url: "http://localhost:11434"
        name: "local-gpu"
        priority: 100
        
      - url: "http://192.168.1.10:11434"
        name: "lan-gpu"
        priority: 95
        
      # Tier 2: Cloud GPU servers
      - url: "https://gpu1.cloud.example.com"
        name: "cloud-gpu-1"
        priority: 80
        
      - url: "https://gpu2.cloud.example.com"
        name: "cloud-gpu-2"
        priority: 80
        
      # Tier 3: CPU fallbacks
      - url: "http://cpu-server:11434"
        name: "cpu-fallback"
        priority: 50
```

### Model-Based Load Distribution

The load balancer works with model unification to distribute requests across endpoints that have the requested model available. When multiple endpoints have the same model, the configured load balancing strategy (priority, round-robin, or least-connections) determines which endpoint receives the request.

### Geographic Distribution

Use priority for region-based routing:

```yaml
endpoints:
  # US East - Primary
  - url: "https://us-east.example.com"
    name: "us-east-primary"
    priority: 100
    
  # US West - Secondary
  - url: "https://us-west.example.com"
    name: "us-west-secondary"
    priority: 90
    
  # EU - Tertiary
  - url: "https://eu.example.com"
    name: "eu-tertiary"
    priority: 70
```

## Monitoring Load Distribution

### Metrics Endpoints

Monitor load balancer effectiveness:

```bash
# Endpoint connection counts
curl http://localhost:40114/internal/status/endpoints

# Model routing statistics
curl http://localhost:40114/internal/stats/models

# Health status overview
curl http://localhost:40114/internal/health
```

### Response Headers

Track routing decisions via headers:

```http
X-Olla-Endpoint: gpu-server-1
X-Olla-Backend-Type: ollama
X-Olla-Request-ID: abc-123
X-Olla-Response-Time: 1.234s
```

### Logging

Enable debug logging for routing decisions:

```yaml
logging:
  level: debug
  
# Logs show:
# - Endpoint selection reasoning
# - Health state changes
# - Circuit breaker transitions
# - Connection tracking
```

## Performance Tuning

### Connection Pooling

The Olla proxy engine maintains per-endpoint connection pools with hardcoded defaults (max 100 idle connections, 50 connections per host, 25 idle connections per host, 90s idle timeout). These are not currently configurable via YAML.

### Timeout Configuration

Balance reliability and responsiveness:

```yaml
proxy:
  # Initial connection timeout
  connection_timeout: 10s
  
  # Request/response timeout
  response_timeout: 300s
  
  # Read timeout (response body)
  read_timeout: 10m
```

### Buffering Strategies

Choose appropriate proxy profile:

```yaml
proxy:
  profile: "auto"  # auto, streaming, or standard
  
  # Auto profile adapts based on:
  # - Response size
  # - Streaming detection
  # - Content type
```

## Troubleshooting

### Uneven Distribution

**Issue**: Requests not spreading evenly

**Diagnosis:**
```bash
# Check endpoint stats
curl http://localhost:40114/internal/status/endpoints | jq '.endpoints[] | {name, requests}'
```

**Solutions:**

- Verify all endpoints are healthy
- Check priority values aren't identical
- Review connection tracking for least-connections
- Ensure round-robin counter isn't stuck

### Slow Failover

**Issue**: Takes too long to stop using failed endpoints

**Solutions:**
```yaml
# Reduce per-endpoint check interval for faster detection
discovery:
  static:
    endpoints:
      - url: "http://backend:11434"
        check_interval: 5s   # Reduce for faster detection
        check_timeout: 2s    # Fail fast on timeouts
```

!!! note "Circuit breaker thresholds"
    The Olla proxy engine's per-endpoint circuit breaker trips after 5 consecutive failures and stays open for 30s. Neither is configurable via YAML. It only counts transport-level errors (HTTP 5xx responses do not count).

### Connection Exhaustion

**Issue**: "Too many connections" errors

**Solutions:**
```yaml
# Use least-connections to spread load
proxy:
  load_balancer: "least-connections"
```

The Olla proxy engine manages connection pool limits internally. Per-host limits are not currently configurable via YAML.

## Best Practices

### 1. Match Strategy to Deployment

- **Priority**: Production with clear server tiers
- **Round Robin**: Development or identical servers
- **Least Connections**: Mixed workloads or streaming

### 2. Configure Health Checks

Health check settings are per-endpoint, not global:

```yaml
discovery:
  static:
    endpoints:
      - url: "http://backend:11434"
        check_interval: 10s   # Balance between speed and load
        check_timeout: 5s     # Allow for model loading
```

There is no `unhealthy_threshold` config field. Set `offline_after` on an endpoint to keep it in use until so many health checks in a row have failed.

### 3. Set Appropriate Priorities

```yaml
# Clear gaps between tiers
priority: 100  # Primary
priority: 75   # Secondary (clear gap)
priority: 50   # Tertiary (clear gap)
priority: 25   # Last resort
```

### 4. Monitor and Adjust

Regularly review:

- Request distribution patterns
- Endpoint utilisation
- Response time percentiles
- Error rates by endpoint

### 5. Plan for Failure

Always have:

- At least one backup endpoint
- Clear priority tiers
- Monitoring and alerting

Circuit breaker settings are hardcoded and do not require operator configuration.

## Integration Examples

### Kubernetes Service

```yaml
apiVersion: v1
kind: Service
metadata:
  name: ollama-backends
spec:
  selector:
    app: ollama
  ports:
    - port: 11434
  type: ClusterIP
---
# Olla configuration
discovery:
  static:
    endpoints:
      - url: "http://ollama-backends:11434"
        name: "k8s-ollama"
        type: "ollama"
```

### Docker Swarm

```yaml
# docker-compose.yml
services:
  ollama:
    image: ollama/ollama
    deploy:
      replicas: 3
      
  olla:
    image: thushan/olla
    environment:
      OLLA_PROXY_LOAD_BALANCER: "round-robin"
```

## Next Steps

- [Health Checking](health-checking.md) - Configure health monitoring
- [Circuit Breaker](../development/circuit-breaker.md) - Prevent cascade failures
- [Model Unification](model-unification.md) - Unified model routing
- [Performance Tuning](../configuration/practices/performance.md) - Optimisation guide

## Further Reading

- TensorFoundry's [What we found when we benchmarked Olla](https://tensorfoundry.io/blog/olla-performance-benchmarks) measures 0.30ms proxy overhead and zero-drop failover across load balancing strategies.