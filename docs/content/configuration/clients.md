---
title: Clients and Keychains - Give Each Olla User Their Own Key
description: Require a key to use Olla, choose which endpoints each user may reach and with which key, and cap their priority and request rate.
keywords: olla clients, api keys, keychain, multi user, client authentication, max_rank, requests_per_minute
---

# Clients and Keychains

By default anyone who can reach Olla can use every backend. List `clients` and each request must carry a client's key instead. Each client has a keychain: the endpoints it may use, and the key Olla presents at each one for it.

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
| `key` or `key_file` | The client's Olla key, at least 16 characters. `openssl rand -hex 32` makes a good one |
| `keychain` | Endpoint name to credential. **An endpoint that is not listed is never used for this client** |
| `keychain.<endpoint>.key` or `key_file` | Key sent to that endpoint |
| `keychain.<endpoint>.shared` | `true` sends the endpoint's own `auth` credential |
| `max_rank` | Highest [request priority](../concepts/load-balancing.md#route-by-request-rank) the client can claim, 0 to 9. Default: no cap |
| `requests_per_minute` | Limit on inference requests. Default: no limit |

`${VAR}` and `_file` work as in [endpoint auth](endpoint-auth.md#environment-variable-interpolation). Keys are read at startup, so restart Olla after changing one.

Olla refuses to start, and `--validate-config` fails, when a key is missing, short or used twice, or a keychain entry is unclear or names an unknown endpoint. With clients configured, every endpoint needs a unique `name`. The message names the client and endpoint, never the key.

!!! warning "Check for unknown keys"
    A misspelt top-level `clients:` is only reported as an unknown key, and leaves Olla open. Run `--validate-config` and confirm that a request without a key gets a `401`.

## What Each Client Gets

- **Routing:** only endpoints in the keychain are considered, including for retries, overflow, aliases and requests without a model. If none can serve the request the client gets a `404` or `503`.
- **Model lists and status:** only models and endpoints in the keychain. Totals that are not per endpoint, such as request counts, cover all clients.
- **Sticky sessions:** pins are separate, even when two clients send the same session ID.
- **Host credentials:** a keychain key goes in the header the endpoint's `auth` type uses, or `Authorization: Bearer` when it has no `auth`. Olla removes the client's own Olla key. The endpoint's `auth` is still used for health checks and model discovery.
- **Logs:** request lines carry `client`.

A key cannot be used on an endpoint with `basic` auth, because it has nowhere to go; use `shared: true`. `forward_client_key` has no effect once clients are configured, because the key a client sends is then an Olla key. An endpoint that sets it cannot be `shared`.

## Capping Priority

`max_rank` lowers higher claims, both for Olla's own [rank routing](../concepts/load-balancing.md#route-by-request-rank) and in what it forwards, so a backend that reads the same header or field is capped too. It uses the `headers` and `body_field` set under `proxy.rank_routing`, even when rank routing is off.

- Only a claim above the cap is rewritten, in the form it was sent: a digit stays a digit, a word stays a word. The rest of the body is untouched.
- A request that claims nothing would get the backend's default priority. If `default_rank` is above the cap, Olla adds the configured headers with the matching word (`low`, `normal` or `high`).
- `low` counts as rank 2, so a cap of 0 or 1 still forwards a claim of `low` in word form.
- Olla does not look inside a compressed or non-JSON body. A priority field there reaches the backend unchanged, though Olla still routes within the cap.

## Which Routes Need a Key

| Route | Without a key |
|-------|---------------|
| `/internal/health` | Open |
| `/internal/ui/` | The [dashboard's access policy](dashboard.md#security-model), as before |
| Other `/internal/` routes and `/version`, read only | Allowed from where the dashboard may be opened, so that it keeps working. Otherwise `401` |
| Everything else, including model lists | `401` |

Reading status without a key requires all of these: the dashboard is enabled, the connection's source address is in `allowed_cidrs`, the `Host` is accepted, and the request has no `X-Forwarded-*`, `X-Real-IP`, `Via`, `Forwarded` or `Origin` header. Such a reader sees every endpoint. To always require a key, set `dashboard.enabled: false`.

!!! danger "Block `/internal/` at a reverse proxy on the same host"
    Behind one, every visitor appears to come from `127.0.0.1`. Olla refuses requests with forwarding headers, but some proxies send none by default. Plain nginx `proxy_pass` also replaces `Host` with the upstream address, so public visitors would pass every check. Only expose `/olla/`:

    ```nginx
    location /olla/ {
        proxy_pass http://127.0.0.1:40114;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;
    }
    location / { return 404; }
    ```

    Use TLS there: keys are sent in clear text otherwise.

## Errors

| Status | Cause |
|--------|-------|
| `401` | No key, or an unknown one. The body follows the API that was called |
| `404`, `503` | No endpoint in the keychain can serve the request |
| `429` | Over `requests_per_minute`; `Retry-After` says how many seconds to wait. Model lists and other `GET` requests are not counted |
| `401` from a backend | The backend rejected the keychain key. Olla passes it on |

Refused keys are logged with the address they came from, and [sampled](practices/security.md#rejection-log-sampling) so that a flood cannot fill the log. The [server-wide rate limits](practices/rate-limits.md) apply after the key check, so they do not slow down guessing. Long random keys do.

## See Also

- [Endpoint Authentication](endpoint-auth.md): Olla's own credentials for each backend
- [Admin Dashboard](dashboard.md#security-model)
- [Security Best Practices](practices/security.md)
