---
title: Endpoint Authentication - Configure Auth for Backend Endpoints
description: Configure bearer, API key, and basic authentication for Olla backend endpoints. Includes env interpolation, file-based secrets, Docker/Kubernetes examples, and recipes for vLLM, llama.cpp, and LiteLLM.
keywords: olla auth, endpoint authentication, bearer token, api key, basic auth, vllm auth, llamacpp auth, litellm auth
---

# Endpoint Authentication

!!! warning "The container image here is Olla's"
    Examples on this page that run `ghcr.io/thushan/olla:latest` (or `thushan/olla`) get the original Olla, without anything that Cholla adds. For Cholla, [build an image](../getting-started/installation.md#installation-methods) and use its tag.

Olla can attach outbound authentication headers to requests forwarded to a backend endpoint. This is
for authenticating **Olla to the backend**. To make clients authenticate to Olla, see [Clients and Keychains](clients.md).

!!! warning "Credentials in URLs are rejected at startup"
    `url`, `health_check_url` and `model_url` must not contain an `@` (or its escaped form
    `%40`), so `http://user:pass@host:8080` fails config load and `--validate-config`. Move
    credentials into an `auth:` block (see below). Without this check the credentials would
    reach the startup log and table; the status handlers only strip userinfo that parses as such.

    The error names the endpoint and field but never echoes the configured value.

    See [Release Notes: endpoint URLs are validated strictly](../about/release-notes.md#breaking-endpoint-urls-are-validated-strictly)
    for the rules, and [the v0.0.29 entry](../about/release-notes.md#breaking-userinfo-urls-now-fail-startup) for the original rationale.

## When to Use It

Most local inference servers (Ollama, llama.cpp without `--api-key`) run without authentication.
You need `auth:` when:

- A backend is started with an API key flag (e.g. `vllm --api-key`, `llama-server --api-key`)
- A backend sits behind a reverse proxy that requires credentials
- A LiteLLM gateway has a master key configured

## Supported Types

### `bearer`

Sends `Authorization: Bearer <token>`.

```yaml
discovery:
  static:
    endpoints:
      - url: "http://gpu-server:8000"
        name: "vllm-gpu"
        type: "vllm"
        auth:
          type: bearer
          token: "sk-my-secret-token"
```

### `api_key`

Sends a custom header (default `X-Api-Key`). Use `header:` to override. The raw credential
value is written to the header with no scheme prefix -- use `bearer` if the backend expects
`Authorization: Bearer <token>`.

```yaml
      - url: "http://analytics-llm:9000"
        name: "analytics-gw"
        type: "openai-compatible"
        auth:
          type: api_key
          key: "${ANALYTICS_API_KEY}"
          header: "X-Api-Key"   # optional, this is the default
```

### `basic`

Sends `Authorization: Basic <base64(user:pass)>`. This is the replacement for the
`http://user:pass@host` userinfo form, which is rejected at startup (see the warning
above).

```yaml
      - url: "http://internal-llm:8080"
        name: "llamacpp-basic"
        type: "llamacpp"
        auth:
          type: basic
          username: "admin"
          password: "s3cr3t"
```

For secrets kept out of config, use the `username_file` / `password_file` variants (see
[File-Based Secrets](#file-based-secrets-_file-suffix)):

```yaml
      - url: "http://internal-llm:8080"
        name: "llamacpp-basic"
        type: "llamacpp"
        auth:
          type: basic
          username_file: "/run/secrets/llamacpp_user"
          password_file: "/run/secrets/llamacpp_pass"
```

## Environment Variable Interpolation

Hardcoding credentials in config files is an antipattern. Use `${VAR}` placeholders instead:

```yaml
auth:
  type: bearer
  token: "${VLLM_API_KEY}"
```

Olla expands these at startup using `ExpandStrict`. **If the variable is unset and has no default,
the process exits with a clear error**. This prevents silent misconfiguration.

### Default Values

Use `${VAR:-default}` for optional credentials or fallback values:

```yaml
auth:
  type: api_key
  key: "${CUSTOM_API_KEY:-changeme}"
```

!!! warning "Defaults in production"
    `:-default` is useful for development. In production, prefer requiring the variable explicitly
    so a missing secret surfaces as a startup failure rather than silently using a fallback.

## File-Based Secrets (`_file` suffix)

Each credential field has a `_file` sibling that reads the value from a file path. This is the
standard pattern for Docker Secrets and Kubernetes mounted secrets, where a volume provides a
file containing a single secret value.

```yaml
auth:
  type: bearer
  token_file: "/run/secrets/vllm_api_key"
```

The file contents are trimmed of leading/trailing whitespace. Setting both the inline field and
the `_file` field is a fatal startup error.

### Available `_file` Fields

| Auth type | Inline field | File field |
|-----------|-------------|------------|
| `bearer` | `token` | `token_file` |
| `api_key` | `key` | `key_file` |
| `basic` | `username` | `username_file` |
| `basic` | `password` | `password_file` |

### Docker Compose Example

```yaml
# docker-compose.yml
services:
  olla:
    image: ghcr.io/thushan/olla:latest
    secrets:
      - vllm_api_key
    volumes:
      - ./config.local.yaml:/app/config/config.local.yaml

secrets:
  vllm_api_key:
    file: ./secrets/vllm_api_key.txt
```

```yaml
# config.local.yaml
discovery:
  static:
    endpoints:
      - url: "http://vllm:8000"
        name: "vllm"
        type: "vllm"
        auth:
          type: bearer
          token_file: "/run/secrets/vllm_api_key"
```

### Kubernetes Secret Example

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: olla-backend-creds
stringData:
  vllm-token: "sk-my-token"
---
# In your Deployment, mount as a volume or env var:
env:
  - name: VLLM_API_KEY
    valueFrom:
      secretKeyRef:
        name: olla-backend-creds
        key: vllm-token
```

Then reference it from config:

```yaml
auth:
  type: bearer
  token: "${VLLM_API_KEY}"
```

## Client Keys

By default Olla removes the key a client sends and uses its own, so a backend sees every client as Olla. If your backends issue a key per client, for example to set limits per key, forward them instead. To give Olla its own keys, and choose what each user may reach, use [Clients and Keychains](clients.md); this option then has no effect.

```yaml
        auth:
          type: bearer
          token_file: /run/secrets/olla-key   # Olla's own key: health checks and model discovery
          forward_client_key: true            # clients' requests carry the client's key
```

- The key is read from `Authorization: Bearer` or, failing that, `X-Api-Key`, and sent in the header this endpoint's `type` uses. Clients of the Anthropic API therefore work with backends that expect a bearer token.
- **A client that sends no key gets none.** The backend rejects it; Olla never lends its own.
- **Every backend that can serve a client must accept that client's key.** Olla does not check keys, and passes a 401 on rather than trying another endpoint. A key missing from one backend shows up as errors only when traffic spills over to it.
- **Set it on every endpoint, or accept the gap.** Requests routed to an endpoint without it use Olla's key, whoever sent them.
- **Olla's own pages are not covered.** Model lists, `/internal/*` and `/version` are answered without a key, so limit who can reach Olla.
- Keys cross the network in clear text unless you put TLS in front of Olla and use `https` backends.

## The `headers:` Escape Hatch

For backends that need authentication headers that don't fit bearer/api_key/basic, use the
`headers:` map directly. Headers set here are copied verbatim on every forwarded request.

```yaml
      - url: "http://custom-llm:9000"
        name: "custom"
        type: "openai-compatible"
        headers:
          X-Custom-Auth: "token abc123"
          X-Tenant-ID: "acme"
```

`headers:` and `auth:` can coexist. The `auth:` block sets the `Authorization` (or configured)
header; `headers:` sets everything else.

## Order of Precedence

When a forwarded request is assembled, headers are applied in this order:

1. **Client request headers** are stripped of hop-by-hop headers
2. **`headers:` map** values are set verbatim
3. **`auth:`** sets the credential header (overrides any `headers:` entry for the same name), with the client's key when `forward_client_key` is on, or the one from its [keychain](clients.md)

The `auth:` block intentionally wins over `headers:` for the credential header. This prevents
an operator from accidentally overriding a resolved secret with a static `headers:` entry.

## Request and Response Headers

The precedence rules above apply to the **request** path (Olla to the backend). The **response**
path (backend to your client) is handled separately, and the two do not interact.

Client request headers pass through to the backend untouched, apart from hop-by-hop headers and
the inbound `Authorization` / `Cookie` strip that protects against client credentials leaking
upstream (see [Client Keys](#client-keys) to forward them). Configuring `auth:` or `headers:` on an endpoint does not strip or rewrite anything a
client sends.

On the response path, Olla strips a small set of headers the backend returns before forwarding
to the client:

- A static list: `Authorization`, `Proxy-Authorization`, `Set-Cookie`, `X-Api-Key`, `X-Auth-Token`
- Any header name configured in that endpoint's `auth:` or `headers:` block

The second rule guards against reflection. If you inject `X-Custom-Auth: <secret>` toward a
backend and that backend echoes the header back in its response, Olla removes it so the injected
credential cannot leak back out. The strip is keyed on the header *name* you configured, not on
anything the client sends, so custom client headers keep working as before.

## Proxies and Redirects

Credentials from `auth:` and `headers:` are sent on health checks, model discovery and
proxied requests. For all three, Olla connects to the backend directly and ignores the
`HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` environment variables, so a proxy on the Olla host
never sees your tokens. Make each backend reachable from the Olla host.

Health checks and model discovery follow a redirect only when it stays on the same host and
port (a same-host `http` to `https` upgrade is fine). A redirect to anywhere else is treated
as a failed check or discovery, so the credential headers are never replayed at a host you
did not configure.

## Fatal Startup Behaviour

Auth validation runs before the HTTP server starts. The process exits immediately on:

- Unknown `auth.type` (must be `bearer`, `api_key`, or `basic`)
- Both inline field and `_file` sibling set simultaneously
- Neither inline nor `_file` set for a required field
- `${VAR}` placeholder where `VAR` is unset and no `:-default` is provided
- File in `_file` field that does not exist or cannot be read

This fail-fast behaviour is intentional: a proxy that silently starts without credentials and
forwards unauthenticated requests to a protected backend is harder to debug than a startup error.

## Recipes

### vLLM with `--api-key`

Start vLLM:

```bash
vllm serve meta-llama/Llama-3.1-8B-Instruct --api-key sk-my-key
```

Olla config:

```yaml
      - url: "http://vllm-host:8000"
        name: "vllm-gpu"
        type: "vllm"
        auth:
          type: bearer
          token: "${VLLM_API_KEY}"
```

### llama.cpp with `--api-key`

Start llama-server:

```bash
llama-server -m model.gguf --api-key sk-my-key
```

Olla config:

```yaml
      - url: "http://llamacpp-host:8080"
        name: "llamacpp"
        type: "llamacpp"
        auth:
          type: bearer
          token: "${LLAMACPP_API_KEY}"
```

### LiteLLM with Master Key

Start LiteLLM proxy:

```bash
litellm --config litellm_config.yaml --master_key sk-master
```

Olla config:

```yaml
      - url: "http://litellm:4000"
        name: "litellm-gw"
        type: "litellm"
        auth:
          type: bearer
          token: "${LITELLM_MASTER_KEY}"
```

!!! note "LiteLLM API key format"
    LiteLLM accepts the master key as a standard `Authorization: Bearer` header or as `x-goog-api-key`
    depending on the version and configuration. Use `api_key` auth with `header: x-goog-api-key` if
    bearer does not work for your deployment.

## See Also

- [Configuration Reference](reference.md): complete `auth:` field list
- [Security Best Practices](practices/security.md): production hardening
- [Experimental Remote Backends](endpoint-auth-remote.md): cloud API recipes
