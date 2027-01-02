---
title: Clients and Keychains - Give Each Olla User Their Own Key
description: Require a key to use Olla, choose which endpoints each user may reach and with which key, and cap their priority and request rate.
keywords: olla clients, api keys, keychain, multi user, client authentication, max_rank, requests_per_minute
---

# Clients and Keychains

By default anyone who can reach Olla can use every backend. List `clients` and each request must carry a client's key instead. A name and a key are enough, and such a client may use [every endpoint](#all-hosts):

```yaml
clients:
  - name: alice
    key_hash: "sha256:..."                   # from: olla --new-key
```

A client that is not to use everything, or has keys of its own at the hosts, gets a keychain instead: the endpoints it may use, and the key Olla presents at each one for it.

```yaml
clients:
  - name: alice
    key_file: /etc/olla/clients/alice.key    # what Alice sends to Olla
    keychain:
      big-server:
        key_file: /etc/olla/keys/alice-big-server.key   # what big-server sees
      workstation:
        shared: true                         # workstation sees Olla's own credential

  - name: batch-jobs
    key: "${BATCH_KEY}"
    keychain:
      big-server: {key: "${BATCH_BIG_SERVER_KEY}"}
    max_rank: 3
    requests_per_minute: 60
```

Clients send their key as `Authorization: Bearer <key>` or `X-Api-Key: <key>`, so OpenAI and Anthropic SDKs work by setting their API key.

## Settings

