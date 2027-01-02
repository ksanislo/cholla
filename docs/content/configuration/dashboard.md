---
title: Admin Dashboard - Read-Only Operator Overview
description: The embedded read-only admin dashboard for Olla. Enable and disable it, widen access for LAN or Docker, and the security model you must understand before exposing it.
keywords: olla dashboard, admin ui, fleet overview, dashboard security, access_policy, allowed_cidrs, allowed_hosts, gate_internal_api
---

# Admin Dashboard

Olla ships with a read-only, single-page dashboard at `/`, embedded in the
binary and served on the same listener as the proxy. It answers "is my fleet healthy",
"which backend is slow" and "which models are loaded where" at a glance, without
`curl`-ing `/internal/status*` and reading JSON.

![Overview panel - aggregate fleet health, live request sparkline and per-endpoint summary](../assets/images/dashboard/overview-light.png#only-light)
![Overview panel - aggregate fleet health, live request sparkline and per-endpoint summary](../assets/images/dashboard/overview-dark.png#only-dark)

| | |
|---|---|
| **Read-only** | No config editing, no endpoint control. Nothing in it changes state. The [hosts' own pages](#machine-pages), which it links to, do. |
| **Polled** | Fetches the same `/internal/status*` JSON as the CLI on a 5-15s cycle, with `ETag`/`304` caching and gzip. No WebSocket, no push. |
| **Same listener** | Shares `server.host` and `server.port` with the proxy. No second port, no separate TLS posture. |
| **No login of its own** | Access control is network-layer only, or left to a reverse proxy that [logs visitors in](#behind-a-reverse-proxy-that-does-the-login). See [Security model](#security-model). |

Everywhere on the page, **endpoint**, **host**, **peer**, **task**, **model**, **client** and
**place** mean [what they say here](../concepts/overview.md#names).

## Getting there

With the shipped default config, start Olla and open:

```text
http://localhost:40114/
```

The page is also at `/internal/ui/`, where its files are. Everything else below `/` belongs to
the API. `localhost` is in the default `allowed_hosts`, and an IP-literal Host
such as `127.0.0.1` is always accepted, so both work out of the box. A hostname not
listed in `allowed_hosts` is rejected, even if it resolves to an allowed IP.

At `/`, whoever may not see the page gets the answer that an address without anything gives:
`404`, or `401` with [clients](clients.md). `/internal/ui/` [says what is missing](#the-two-checks).

## The panels

| Panel | What it shows | Backed by | Poll interval |
|-------|----------------|-----------|----------------|
| Overview | Fleet status, success rate, average latency, traffic, connections, requests, failures, security violations, uptime, engine/balancer in use, and a live requests-per-second sparkline | `GET /internal/status` | 5s |
| Overview (runtime cards) | Sticky sessions, translator and process stats; the sticky card hides when sticky sessions are off, and the translator card appears after the first translated or passthrough request | `GET /internal/stats/sticky`, `/internal/stats/translators`, `/internal/process` | 15s |
| Endpoints | Per-endpoint name, type, status, priority, success rate, latency (avg/min/max), request count, connections, model count, health check timing, sanitised URL | `GET /internal/status/endpoints` | 5s |
| Models | Every model that an endpoint has, loaded or not, against every endpoint. A model stays while its endpoint is only off, and goes when no endpoint reports it any more: name, aliases, level, the tasks it may answer, parameters, size on disk, quantisation, context, whether it reads images, and per endpoint whether it is loaded, with its free places, installed, loading, not there, or kept from requests by a setting. Below that, for each endpoint, its state, its settings and which clients may use it | `GET /internal/status/models?catalogue=true` | 15s |
| Requests | What every request does now; time and tokens per turn, speeds and an [estimate](../concepts/request-statistics.md) per model and endpoint, and per task; the last requests that ended. A request that went through a [linked gateway](../concepts/peers.md#hosts) names the machine that answered, with the gateway below it | `GET /internal/stats/requests` | 5s |
| History | Time per turn over 24 hours, 7 or 30 days for groups of task, client, rank, host and model, where the time went, how requests ended, and [what got slower](../concepts/request-statistics.md#history) | `GET /internal/stats/history` | 60s |

![Endpoints panel - per-endpoint status, priority, success rate and latency, sortable by column](../assets/images/dashboard/endpoints-light.png#only-light)
![Endpoints panel - per-endpoint status, priority, success rate and latency, sortable by column](../assets/images/dashboard/endpoints-dark.png#only-dark)

![Models panel - every model against every endpoint, with level, size, quantisation and where it is loaded](../assets/images/dashboard/models-light.png#only-light)
![Models panel - every model against every endpoint, with level, size, quantisation and where it is loaded](../assets/images/dashboard/models-dark.png#only-dark)

The Overview herd table always shows Endpoint, Status, Resp. rate and Latency. In flight, Requests, Type and Models are on by default, and the
**Columns** menu adds Priority, Probe latency (the last health-check probe, not proxied requests), Traffic and Failures. Failures is an estimate from
requests and response rate. The choice is stored in the browser's `localStorage`. Hover or focus a status pill to see the endpoint's issues, last probe
and next check. The search box (name or type) and the All/Unhealthy toggle filter this table and the Endpoints panel. Below 600px wide only the four always-on columns show.

The version is in the header and at the foot of the page. The Endpoints and Peers sections show the version of each Saguaro and of each
[linked gateway](../concepts/peers.md#different-versions) that reports one.

Clicking an endpoint in the list below the models jumps to that endpoint's row in the Endpoints panel. The active
panel and any selected endpoint live in the URL hash, so refreshes and shared links
restore the same view. The theme follows the browser's light/dark preference, with a
toggle to override it.

Polling is jittered so multiple open tabs don't fire in lockstep, backs off while the
tab is hidden, and flags a panel as stale when its data is older than expected.

Two columns are deliberately absent: circuit-breaker state (the breaker only trips on
health probes, so it would under-report live failures) and per-model traffic in the Models panel
(the Requests panel has what turns take, for the requests that are remembered).

### What the fleet is doing

The Overview starts with these parts. Each one only appears while its feature is in use.

| Part | What it shows | Backed by |
|------|---------------|-----------|
| Links | Your own [links](#title-and-links) to other pages | `GET /internal/ui/settings.json` |
| Endpoints | Per endpoint: the loaded models with their level; what it did over the last 5 minutes, read and write tokens per second and turns per minute, with what it wrote in all in the title where several answers ran at once, or the last known speeds with their age where nothing ran in the window; busy and total places, with those reserved for higher ranks and those taken by requests that did not come through this Olla; whether it is paused from here by a [hold](../concepts/load-balancing.md#pausing-an-endpoint), why and since when; what the endpoint says about itself, such as loading or blocked; whether a linked gateway has paused it; links to its page. The endpoints behind a linked gateway that [shows them](../concepts/peers.md#hosts) are among them, marked "via peer" and its name. Their places are those that the gateway there counts, and their numbers what the gateway there reports, or what your own requests through it showed, by the machine that answered, where it reports none. Below them is how many you may use and what counts for the link: when it gets new chats, and your holds. With several endpoints behind one gateway, "shared by 2 endpoints" says that they have that number together | `/internal/status/endpoints`, `/internal/stats/queue` |
| Peers | Per [linked gateway](../concepts/peers.md): its state, version and the names of its hosts. If it does not [show its hosts](../concepts/peers.md#hosts), also the places that you may use there, holds, and the models | `/internal/status/endpoints`, `/internal/stats/queue` |
| Clients | Per client: running and waiting requests, its limits, and the longest wait. Above them the length of the [queue](../concepts/queueing.md) | `/internal/stats/queue` |
| Model ranking | The [levels](../concepts/model-ranking.md), best first, where each model is loaded, and the task names that start at each level. A warning when the file could not be read again and an older version is in force | `/internal/status/endpoints` |

On the Models page a value in italics is read from the model's name, because no endpoint gave it. A size is never guessed. A `?` means that the endpoint does not say whether it has the model: a Saguaro before 1.4.5 lists only the model that it runs, and an endpoint that was never reached lists nothing. A linked Olla has one column for each of its endpoints if it [shows them](../concepts/peers.md#hosts), else one for all of them together. A model that is not usable on an endpoint says why: `model filter` ([`model_filter`](filters.md)), `name used here` (a [linked Olla](../concepts/peers.md#names) offers something under a name that means something of your own here), `not loaded for requests` (`only_when_loaded`), or `load failed`. The table of endpoints below names an endpoint behind a linked gateway like your own, and adds "via peer" and the gateway only if another endpoint has the same name. It says "all clients" where every client may use the endpoint, else their names. A client's key shows that client's endpoints and models only, without the ranking and without who else may use them. On a phone the details move under the name.

Requests to a linked gateway with exactly one endpoint are shown under the name of that endpoint, on the Overview, in the queue and on the Requests page. With several only the gateway there knows which one answers, so its own name is shown. The Endpoints page is about the connections, and always has the gateway's name.

Places are only known with the `priority` balancer, and loaded models for endpoints that report them.

## Title and links

```yaml
dashboard:
  title: "Our models"            # instead of Cholla, in the heading and the browser tab
  links:
    - name: "Host A"
      url: "https://host-a.example.com/"
      endpoint: host-a           # on that host's card; without it, at the top
    - name: "Documentation"
      url: "https://docs.example.com/"
```

Links must be `http://` or `https://` without a user name or password, and `endpoint` must be the name of a configured endpoint, or `PEER/HOST` for a [host behind a linked gateway](../concepts/peers.md#hosts), of which only the first part is checked. A link whose `endpoint` is not configured is left out, with a warning in the log. Anything else that is wrong stops Olla at startup. Titles and names have at most 40 characters. Links open in a new tab. They are part of the dashboard only: clients with a key cannot read them.

## The hosts' own pages {#machine-pages}

Each [Saguaro](../integrations/backend/saguaro.md) among your endpoints has its own page, with chats, models and settings. The endpoint's card links to it at `/NAME/`, on the address that the dashboard was opened with, and Olla passes everything there on to the host. So it works for hosts that only Olla can reach, and **nothing has to be set**. A [link](#title-and-links) with that `endpoint` takes the place of this one.

!!! warning "Whoever may see the dashboard may use these pages"

    That includes chatting, loading and deleting models, changing settings, and reading what the host's page shows of other chats. The host asks nobody for a key, since Olla adds the endpoint's `auth`. A key that only a client's keychain has is not used. If more people can open the dashboard than should do that, switch it off for them:

```yaml
dashboard:
  machine_pages:
    viewer_key: full       # visitors that a proxy has logged in
    addresses: none        # everybody else who is let in by allowed_cidrs
```

Both are `full` unless set to `none`. What the key that Olla has for the host may not do there, nobody may do here.

- **The host's key stays in Olla.** The host gets neither the visitor's login nor cookies, nor a key that was typed into its page.
- **Other sites cannot use it** with a visitor's login: besides opening the page itself, everything has to come from a page of the same address.
- **Chats and settings stay in the browser**, separately for each host, and apart from those of the page at the host's own address. An endpoint that gets another name begins anew.
- **The pages share the dashboard's address.** A host that has been taken over could use the dashboard and the other hosts' pages with the login of whoever opens its page. Add only hosts that you trust that far, or set `none`.
- **Work that is started there goes straight to the host,** past Olla's queue, ranks, limits and holds, as if its page had been opened directly. It is counted as work of others.
- **There is no page** for an endpoint behind a [linked gateway](../concepts/peers.md), for one whose name holds a slash or is the beginning of one of Olla's own paths (`olla`, `internal`, `v1`, `health`, `version`), and for two with the same name.
- **The log** has a line for each request there that changes something: who, which host, and what. At the start it says who may open the pages.
- **A restart of Olla ends open answers there** at once, unlike requests to its API. The page asks the host for the rest.
- The page's setting for its port is of no use here, and the address for programs that it shows is not one for Olla's clients.

The frontend targets current evergreen browsers; older browsers are untested. Building
the SPA is covered in [Development Setup](../development/setup.md#optional-bun-135-for-the-admin-dashboard).

## Configuration

The default opens the dashboard to this machine, and to [networks that need no key](#networks). As an access policy it is this. Written out, its `allowed_cidrs` count alone:

```yaml
dashboard:
  enabled: true
  access_policy:
    allowed_cidrs:
      - "127.0.0.0/8"
      - "::1/128"
    allowed_hosts:
      - "localhost"
  gate_internal_api: false
```

`enabled: false` is a genuine off switch: neither `/` nor `/internal/ui/*` is registered and
requests get the default `404`, so the mount point is not discoverable when disabled.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `dashboard.enabled` | bool | `true` | Whether the page is there, at `/` and `/internal/ui/` |
| `dashboard.access_policy.allowed_cidrs` | []string | `["127.0.0.0/8", "::1/128"]`, and [networks that need no key](#networks) | CIDR allowlist matched against the TCP source address. Must be non-empty when enabled |
| `dashboard.access_policy.allowed_hosts` | []string | `["localhost"]` | Hostname allowlist matched against the `Host` header (port stripped, case-insensitive). May be empty: IP-literal Hosts are always accepted |
| `dashboard.title` | string | `""` | Shown instead of `Cholla` |
| `dashboard.links` | []object | `[]` | `name`, `url` and optionally `endpoint`. See [Title and links](#title-and-links) |
| `dashboard.viewer_key_file` | string | `""` | File with the key of a [reverse proxy that does the login](#behind-a-reverse-proxy-that-does-the-login). At least 16 characters. Needs `clients` |
| `dashboard.gate_internal_api` | bool | `false` | Reserved for a future release that extends `access_policy` to the rest of `/internal/*`. Inert today: setting it `true` logs a startup warning and changes nothing |

Startup fails if `allowed_cidrs` is empty or a CIDR does not parse.

!!! warning "Nest fields under `access_policy`, not directly under `dashboard`"

    Olla silently drops unknown config keys. If you put `allowed_cidrs` directly under
    `dashboard:` instead of `dashboard.access_policy:`, Olla falls back to the
    loopback-only default without complaint, and you find out when access is refused.

## Widening access

### Networks that need no key {#networks}

Whoever may use Olla [without a key](clients.md#a-client-without-a-key) may also open the dashboard, so their network is written once:

```yaml
clients:
  - name: house
    trusted_networks: ["192.0.2.0/24"]
```

- **The [hosts' own pages](#machine-pages) come along with it,** with chats, models and settings. `dashboard.machine_pages.addresses: none` leaves them out.
- **Written `dashboard.access_policy.allowed_cidrs` count alone.** So to keep the dashboard to this machine, write `allowed_cidrs: ["127.0.0.0/8", "::1/128"]`. An `access_policy` that has only `allowed_hosts` says nothing about networks: it adds the names by which the page may be opened.
- A client with a key opens it for nobody.
- With a [`viewer_key_file`](#behind-a-reverse-proxy-that-does-the-login) a network is not enough, unless `allowed_cidrs` has it.
- Only the address of the connection counts. A request that came through a proxy does not get in this way.
- It follows the clients [without a restart](clients.md#changes). When a network is taken away, the page is closed to it at once, and so is what runs on a host's page.

The log names the networks at the start and when they change. The [warning about whatever forwards to Olla](clients.md#a-client-without-a-key) counts for the dashboard too.

!!! danger "Forwarders that do not say so"
    Olla recognises a proxy by the headers that it adds. Some add none: a plain `proxy_pass` in nginx, `ssh -L`, `socat`, and many Docker ports, where every visitor seems to come from the bridge, an address in `172.16.0.0/12`. If one of these runs in a network that needs no key, **whoever reaches it can use the hosts' pages and change their settings**. Leave such an address out of `trusted_networks`, or set `dashboard.machine_pages.addresses: none`.

### LAN access

With your own `allowed_cidrs`, add the client subnet, plus any non-IP hostname you will type into the browser:

```yaml
dashboard:
  enabled: true
  access_policy:
    allowed_cidrs:
      - "127.0.0.0/8"
      - "::1/128"
      - "10.0.1.0/24"
    allowed_hosts:
      - "olla.internal.example.net"
  gate_internal_api: false
```

Browsing by IP (`http://10.0.1.5:40114/`) needs no `allowed_hosts` entry;
browsing by hostname does.

### Docker

Cholla publishes no image. One that you [build yourself](../getting-started/installation.md#installation-methods) is ready to go: it binds `0.0.0.0` and the dashboard's
`allowed_cidrs` is pre-widened to the private ranges (`10.0.0.0/8`,
`172.16.0.0/12`, `192.168.0.0/16`), so a request arriving through a published
port - which comes from the Docker bridge gateway, not loopback - is accepted.
The dashboard loads with no extra configuration:

```bash
docker run -p 40114:40114 ghcr.io/thushan/olla:local-amd64
# then open http://localhost:40114/
```

```yaml
services:
  olla:
    image: ghcr.io/thushan/olla:local-amd64
    ports:
      - "40114:40114"
    # No volume required for the dashboard. Mount one only to customise the
    # config; it lands at the first path in Olla's config search order, so it
    # overrides the baked-in container defaults.
    # volumes:
    #   - ./olla.local.yaml:/app/config/config.local.yaml:ro
```

The Host check is unchanged, so reaching the container by a non-IP hostname (from
another compose service, or via a DNS name on your LAN) still needs that name in
`allowed_hosts`. `localhost` and any IP literal work as shipped.

!!! tip "Getting a 403 in Docker?"

    That may happen when you mount a config whose `allowed_cidrs` is still
    loopback-only. The 403 body names the source IP and Host Olla saw: `172.17.0.1`
    on native Linux Docker, something in `10.0.0.0/8` on Docker Desktop. Add that
    subnet - confirm it with `docker network inspect bridge` - to `allowed_cidrs`.
    Do not reach for
    `allowed_cidrs: ["0.0.0.0/0"]`, which opens the dashboard to anyone who can
    reach the listener.

## Behind a reverse proxy that does the login

The access policy cannot tell visitors apart behind a reverse proxy: they all come from the proxy's address. So Olla does not go by the address there. The proxy proves with a key that it has logged the visitor in:

```yaml
dashboard:
  enabled: true
  viewer_key_file: "/etc/olla/viewer.key"   # openssl rand -hex 32
clients:                                    # required, see below
  - name: alice
    # ...
```

The proxy sends the key as `X-Olla-Viewer-Key`, only for visitors who have logged in. What Olla makes of it:

| Request | Answer |
|---------|--------|
| The right key, `GET` or `HEAD` of the dashboard or the data it shows | Served, whatever the address and `Host` |
| The right key on a [host's page](#machine-pages) | Served, with any method, unless `machine_pages.viewer_key` is `none` |
| The right key on any other path or method, such as inference, model lists, `/internal/metrics` | `403`, even with a client's key beside it |
| A wrong key, two keys, or one while none is configured | `401`, even from an address in `allowed_cidrs` |
| No key, but forwarding headers, even empty ones (`X-Forwarded-*`, `X-Real-IP`, `Forwarded`, `Via`, `CF-Connecting-IP`, `True-Client-IP` and similar) | `403` for the page, `401` for the data |
| No key and no forwarding headers | The access policy decides, as [without a proxy](#the-two-checks) |

The key is not a client's key and does not work as one, nor the other way round. A visitor who sends the header without knowing the key gains nothing. The paths it opens are `/`, `/internal/ui/` and below, `/internal/status`, `/internal/status/endpoints`, `/internal/status/models`, `/internal/stats/queue`, `/internal/stats/requests`, `/internal/stats/history`, `/internal/stats/sticky`, `/internal/stats/translators`, `/internal/process` and `/olla/places`. A viewer sees everything there: all hosts with their addresses, all clients' names and what their requests take, and the text and path of holds.

Olla refuses to start when the file is missing, empty or too short, when its key is also a client's, or without `clients`. Without them, everybody who reaches Olla may read `/internal/*` anyway.

### nginx, with the dashboard as the front page

The page asks for its files and data under `/internal/` with absolute paths, so it can be served at `/` as it is. Passing `/` on to `/` works just as well as to `/internal/ui/`. Create a file only root can read:

```nginx
# /etc/nginx/olla-viewer.conf: for visitors who have logged in
limit_except GET { deny all; }                     # allows HEAD too
auth_request /login-check;
proxy_set_header X-Olla-Viewer-Key "PUT-THE-KEY-HERE";
proxy_set_header Host $host;
proxy_set_header X-Forwarded-For $remote_addr;     # replaces what the visitor sent
proxy_set_header Authorization "";
proxy_set_header X-Api-Key "";
proxy_set_header Cookie "";
```

```nginx
upstream olla { server 127.0.0.1:40114; }

server {
    listen 443 ssl;
    server_name models.example.com;
    # ssl_certificate ...

    # The login service answers 2xx for a visitor who is logged in, else 401.
    location = /login-check {
        internal;
        proxy_pass http://login.example.internal/check;
        proxy_pass_request_body off;
        proxy_set_header Content-Length "";
        proxy_set_header X-Original-URI $request_uri;
    }
    location @login { return 302 https://login.example.com/?next=https://$host$request_uri; }

    # The page
    location = / {
        include /etc/nginx/olla-viewer.conf;
        error_page 401 = @login;
        proxy_pass http://olla/internal/ui/;
    }
    location ^~ /internal/ui/ {
        include /etc/nginx/olla-viewer.conf;
        error_page 401 = @login;
        proxy_pass http://olla;
    }
    # Its data. No redirect: the page says that it cannot reach Olla, reload to log in.
    location ~ ^/internal/(status(/endpoints|/models)?|stats/(queue|sticky|translators)|process)$ {
        include /etc/nginx/olla-viewer.conf;
        proxy_pass http://olla;
    }
    location /internal/ { return 404; }            # the rest is never public

    # The API. Olla checks the client's key.
    location /olla/ {
        proxy_pass http://olla;
        proxy_set_header X-Olla-Viewer-Key "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_buffering off;
        proxy_read_timeout 30m;
        client_max_body_size 100m;
    }
    location /v1/ {
        proxy_pass http://olla/olla/proxy/v1/;     # the rest as for /olla/
        proxy_set_header X-Olla-Viewer-Key "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_buffering off;
        proxy_read_timeout 30m;
        client_max_body_size 100m;
    }

    # The hosts' own pages. Everything else here gets a 403 or 404 from Olla.
    location / {
        auth_request /login-check;
        error_page 401 = @login;
        proxy_set_header X-Olla-Viewer-Key "PUT-THE-KEY-HERE";
        proxy_set_header Host $http_host;              # with the port: it is compared with the page's
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header Authorization "";
        proxy_set_header X-Api-Key "";
        proxy_set_header Cookie "";
        proxy_buffering off;
        proxy_read_timeout 30m;
        client_max_body_size 100m;
        proxy_pass http://olla;                        # no path here, not even a slash
    }
}
```

Set `X-Forwarded-For` in every location that passes anything to Olla. A request without it and without the key looks as if it came from the proxy's own machine, where the dashboard and the hosts' pages are open.

The hosts' pages need `POST` and `DELETE`, so the include with its `limit_except` is not for them. Without a path in `proxy_pass` nginx passes the address on as the browser sent it, and Olla refuses one that is written in a misleading way. To leave these pages out, answer `404` in `location /` instead.

Never pass any other `/internal/` path to Olla, nor add the viewer key in a location without `auth_request`. If one is added there by mistake, Olla still answers only the dashboard to it, but to anybody. Without the include, the page is refused rather than open.

`allowed_cidrs` need not contain the proxy's address, and better does not.

## Security model

The dashboard has no login of its own, consistent with the rest of `/internal/*`. Unless
a proxy vouches for visitors with the viewer key, the access policy is the only control,
enforced per request. Binding the listener to
loopback is not an alternative: the proxy legitimately binds `0.0.0.0` (the shipped
`config.yaml` does), and the dashboard shares that listener.

### The two checks

Every request must pass both; failure returns `403 Forbidden`.

1. **Client IP within `allowed_cidrs`.** The IP is the TCP source address.
   `X-Forwarded-For` and `X-Real-IP` are never consulted, under any configuration.
2. **`Host` header parses as an IP literal, or matches `allowed_hosts`** (port stripped,
   case-insensitive). Any Host that parses as an IP literal is accepted unconditionally,
   whatever address it names - it is not checked against the connection's actual
   destination. This check exists to block DNS-rebinding-style hostnames, not to bind
   the request to a specific IP; `allowed_cidrs` is the real security boundary. A
   non-IP Host is rejected unless listed.

A failed check returns a body naming what failed and what Olla saw, with a matching
`Warn` log line:

```text
403 forbidden: ip not in allowed range (ip=172.17.0.1, host=172.17.0.1:40114)
403 forbidden: host not accepted (ip=10.0.1.5, host=olla.corp.example:40114)
```

### Scope and limits

- **The gate covers the page only.** The JSON endpoints the dashboard reads
  (`/internal/status*`, `/internal/health`, `/internal/metrics`, `/version`) stay as
  reachable as they already were; gating the UI does not gate the data it renders.
  `gate_internal_api` is reserved to close that gap in a future release. With
  [clients](clients.md#which-routes-need-a-key) configured, they need a key or this
  same access policy.
- **`/` is stricter than `/internal/ui/`.** Without the viewer key it shows the page to nobody
  who comes through a proxy that says so, has a client's key, or is another site's script. A
  proxy that passes on everything would otherwise put the page on the internet.
- **Anyone inside `allowed_cidrs` with an accepted Host can read the dashboard,** and
  use the [hosts' own pages](#machine-pages) unless that is switched off.
  Widening the CIDR is a deliberate trade of exposure for convenience.
- **The container image ships that trade already made.** Its `allowed_cidrs` covers
  the private ranges so the dashboard works through a published port, which also
  admits anyone on the same LAN, **to the [hosts' own pages](#machine-pages) with their
  settings as well**. Where Docker puts the address of its bridge in place of the visitor's,
  that is everybody who can reach the port. `dashboard.machine_pages.addresses: none` closes
  these pages. Mount a config narrowing it to the bridge subnet
  if the host sits on an untrusted network.

!!! warning "A reverse proxy on the same host defeats the loopback check"

    If nginx, Caddy or Traefik forwards to Olla over `127.0.0.1`, every request arrives
    from loopback, including public internet traffic, and could use the hosts' pages. Log visitors in at the proxy and
    set a [viewer key](#behind-a-reverse-proxy-that-does-the-login): Olla then refuses
    the page to requests with forwarding headers but no key. Make sure that the proxy
    sends such a header on every location; plain `proxy_pass` does not.

!!! warning "Permissive CORS exposes the status JSON"

    With `allowed_origins: ["*"]`, any website a visitor's browser is on can `fetch()`
    the `/internal/*` JSON cross-origin. The dashboard's own gate still applies to
    `/internal/ui/`, but the data behind it is readable regardless. Do not pair
    permissive CORS with an ungated `/internal/*`.

## Troubleshooting

After changing `dashboard.*`, restart Olla and check from the same host:

```bash
curl -i http://127.0.0.1:40114/internal/ui/
```

| Response | Meaning |
|----------|---------|
| `200` | Dashboard mounted and the policy admits you |
| `403` | Policy refused the request. The body names the failed check and the IP and Host Olla saw, so you can add the missing `allowed_cidrs` or `allowed_hosts` entry |
| `404` | Routes not registered: `dashboard.enabled: false` |
| `503` | Binary was built without the SPA. Run `make build-web` (see [Development Setup](../development/setup.md#optional-bun-135-for-the-admin-dashboard)) |
