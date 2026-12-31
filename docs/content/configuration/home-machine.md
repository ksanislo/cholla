---
title: Replacing llama-swap on a Home Machine
description: Put Olla in front of the models that serve a house's small programs, keep their old addresses and model names, and send the work elsewhere while the cards are needed.
keywords: llama-swap replacement, home assistant llm, llama-server, saguaro, olla peer, hold, drain, trusted networks
---

# Replacing llama-swap on a Home Machine

A machine at home often answers small programs all day: a voice assistant, cameras, automation. They have an address and a model name built in and send no key. With Olla in llama-swap's place

- the programs change nothing
- every request can go to another machine while the cards at home are being used for something else

This example has two backends on one machine, a Saguaro with a larger model and a `llama-server` with a small one, and another Olla as a [peer](../concepts/peers.md).

## Configuration

```yaml
# olla.yaml
server:
  host: "0.0.0.0"
  port: 8080                      # llama-swap's old port
  root_routes: true               # /v1/... and /health without a prefix
  require_clients: true

model_ranking_file: "ranking.yaml"

proxy:
  engine: "olla"
  load_balancer: "priority"
  sticky_sessions:
    enabled: true
    key_sources: ["conversation"]
  queue:
    enabled: true
    max_wait: 60s

discovery:
  type: "static"
  static:
    endpoints:
      - name: card-a
        url: "http://127.0.0.1:9001"
        type: "saguaro"           # reports its model, places and context
        priority: 100
        hold_files: ["/run/olla/cards.hold"]

      - name: card-b
        url: "http://127.0.0.1:9002"
        type: "llamacpp"
        slots_url: "/slots"       # its places, and who else uses it
        priority: 90
        max_active: 2
        hold_files: ["/run/olla/cards.hold"]

      - name: friend
        url: "https://llm.friend.example"
        peer: true
        priority: 50
        auth: {type: bearer, token_file: /etc/olla/friend.key}

clients:
  - name: house                   # no key needed at home
    trusted_networks: ["192.0.2.0/24"]
    accept_wrong_key: true        # some programs send a dummy one
    any_model: house              # whatever model they ask for
    max_rank: 5                   # without a keychain it may use every host, friend too

  - name: tester
    key_file: /etc/olla/tester.key
    hosts: all                    # with exceptions
    keychain:
      friend: {excluded: true}    # only the cards here
```

```yaml
# ranking.yaml, read again when it changes
ranking:
  - medium-chat                   # on card-a
  - small-chat                    # on card-b

tasks:
  house:
    at_least: small-chat
    aliases:                      # names that other clients may use too
      - "some-model:7b-instruct-q4_0"
      - "org/other-model.v2"
    prefer_hosts: [card-b]
    force:
      chat_template_kwargs: {enable_thinking: false}
```

Replace `192.0.2.0/24` with your own network, and read [what the trust in it means](clients.md#a-client-without-a-key) first. Check with `olla --validate-config`.

`any_model` lets every program at home keep its model name, whatever it is, and is [for this client only](clients.md#any-model). To give some programs another task, list their names there under `aliases`, for example `"some-model:*"`. After a while, `/internal/status/endpoints` shows under `model_ranking.wildcard_names` what they ask for.

The backends should listen on `127.0.0.1` only, so that nothing goes around Olla. Unlike llama-swap, Olla starts no programs: run each backend as a service of its own. `llama-server` lists its slots by default; `--no-slots` turns that off.

## Paths Without a Prefix

`server.root_routes` adds `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/models`, `/v1/messages` with `/v1/messages/count_tokens`, and `/health`. They are the same as `/olla/proxy/v1/...` and `/olla/anthropic/v1/...`, with the same keys and limits. Only `/health` is open to everybody. Other paths of llama-swap, such as `/running`, `/unload`, `/upstream/` and `/v1/audio/`, do not exist.

## Diverting the Work

```bash
echo "testing" > /run/olla/cards.hold      # from now on everything goes to the friend's
rm /run/olla/cards.hold                    # and back again
```

Within half a second nothing new reaches either card. Chats move along, and nobody queues while the peer has room. The peer gets the task's fields with each request. It needs a model of the ranking, under the same name.

Before stopping a backend, wait until its last answers are finished:

```bash
echo "testing" > /run/olla/cards.hold
sleep 5
until curl -sf -H "Authorization: Bearer $(cat /etc/olla/tester.key)" \
    http://127.0.0.1:8080/olla/places |
  jq -e '[.hosts[] | select(.name | startswith("card-")) | .drained] | length > 0 and all' >/dev/null
do sleep 2; done
```

`drained` counts requests that did not come through Olla as well. It stays `false` when Olla cannot see those, for example once the backend has stopped, so set a time limit in scripts. A [viewer key](dashboard.md#behind-a-reverse-proxy-that-does-the-login) works too. The [same call](../api-reference/places.md) tells programs that run several agents how many there is room for.

## See Also

- [Model Ranking and Tasks](../concepts/model-ranking.md)
- [Clients and Keychains](clients.md)
- [Holding an endpoint](../concepts/load-balancing.md)