| Field | Description |
|-------|-------------|
| `name` | Shown in logs. Unique, without spaces |
| `key`, `key_file` or `key_hash` | The client's Olla key, at least 16 characters, or [its hash](#key-hash). `olla --new-key` makes one |
| `trusted_networks` | Instead of a key: [networks whose requests need none](#a-client-without-a-key) |
| `accept_wrong_key` | `true` lets a request from there in although its key is unknown. Default: `false` |
| `hosts` | `all` lets the client use [every endpoint](#all-hosts), also those added later, beside a keychain that has only exceptions. Not needed without a keychain |
| `keychain` | Endpoint name to credential. **An endpoint that is not listed is never used for this client**, unless it has `hosts: all`. No keychain at all means every endpoint, and `keychain: {}` none |
| `keychain.<endpoint>.key` or `key_file` | Key sent to that endpoint |
| `keychain.<endpoint>.shared` | `true` sends the endpoint's own `auth` credential |
| `keychain.<endpoint>.excluded` | `true` leaves this endpoint out of `hosts: all` |
| `max_rank` | Highest [rank](../concepts/ranks.md) the client can claim, 0 to 9. Default: 5, or `default_rank` if that is higher |
| `max_concurrent` | How many requests the client may [run at once](../concepts/queueing.md#limits-per-client). Default: no limit |
| `keychain.<endpoint>.max_concurrent` | The same on one endpoint |
| `leave_free` | How many places [`/olla/places`](../api-reference/places.md) advises the client to leave to others. It limits nothing. Default: 0 |
| `requests_per_minute` | Limit on inference requests. Default: no limit |
| `or_better` | `false` gives the client exactly the [ranked](../concepts/model-ranking.md#names) model that it names, or lets it wait. Default: a better one may answer while that cannot be had |
| `any_model` | The task that answers [unknown and missing model names](#any-model). Default: they get a `404` |
| `swap_protect` | Replaces [`proxy.model_affinity.swap_protect`](../concepts/load-balancing.md#avoid-swapping-models-that-are-in-use) for this client's chats, for example longer for agents that pause between turns |
| `limit_group` | The name under [`limit_groups`](#limit-groups) whose limits this client shares with the others of that name. Default: it stands alone |
| `show_hosts` | What a linked gateway that uses this key [sees of the hosts that this client may use](../concepts/peers.md#hosts): `true` for all of them, with their models, hardware and errors, and to ask for one of them by name; `"limited"` for its own share of each and the models it may use; `false` for none. Needs a key. Default: all of them |
| `allow_all_paths` | `true` lifts the [restriction on paths](#what-a-client-can-call). Default: `false` |

`${VAR}` and `_file` work as in [endpoint auth](endpoint-auth.md#environment-variable-interpolation). Changes count [without a restart](#changes).

Olla refuses to start, and `--validate-config` fails, when a key is missing, short or used twice, a keychain entry is unclear or names an unknown endpoint, or `max_rank` is set with no header or body field to apply it to. It also refuses a client key for an endpoint whose `headers` already send another credential, such as `X-Api-Key`, because both would arrive. With clients configured, every endpoint needs a unique `name`. The message names the client and endpoint, never the key.

!!! warning "Make sure Olla never starts open"
    Without `clients` Olla needs no key. Set `server.require_clients: true` and it will not start without them. An unknown key anywhere under `clients`, or a top-level one that is nearly `clients`, is also an error rather than the usual warning.

## All Hosts {#all-hosts}

A client without a `keychain` may use every endpoint, [linked gateways](../concepts/peers.md) included, each with the endpoint's own `auth`. An endpoint that you add later is there for the client at once, and a removed one is gone. A new client or host then needs no change anywhere else.

For exceptions, write `hosts: all` and a keychain that has only those:

```yaml
clients:
  - name: agents
    key_hash: "sha256:..."
    hosts: all
    keychain:
      big-server: {max_concurrent: 4}                      # a limit, otherwise like the others
      workstation: {key_file: /etc/olla/keys/agents.key}   # a key of its own there
      old-box: {excluded: true}                            # never this one
```

- An entry for an endpoint that does not exist is an error here too, so a misspelt exclusion cannot open a host. Remove it in the same change as the endpoint.
- An endpoint with `forward_client_key` has no `auth` for this. Olla refuses the config until the client has a key for it or excludes it.
- At a linked gateway all such clients share this Olla's account there, with its limits. For an account of its own, give the client a key in its keychain.
- **The client for a linked gateway may have it too.** Nothing that came through an Olla goes on to another one, and its report and places have only your own hosts, so there is no way round in a circle. But whoever uses that key directly, without the other gateway, reaches your other links, on your account there. If somebody else runs that gateway, exclude your links for its client.
- It works with `trusted_networks`. Everybody on them then reaches each new host without a key, so think of that when you add one.
- A client with a keychain and no `hosts` gets exactly what is listed, and with `keychain: {}` nothing. A `keychain:` line without a value is an error, because it could mean either.
- `keychain`, `hosts` and `excluded` anywhere but under a client are an error, since a client that has lost its keychain to a wrong indentation could use everything. Shared parts can be in a top-level key that begins with `x-`.
- The log names each client that may use all endpoints, at the start and when a change makes it so, with a warning if it needs no key. `--validate-config` lists them too.

## Limits a Side Shares {#limit-groups}

Several keys of one side, such as one per agent, each get their own `max_concurrent` unless you say otherwise, and the side then has as many as it has keys times that. `limit_group` puts them under one limit instead:

```yaml
limit_groups:
  agents:
    max_concurrent: 8          # over all of them, on every endpoint
    hosts:
      big-server: 4            # and on this one

clients:
  - {name: alice, key_hash: "sha256:...", limit_group: agents}
  - {name: bob, key_hash: "sha256:...", limit_group: agents}
  - {name: voice, key_hash: "sha256:..."}       # stands alone, as before
```

The limit counts the requests of the whole group, those waiting at a [linked gateway](../concepts/peers.md) included, and is released once per request like every other. **A client's own `max_concurrent` still counts** beside it, and so does [`leave_free`](#settings). A client that names a group that is not there, or a host that is not an endpoint, is refused at the start and by `--validate-config`. A group that no client is in is not: it limits nobody until a client joins it. A change of a group counts [without a restart](#changes), like a change of the clients in it.

## Keys as Hashes {#key-hash}

With `key_hash` the config holds nothing that opens Olla to somebody who reads it:

```bash
$ olla --new-key
key:      cholla_...
key_hash: sha256:...
```

In the folder of a release archive the command is `./olla --new-key`. Give the key to the client and put `key_hash` in its entry instead of `key` or `key_file`. Olla shows the key this once and keeps it nowhere. For a key of your own, `printf %s "$KEY" | sha256sum` gives the digits after `sha256:`. Use only long random keys: a short one can be guessed from its hash, and Olla cannot see its length. Keys in a `keychain` cannot be hashes, because Olla has to send them.

## Changes Without a Restart {#changes}

Olla looks at its config file every two seconds, and at every file that it reads keys and tokens from. What changes under `clients`, `discovery.static.endpoints`, `model_aliases` and `dashboard.links` counts a few seconds later, or at once after a `SIGHUP`:

- **Clients:** a new key works, and one that was removed or changed gets a `401`. Waiting requests of a removed client get one too. Answers that are running go on to their end. A client that keeps its name keeps its counts and limits, whatever its key is now.
- **Endpoints:** a new one is checked, asked for its models and used. A removed one gets no new requests and finishes those it has, and its chats move to other hosts. A request in line at a removed [linked gateway](../concepts/peers.md) waits there to the end, up to 20 seconds, and is not asked back. A changed one keeps its health, its loaded models and its chats. With another `url`, `type` or `name` it counts as a new one. Until a new one has said which models it has, a request for one that may be there gets a `503` with `Retry-After`. `endpoints: []` is fine.
- **Aliases and links:** requests that are running or waiting keep the aliases they came in with. An open dashboard shows new links within a minute.
- **Everything else needs a restart**, such as the address, the engine or the queue. The log and the dashboard name such changes, and the rest of the file counts all the same. Environment variables are those of the start.

The file is checked as at the start. **If anything is wrong in it, nothing changes**, and the log and the dashboard say what it is. Olla waits until the files have been the same for two looks, but a pause in the middle of writing may be longer. So write to another file and rename it, as most editors do. A client that you remove together with its endpoint has to go in the same change.

A broken [model ranking file](../concepts/model-ranking.md) does not hold up a change here, so a key can always be withdrawn. The last good ranking stays in force, and its error is shown as usual.

Olla does not take a change that removes the last client, since everybody could use it without a key then. That needs a restart.

## A Client Without a Key

Some programs cannot send a key, or insist on a made-up one. List the networks they are on:

```yaml
clients:
  - name: house
    trusted_networks: ["192.0.2.0/24"]
    accept_wrong_key: true          # for programs that send a dummy key
    keychain:
      card-a: {shared: true}
    max_rank: 5
    requests_per_minute: 120
```

Everybody on these networks is this one client, with its keychain and limits. A valid key always wins, so others there keep their own accounts.

- **Only the address of the connection counts**, never a header. A request that says it came through a proxy (`X-Forwarded-*`, `X-Real-IP`, `Forwarded`, `Via` and similar) needs a key, and so does one from a web page (`Origin`).
- **Only private ranges are accepted**, the smaller the better. `0.0.0.0/0`, `::/0`, public ranges and the same network at two clients are errors, as are a key, `show_hosts` or `allow_all_paths` in the same entry.
- **The smallest network counts.** One client can have a network and another a single address in it, such as `192.0.2.7/32`. Only that client counts there, also where it may do less than the one with the wider network.
- **Inference and model lists are open, and the [dashboard](dashboard.md#networks)** with its data and the hosts' own pages, unless the config has `allowed_cidrs` of its own. `/olla/fleet` is not.
- An unknown key gets a `401` unless `accept_wrong_key` is set. Then the first one is logged.
- Olla warns at startup and names the networks.

!!! danger "Whatever forwards to Olla makes strangers look local"
    A reverse proxy, tunnel, port forward or container network on a trusted address hides where a request came from. Olla sees only the last hop, and plain nginx `proxy_pass` adds no header that gives it away. Docker can show the address of its own gateway for every visitor of a published port. List no address that such a thing connects from, `127.0.0.1` included, or make it set `X-Forwarded-For`.

## Any Model Name {#any-model}

Old programs often ask for models that are long gone. With `any_model` they all get one [task](../concepts/model-ranking.md):

```yaml
clients:
  - name: house
    any_model: default              # a task in the model_ranking_file
```

- It comes before the [`default_model`](reference.md#default-model), which does the same for everybody.
- It applies to names that no task, alias or host of this client knows, and to requests without a model. Known names, including [aliases with `*`](../concepts/model-ranking.md#aliases), keep their meaning. Other clients still get a `404` for a typing mistake, unless there is a default model.
- It covers chats and completions, in the OpenAI, Anthropic and Ollama APIs. An embedding or reranking request with an unknown name gets a `404`.
- A name that the client may not use counts as unknown.
- [The log and the status](../concepts/model-ranking.md#aliases) show which names were asked for.
- Without a task of that name Olla does not start, and a changed ranking file that lacks it is not used.

## What Each Client Gets

- **Routing:** only endpoints that the client may use are considered, including for retries, overflow, aliases and requests without a model. If none can serve the request the client gets a `404` or `503`.
- **Model lists and status:** only models on endpoints that it may use, these endpoints, and [aliases](../concepts/model-aliases.md) that the client could use. Totals that are not per endpoint, such as request counts, cover all clients.
- **Sticky sessions:** pins are separate, even when two clients send the same session ID.
- **Host credentials:** a keychain key goes in the header the endpoint's `auth` type uses, or `Authorization: Bearer` when it has no `auth`. Olla removes the client's own Olla key. The endpoint's `auth` is still used for health checks and model discovery.
- **Logs:** request lines carry `client`.

A key cannot be used on an endpoint with `basic` auth, because it has nowhere to go; use `shared: true`. `forward_client_key` has no effect once clients are configured, because the key a client sends is then an Olla key. An endpoint that sets it cannot be `shared`.

## What a Client Can Call

Backends serve more than inference with the same key: unloading models, reading logs, downloading or deleting models. A client may only use paths that run a model or say which models there are. Anything else gets a `403` and reaches no backend.

| API | Paths, after Olla's prefix |
|-----|-------|
| OpenAI | `POST /v1/` `chat/completions`, `completions`, `responses`, `embeddings`; `GET /v1/models`, `/v1/models/{id}`, `/v1/responses/{id}` |
| Anthropic | `POST /v1/messages`, `/v1/messages/count_tokens`, and both under `/anthropic` |
| Reranking, classification, tokenising | `POST` `rerank`, `score`, `classify`, `pooling`, `tokenize`, `detokenize` and similar, with or without `/v1` |
| Ollama | `POST /api/` `chat`, `generate`, `embed`, `embeddings`, `show`; `GET /api/` `tags`, `ps`, `version` |
| LM Studio, Lemonade | `POST /api/v0/` and `/api/v1/` inference; `GET` `models` there |
| Docker Model Runner | The OpenAI paths under `/engines/v1/` and `/engines/{engine}/v1/` |
| Others | `POST` `/completion`, `/infill`, `/generate`, `/embed`, `/predict` and similar; `GET /info`, `/version` |

Audio and image paths are not included. For a client that needs them, or an administrator, set `allow_all_paths: true`. It opens **every** path of the endpoints that the client may use.

An allowed request can still make a backend load a model or evict another, and with Ollama's `keep_alive: 0` unload the one it used.

## Capping Priority

`max_rank` lowers higher claims ([what the ranks mean](../concepts/ranks.md)), both for Olla's own [rank routing](../concepts/load-balancing.md#route-by-request-rank) and in what it forwards, so a backend that reads the same header or field is capped too. It works even when rank routing is off.

Without `max_rank` the cap is 5, which is normal work, or `default_rank` if that is higher. Higher ranks go [ahead of others](../concepts/ranks.md), so give them on purpose: `max_rank: 9` for a voice assistant, for example. A task's `rank` is held to the cap as well. Olla warns at startup if a task has a rank that no client may claim, and for each client whose `any_model`, or every task that it could name, has a higher rank than it may claim. `--validate-config` says both too.

- A claim above the cap is rewritten, in the form it was sent: a digit stays a digit, a word stays a word. So is any value Olla does not know, such as `10`, `"9.0"` or `urgent`, because a backend might. The field counts in any capitalisation. The rest of the body is untouched.
- A request that claims nothing would get the backend's default priority. If `default_rank` is above the cap, Olla adds the configured headers with the matching word (`low`, `normal` or `high`), or the body field when no headers are configured.
- **Every name counts.** Besides the configured ones, `X-Saguaro-Rank`, `X-Saguaro-Priority` and `X-Priority-Rank` are always held to the cap, and so are the body fields `rank` and `priority` while `body_field` is set or a Saguaro or a peer is configured. They are only lowered, never added. A value that is no rank, such as an object or another number, is replaced by the cap, even if your backend gives the field another meaning. A backend that reads yet another name needs it in `headers` or `body_field`.
- With a Saguaro or a [peer](../concepts/peers.md) among the endpoints, or with `rank_header` set, the cap is also sent as a number in that header, for a client without a `max_rank` of its own only if the request claims a rank. Words are held to the cap as well, because a host may know only those: `max_rank: 2` arrives as `low`. Some backends run `low` only while they are otherwise idle. Use a cap of 5 or more if clients must not wait behind everyone there.
- **An endpoint's own [`headers`](reference.md#custom-outbound-headers-headers) win over all of this**, even if they say more than the cap. If one of them is a rank, the endpoint is told no other, and that one also decides whether the request [goes ahead](../concepts/queueing.md#overtake) of running ones there.
- **A [Saguaro](../integrations/backend/saguaro.md#priority) only gets the capped rank**, as a number. Its other ways to name a priority are taken out of the request.
- `low` counts as rank 1, so a cap of 0 still forwards a claim of `low` in word form to other backends.
- While `body_field` is set, or a Saguaro or a peer is configured, a capped client's body must be a plain JSON object, whatever its `Content-Type`. Anything else gets a `400`, and a compressed body a `415`. Uploads are therefore not possible with a `max_rank` of its own, even with `allow_all_paths`. A client without one may send such bodies. Then only its headers are held to the cap. **A rank inside a compressed body, or one that is no valid JSON, reaches the host as it is.** Within Olla it does not count. So write `max_rank` for clients that you do not trust to keep to it.

## Which Routes Need a Key

| Route | Without a key |
|-------|---------------|
| `/internal/health`, and `/health` with [`root_routes`](home-machine.md) | Open |
| `/`, `/internal/ui/` | The [dashboard's access policy](dashboard.md#security-model), as before |
| Other `/internal/` routes and `/version`, read only | Allowed from where the dashboard may be opened, so that it keeps working. Otherwise `401` |
| Everything else, including model lists | `401`, except from [trusted networks](#a-client-without-a-key) |

Reading status without a key requires all of these: the dashboard is enabled, the connection's source address is in `allowed_cidrs`, the `Host` is accepted, and the request has no `Origin`, does not come from a page of another site (`Sec-Fetch-Site`; links to the dashboard itself may), and has no header of a proxy, even an empty one (`X-Forwarded-*`, `X-Real-IP`, `Forwarded`, `Via`, `CF-Connecting-IP`, `True-Client-IP` and similar). Such a reader sees every endpoint. A reverse proxy that logs visitors in can open the dashboard, and only that, with a [viewer key](dashboard.md#behind-a-reverse-proxy-that-does-the-login). To always require a key, set `dashboard.enabled: false`.

!!! danger "Block `/internal/` at a reverse proxy on the same host"
    Behind one, every visitor appears to come from `127.0.0.1`. Olla refuses requests with forwarding headers, but some proxies send none by default. Plain nginx `proxy_pass` also replaces `Host` with the upstream address, so public visitors would pass every check. Only expose `/olla/`:

    ```nginx
    location /olla/ {
        proxy_pass http://127.0.0.1:40114;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_buffering off;
    }
    location / { return 404; }
    ```

    Use TLS there: keys are sent in clear text otherwise.

    `$remote_addr` replaces what the visitor sent. The common `$proxy_add_x_forwarded_for` appends to it, and Olla would take the address a visitor made up. To see visitors' addresses in Olla's log and rate limits, instead of nginx's, set `server.rate_limits.trust_proxy_headers: true` and list only the proxy's own address in `trusted_proxy_cidrs`.

## Errors

| Status | Cause |
|--------|-------|
| `401` | No key, or an unknown one. The body follows the API that was called |
| `400`, `415` | The body cannot be checked against the client's `max_rank` |
| `403` | A path that clients may not use |
| `404` | No endpoint in the keychain has the model. The answer is the same whether others have it or nobody does |
| `500`, `502`, `503` | The request failed, or the hosts with the model are down. The text has a request ID to look up in the log; host names and addresses are only there |
| `429` | Over `requests_per_minute`, `max_concurrent` or the [queue](../concepts/queueing.md)'s limit per client; `Retry-After` says how many seconds to wait. Model lists and other `GET` requests are not counted |
| `401` from a backend | The backend rejected the keychain key. Olla passes it on |

Refused keys are logged with the address they came from, and [sampled](practices/security.md#rejection-log-sampling) so that a flood cannot fill the log. The [server-wide rate limits](practices/rate-limits.md) apply after the key check, so they do not slow down guessing. Long random keys do.

## See Also

- [Endpoint Authentication](endpoint-auth.md): Olla's own credentials for each backend
- [Admin Dashboard](dashboard.md#security-model)
- [Security Best Practices](practices/security.md)
