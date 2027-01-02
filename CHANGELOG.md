# Changelog

What is new in each version of Cholla. The numbers are explained in [Versions and releases](docs/content/about/versions.md). For Olla, which Cholla is based on, see its [release notes](docs/content/about/release-notes.md).

## 0.17.0 - unreleased

### New since beta.3

- **An urgent request goes to the host that would answer soonest.** When several hosts have a free place and the model loaded, a request of rank 8 or 9 no longer goes by the order of the day alone. Cholla works out from the requests that already ran on each host where the first token would come soonest, and says so in `X-Olla-Routing-Reason`. Everything else goes by the order as before. See [ranks](docs/content/concepts/ranks.md#soonest).

- **A Saguaro that says "no room on the card" is no longer taken for a load when its own installed list says the model is loaded.** Until now the pause for a load lasted only while a fresh report said the model was loaded, so a host whose report was a moment old was paused for up to 5 minutes over a refusal that meant nothing. The installed list's own word about the model is enough now, as it is elsewhere. A load that really began is still recognised and still pauses the host.

- **A request for a named model waits for a host that has just come back, instead of a `503` at once.** Where the only host of a named model was down and another host, which has a better model loaded, came back moments before, the answer was `503` after a millisecond with "Model only available on unhealthy endpoints", because what that host holds had not been asked yet. The request now waits for that report, no longer than the start of Cholla already waits for hosts that have not been asked, and then goes to the better model. Where no host has a place it is the `503` as before.

- **The install test asks whether a service runs by itself after a power cut again for up to 20 s**, where it asked once, so a container that was still starting could fail the part for no reason.

- **The History page tells the endpoints behind one link apart.** It has a column for each thing it groups by: Task, Client, Rank, Endpoint and Model, and its endpoint cell is the one from the Requests page, with "via peer NAME" below it. Two endpoints of one machine behind one linked gateway are two rows, each with its own numbers. To tell them apart the history files gained the endpoint behind a link as a field of its own, in a format of their own: the folder now holds `history-v2-<date>.jsonl` files, and the `history-v1-` ones from before are still read and added up once, never rewritten. `GET /internal/stats/history?by=host` says each row's `behind` where it is known. See [History](docs/content/concepts/request-statistics.md#history).

- **A median of a couple of turns is a number between them, not the nearer bucket.** Until now the percentile of a group answered with the middle of the bucket that one sample fell in, so two turns of 0.6 s and 3.8 s showed a median of 0.6 s. Percentiles now lie between the two turns they fall between, which moves every reported percentile of a small group slightly, towards the truth. The buckets of the histogram themselves are unchanged.

- **Endpoint, host, peer, task, model, client and place now mean one thing each.** A host is a machine and an endpoint is one server that answers, so the dashboard's sections that list servers are called "Endpoints", and the log, the refusals and `--validate-config` say "endpoint" where a host meant the endpoint. Names in the config and in the API are unchanged. See [Names](docs/content/concepts/overview.md#names).

- **One model, one name on the Requests page.** A request is now recorded under the spelling the host that answered has for the model, not under the name a client asked for, so a model asked for under another case, or under a name its host takes for it, is no longer a second row. The name of an answer from a linked gateway is brought to the spelling that gateway lists, when it differs only by case or by an alias. A name that no host knows stays as it was asked for, and entries written before this change stay as they are. See [Request statistics](docs/content/concepts/request-statistics.md#how-it-is-added-up).

- **A chat leaves a host that failed it.** When a host answers a chat with a 5xx, an error event in the stream, or a connection break before any text reaches the client, that chat is routed to a different host for the next ten minutes, as long as another host has the model. The chat moves with the first turn that succeeds. A 4xx is the client's fault and changes nothing. An `engine_crashed` answer is the exception: the request may have brought the engine down, so the chat stays where it is. When three different chats fail on one host within five minutes and none succeeds in between, the log says so once. It does the same whatever the engine, and never leaves a linked gateway out as a whole for a failure of one of its hosts. See [When a host fails a chat](docs/content/concepts/sticky-sessions.md#failure).

- **An endpoint may now say when it gets new chats in one word, instead of a priority and a mark.** `load_class: all-first`, `front-loaded`, `normal`, `rear-loaded` or `all-last` is the whole of it: the class says which endpoints get a new chat before those behind it, and within a class the priority and the equal share still do, as they do today. A set of very fast cards next to some slow old machines is two lines of `all-first` and `rear-loaded`. Until now that needed a `priority` for each and a `join_at_percent` on the slow ones, and the same idea was written twice. An endpoint with a class **and** one of those two is an error at the start, which names the endpoint; every config without a `load_class` works as before. Nothing comes from a measured speed. See [Classes of hosts](docs/content/concepts/load-balancing.md#load-class).

- **Several keys of one side can share one limit with `limit_group`.** Until now each client had its own `max_concurrent`, so a side with a key per agent had as many places as it had keys. Now those clients name one group under a new top-level `limit_groups`, and the group's `max_concurrent` and its per-host numbers count over all of them together, waiting at a linked gateway included. A client's own limits still count beside them. Without `limit_groups` nothing changes. See [Limits a Side Shares](docs/content/configuration/clients.md#limit-groups).

- **The dashboard says what may be used of a host behind a linked gateway.** Each of its hosts now has a line such as `2 / 4 in use of the places allowed here`, which is what that gateway says this one may use there, and not only the places of everybody. An older gateway has no share to tell, and then it is as before. Where routing goes has not changed.

- **A linked gateway now sees all of your hosts unless you say otherwise.** Until now a client had `show_hosts: true` to see the hosts behind Cholla in its fleet report, and nothing without it. Now an unset `show_hosts` means all of them, as `true` always did, and nothing else: such a client still may not ask for one host by name, and `trusted_networks` without a key still see none. **`show_hosts: false` is the line that restores the old behaviour** for a client that is to see nothing. The new `show_hosts: limited` shows each host with its name, its status, whether it takes requests, the models that client may use with their abilities and context, and only its own share of it: no places of the host, nothing of what others run there, and no cards or memory. See [Hosts](docs/content/concepts/peers.md#hosts).

- **A long chat is no longer read again from the beginning because its length was guessed too high.** A chat of 172,015 tokens (685,518 bytes) was taken for about 230,000, above the host's 294,912 once its answer length counted, so it was sent away from its own empty host and read again elsewhere from the beginning: 2 minutes instead of 3 seconds. The host had said the exact length in the answer one turn earlier, and now that is what is used: the prompt tokens of a chat's last answer, plus what the body has grown by since. The number is kept with the pin of the conversation, for the same model and the same client only, never below a sixth of a byte per token nor above the estimate, and is dropped when the chat becomes shorter or a host says the request was too long for it. Nothing to set, and nothing kept for a request too short for its length to matter. See [Leave out hosts with too small a context](docs/content/concepts/load-balancing.md#context-fit).

### New since beta.2

- **The dashboard counts and names endpoints, not links.** "Endpoints up" counts your own endpoints and those behind a linked gateway, and no longer the link itself. The Requests page has the column "Endpoint" with the one that answered, and "via peer NAME" below it. While that one is not known yet, it shows a dash.

- **An endpoint with `join_at_percent` now fills up one place at a time.** Until now, once such an endpoint had joined, all of its places were open alike, so two chats at once made a slow host slow for both. The first place opens at `join_at_percent`, each further one halfway from there to full, and the last one only when the endpoints before it are full: with `join_at_percent: 50` that is 50 and 100 per cent for two places, and 50, 75, 87.5 and 100 for four. A chat that is already there keeps going there, and nothing waits or fails because of the mark. Endpoints of the same priority still go by their share; if that is equal, the smaller one is next. See [Let a host join before the others are full](docs/content/concepts/load-balancing.md#join-at-percent).

- **The overview now shows what each endpoint did over the last 5 minutes, not what it could load.** Each endpoint's card carries the read and write tokens per second and the turns per minute, or the last known speeds with their age where nothing ran in the window, and endpoints behind a linked gateway carry the same numbers as that gateway reports. The Models page still lists the models an endpoint could load, with the reason where a load failed. See [What the fleet is doing](docs/content/configuration/dashboard.md#what-the-fleet-is-doing).

- **A host goes back to the best model that was needed lately, and not only to the default model.** With `quality.recent_need` (15 minutes, or `quality.downgrade_after` if that is shorter), the best model that requests of the last that time needed takes the place of the better model, and the [`default_model`](docs/content/configuration/reference.md#default-model) only when none was. Until now a host with a middle model loaded went back to the default one and then loaded the middle one for the next request, two loads where one would do. What the host cannot load is passed over, as is a model that another of its own hosts already has with a place free. `0s` goes to the default model alone, as before. See [Making room again](docs/content/concepts/model-ranking.md#making-room-again).

- **Weighing a host against recent chats no longer holds every other request up.** It compared a chat with every key of the request's history, one by one, while the balancer held its lock, so a long conversation made every other request wait. The keys of a chat are now put together once and each recent chat is settled with a single look-up; where there is only one recent chat to weigh they are walked as they were given, so a long history costs no more than it did. What it decides is unchanged.

### New in beta.2

- **If your ranking has a task called `default`, it now answers every chat with an unknown model name**, where there was a `404` before, and also those without a name. To get the errors back, give the task another name. Without such a task, `default_model: NAME` in the config does the same, naming a task, an alias or a model, and no ranking is needed. It takes effect while Cholla runs, and the dashboard shows it. Names that a host has, even one that is off, keep their meaning. Embeddings, reranking and requests from linked gateways still get an error. See [Default Model](docs/content/configuration/reference.md#default-model).

- **A host goes back to the default model by itself.** Once nothing has needed its better model for 30 minutes (`quality.downgrade_after`), Cholla loads the [`default_model`](docs/content/configuration/reference.md#default-model) there. Until now that took a request for a lesser task at a moment when no chat had been there lately, so a better model could stay for days. Whatever the default model could not have answered on that host puts it off for another 30 minutes: a call by name, pictures, tools, a long context, and all that others do with the host, as far as it tells. Running answers end first, one host goes at a time, and a host with nothing loaded is left alone. A chat that the default model cannot go on with, because of a picture or its length, gets the better one again and is not kept waiting by its own earlier turns. If those of others make it wait, the dashboard says so. If the better model is soon loaded again, the time is doubled for that host, up to 4 hours. **A task called `default` in your ranking switches this on as well.** A server that says nothing about requests of others may lose a model that they use: set `quality.downgrade_after: 0s` if you share one. The dashboard says when and to what, the log why. Work for a general task that comes through a linked gateway no longer counts as a call by name. Without a default model nothing changes. See [Making room again](docs/content/concepts/model-ranking.md#making-room-again).

- **A client without a `max_rank` may now claim rank 5 at most**, where it had no limit before, or `default_rank` if that is higher. Ranks above it go ahead of everybody else, so they have to be given: **set `max_rank: 9` for each client whose requests are to be urgent**, such as a voice assistant, also if the rank comes from its task, and for a linked Cholla that forwards such requests. Cholla warns at the start, and `--validate-config` says it, if a task has a rank that no client may claim, or a client's `any_model` a higher one than that client may. Without `clients` nothing changes. See [Capping priority](docs/content/configuration/clients.md#capping-priority).

- **Networks that need no key may open the dashboard too.** Until now `trusted_networks` of a client and `dashboard.access_policy.allowed_cidrs` had to hold the same networks. Now the first is enough. **The hosts' own pages come along with it**; `dashboard.machine_pages.addresses: none` leaves them out. **Check what forwards to Cholla from such a network.** A plain `proxy_pass`, `ssh -L`, `socat` or a Docker port adds no header that gives it away, so whoever reaches it can then change the hosts' settings, where it was only inference before. Docker's `172.16.0.0/12` is the usual example. Nothing changes for a config with `allowed_cidrs`, which count alone, or with a `viewer_key_file`. An `access_policy` with only `allowed_hosts` now lets these networks in. The default config no longer has an `access_policy`; that of the container image still has one, with the private networks. See [Networks that need no key](docs/content/configuration/dashboard.md#networks).

- **Every task can be asked for with a context size: any whole number after its name**, such as `coding-256` or `coding-384`, also after an alias. The number counts in units of 1024 tokens. It then only goes where that much fits, and gets a `404` that names the largest possible size if that is nowhere. Use the context limit set in the client: the chat then begins on a host where it can stay. The one line for `coding` counts for all sizes. A chat stays on its host when its size changes, if there is room. Model lists show `-256`, `-512` and `-1024`. **Lines such as `coding-256: {at_least: ..., context: 262144}` that were only written for this can go.** While they are there they count as before, but they do not follow `coding`, and the log names them. Such a name used to be unknown, so a default model may have answered it; names that are written in your config keep their meaning. See [Context size](docs/content/concepts/model-ranking.md#context-size).

- **A network in `trusted_networks` may lie inside one of another client.** The smaller one counts there. Until now that was an error, and the wider network had to be cut up around a single address. See [A client without a key](docs/content/configuration/clients.md#a-client-without-a-key).

- **A Saguaro's names for "whatever is loaded" are no longer listed as models.** These are `default` and aliases with a `*`, such as `*/*`. A `model_filter` that only hid them can go. If programs ask for `default`, set a [`default_model`](docs/content/configuration/reference.md#default-model), or they get a `404`.

- **A chat that names a ranked model may be answered by a better one**, if the named one has no free place and no host can load it. Until now it waited. The name still comes first, so its model is loaded wherever that is possible, and if the better one was busy, as soon as a host is free within the next 4 hours. `or_better: false` for a client gives it exactly what it names. **For a client with `or_better: true` in the config, two things change:** the named model is now loaded before a better one is used, and a name that no host has is an unknown name, for which there is `default_model`. See [Naming a Model](docs/content/concepts/model-ranking.md#names).

- **A chat that names no model gets a `400` if there are several to choose from** and no default. Until now Cholla picked one. With a single model nothing changes.

- **A config with only the addresses of the hosts now works as designed.** What made Cholla suit large models had to be switched on line by line, and a [model ranking](docs/content/concepts/model-ranking.md) was even refused without `load_balancer: priority`. Now all of it [is the default](docs/content/configuration/reference.md#together): requests wait for a place, chats stay on their host, long requests skip small contexts, an empty host loads the model before the others are full, and a better model makes room after 30 minutes. **What your config says keeps its meaning.** What it does not mention changes like this:

| Setting | until now | now |
|---------|-----------|-----|
| `proxy.load_balancer` | `least-connections` | `priority`. Hosts with the same priority share the work as before; one with a higher priority is now filled first |
| `proxy.queue.enabled`, `max_wait` | `false`, `10m` | `true`, `20m` |
| `proxy.sticky_sessions.enabled`, `idle_ttl_seconds`, `key_sources` | `false`, `600`, `session_header`, `prefix_hash`, `auth_header` | `true`, `14400`, `conversation`, `session_header` |
| `proxy.context_fit.enabled` | `false` | `true` |
| `proxy.model_affinity.load_empty_at_percent` | `0` | `50` |
| `quality.downgrade_after`, if there is a ranking | `0s` | `30m` |
| `quality.recent_need`, if there is a ranking | nothing: always the `default_model` | `15m` |
| `proxy.connection_timeout` | `60s` | `3s` |
| `proxy.response_header_timeout`, `response_timeout`, `read_timeout` | `30s`, `15m`, `10m` | `1h` each |
| `server.read_timeout`, `shutdown_timeout` | `30s`, `10s` | `10m`, `2s` |
| `server.root_routes` | `false` | `true`, so `/v1/...` and `/health` answer without the `/olla` prefix, to the same keys |
| `offline_after` of each endpoint | `1` | `3`. A closed port still takes a host out at once |
| `discovery.health_tick_interval`, `model_discovery.interval` | `30s`, `5m` | `1s`, `1m` |
| with `clients` only: `max_body_size`, `global_requests_per_minute`, `per_ip_requests_per_minute` | 100 MB, `1000`, `100` | 512 MB, off, off |

With another `load_balancer` in your config, the queue, sticky sessions, `context_fit` and `load_empty_at_percent` stay off as before. A request may now wait for up to 20 minutes before it gets a `503`, so clients and a reverse proxy have to allow that (nginx: `proxy_read_timeout`). To go back:

```yaml
server: {read_timeout: 30s, shutdown_timeout: 10s, root_routes: false}
proxy:
  load_balancer: least-connections     # this alone switches off all that belongs to priority
  connection_timeout: 60s
  response_header_timeout: 30s
  response_timeout: 15m
  read_timeout: 10m
```

The log says at the start what is in force: `Requests are shared out by these settings`.

- **A staged beta.2 never makes a host load the default model**, neither by itself nor by asking the live one for a name that nothing knows, also if the two have different defaults. It uses what is loaded, as with every other request of the [test](docs/content/getting-started/upgrading.md#what-the-test-compares).

- **The Models page shows the quant and the context of a model on a host that is off**, as long as that host said them before the last start of Cholla. Until now both were blank there after a restart, although the host was still listed with its models. The numbers are for the eye only: no choice of a host, no limit and no refusal uses them, since the host may say something else by the time it comes back.

**Coming from beta.1 or an earlier version**, `deploy.sh test` reports as `BAD` what is meant to change here: `the rank of NAME: a 9 counts as 5, live as 9`, for each client that has no `max_rank` of its own. Give `max_rank: 9` to those whose requests are urgent, and accept the rest:

```yaml
# settings/trial.yaml
accept:
  - "the rank of agents: a 9 counts as 5"
```

It also says that it has not compared what becomes of unknown names, since these versions do not tell.

**Who can open what.** With the default config, which has no `clients`, the dashboard and the hosts' own pages open only on the machine that Cholla runs on. Networks in the `trusted_networks` of a client are added to that, for both, unless there are `allowed_cidrs` or a viewer key. A reverse proxy on the same machine that adds no header such as `X-Forwarded-For` makes all its visitors look like local ones, so they can open both too. With that header `/` and the hosts' pages are closed to them, unless the proxy has the viewer key. **The container image lets in all private networks**, to the hosts' own pages with their settings as well. Where Docker puts the address of its bridge in place of the visitor's, that is everybody who can reach the port. To close these pages set `dashboard.machine_pages.addresses: none`, and for the dashboard too mount a config with narrower `allowed_cidrs`.

- **Weighing a host against recent chats no longer holds every other request up.** It compared a chat with every key of the request's history, one by one, while the balancer held its lock, so a long conversation made every other request wait. The keys of a chat are now put together once and each recent chat is settled with a single look-up; where there is only one recent chat to weigh they are walked as they were given, so a long history costs no more than it did. What it decides is unchanged.

### In beta.1 already

- **Cholla installs itself as a service, and an upgrade is tested before it goes live.** On Linux with systemd, `deploy.sh` from the release installs Cholla in `/opt/cholla`. Every later change, of the version or only of the settings, goes the same way: `stage` puts it into `/opt/cholla-staging`, `test` runs it beside the live one and compares the two, `activate` swaps the folders, and `revert` swaps them back. If the new one does not work, the one before comes back by itself, also after a power cut. `activate --take-over` replaces a service that was set up by hand, and nothing from before is deleted unless you have allowed it. To upgrade, the tool needs a host that reports a model as loaded. See [Installing and upgrading as a service](docs/content/getting-started/upgrading.md).

  A beta or a candidate has to be named, because "latest" on GitHub is always the newest full release, and those up to 0.16.2 have no `deploy.sh`:

  ```bash
  curl -fsSL https://github.com/ksanislo/cholla/releases/download/cholla-v0.17.0-beta.2/deploy.sh | sudo bash -s -- stage 0.17.0-beta.2
  ```

  This only sets it up in `/opt/cholla-staging`. If a Cholla runs on the machine already, read [how to take it over](docs/content/getting-started/upgrading.md#take-over) before you go on: its settings and keys have to be copied first.

- **The program in the release archives is called `cholla` now, no longer `olla`.** A service or a script of your own that starts `./olla` from such an archive has to be changed to `./cholla`. The options and the settings are the same.

- **No connection is refused during a restart**, if the service comes from `deploy.sh`: the open port stays with systemd meanwhile, and requests wait in it until the new process takes over. Linked gateways are told that this one is being changed.

- **Each Saguaro's own page through Cholla.** The card of every own Saguaro links to `/NAME/` on the address that the dashboard was opened with, and the whole page works there: chats, models, settings. Nothing has to be set, and the host may be one that only Cholla can reach. The key for the host stays in Cholla. See [The hosts' own pages](docs/content/configuration/dashboard.md#machine-pages).

- **Only models that a host really has are shown.** A name that is only in the ranking file no longer has a row on the Models page or a line in the ranking, and no warning in the log for each. It appears by itself once a host reports it, and goes again when none does. A host that is only off keeps its models, [also over a restart of Cholla](docs/content/concepts/health-checking.md#at-the-start): what each host last listed is remembered in the folder of the history, and its card says when it was last seen. So a request for such a model gets a `503` with `Retry-After`, not a `404`, after which programs give up. `ranked_on_no_host` is gone from `/internal/status/models`.

- **Errors have the format of the API that was asked.** An unknown model was answered with the bare text `model_not_found`, which programs that parse errors could not show. OpenAI paths now get `{"error": {"message", "type", "param", "code"}}` with the code `model_not_found`, Anthropic paths a `not_found_error`, and Ollama's own paths `{"error": "model 'NAME' not found"}`, all with `404` and with the name that was asked for. The same holds for the other refusals there: no host at the moment, paused hosts, too large, too many requests, an unreachable host. The status codes are as before.

- **A Saguaro that could not load its model says so on its card**: "load failed: NAME" with the host's own reason, instead of only "unhealthy". It is asked at the usual pace, so it gets requests again within seconds of working. As before, nobody waits for it: requests go to another host at once, and one for a model that only it has gets a `503`.

- **A failure inside no longer shows addresses to anybody.** With `clients` a `500`, `502` or `503` already said only that the request could not be completed, with the request ID for the log. Now it does so without `clients` too. What went wrong is in the log under that ID.

- **Chats find their hosts right after a start too.** Cholla asks a host for the chats that it keeps as soon as it is up, and a turn of an older chat that comes before the answer waits for it, 3 seconds at most. Until now such turns went to any host, which then had to read the whole chat again. New chats do not wait.

- **`model_aliases` and `dashboard.links` take effect while Cholla runs**, as clients and hosts do. Requests that are running or waiting keep the aliases they came in with.

- `--health` asks the running instance of a config whether it is well, for scripts and container checks. `--trial` is what `deploy.sh test` uses.

- There are betas and release candidates: `0.17.0-beta.1`, `0.17.0-rc.1`. [Versions](docs/content/about/versions.md) has what they mean. Linked gateways from before read them correctly.

- A host that comes up within the first minute after a start is used within about three seconds. It could take ten and more.

- **A stop answers every request on a connection that it has accepted**, also one that comes in just then, which was closed without an answer before. And it no longer waits 5 seconds for connections that never send anything, such as those that browsers keep ready. Running requests are finished as before.

- A `503` because no host can take the request at the moment always has `Retry-After`, also in the first seconds after a start. The ranking names the tasks that no host can answer. Requests from pages of other sites to a host's own page are logged when they are refused.

**Read this before you upgrade.** The pages are on by default for everybody who may see the dashboard, and whoever opens one can chat, load and delete models, change the host's settings, and see what its page shows of other chats. That is

- everybody at an address in `dashboard.access_policy.allowed_cidrs`, without any key. In the container image those are all private networks
- new since beta.1: everybody in a network in the `trusted_networks` of a client, if there are neither `allowed_cidrs` nor a viewer key
- everybody who has a login at a reverse proxy that adds the viewer key, if it passes on all paths
- **everybody at all, if a reverse proxy on the same machine passes on all paths and adds no header such as `X-Forwarded-For`**: Cholla then takes its visitors for local ones

To leave them off:

```yaml
dashboard:
  machine_pages: {addresses: none, viewer_key: none}
```

The log says at the start who may open them, and has a line for each request there that changes something. A reverse proxy has to pass on `/NAME/`, with `POST` and `DELETE`. The [example for nginx](docs/content/configuration/dashboard.md#nginx-with-the-dashboard-as-the-front-page) has changed for that.

## 0.16.2 - 2026-12-31

- **A host or linked gateway that is away no longer holds up the start.** Cholla listened only after every endpoint had answered or failed, which took 8 seconds when a linked gateway was just being restarted, and nobody was served meanwhile. Now it starts after [half a second at most](docs/content/concepts/health-checking.md#at-the-start) and goes on asking the others in the background. A model that one of them may have gets a short wait and then a `503` with `Retry-After`, no `404`. A host added while Cholla runs is waited for in the same way.
- **With `load_empty_at_percent` nobody waits for the load any more on a llama-swap host.** Such a host lists a model as soon as it begins to load it. Cholla took it for ready, sent chats there although another host had a free place, and they sat through the load.
- The dashboard asks a busy gateway again early only three times, then as often as usual, and not at all early while its tab is hidden.

Nothing has to be set.

## 0.16.1 - 2026-12-31

- **Waiting raises a request to rank 6 at most.** It went up to 9 before, so that a request of rank 2 that had waited for long stood before a new 8, and kept it from going ahead on a full host. Now [7, 8 and 9](docs/content/concepts/ranks.md) are only ever given on purpose, and those sent with them do not rise either. If enough of them come to keep every host busy, the others wait until `max_wait` and then get a `503`.
- History: a busy time that comes every day is no longer named slower every day, and "since" is right for small slowdowns too.
- History: several tabs that show the same are answered together. If the gateway is busy, the page asks again when it was told to, instead of showing an error for a minute.
- History: a model that was asked for in upper and lower case is one group also after a restart.
- History: a clock that stays wrong for days no longer deletes a file every two minutes, but one a day at most.
- A link from another site to `/internal/ui`, without the slash, no longer gets a `403` with a viewer key.

Nothing has to be set. A linked gateway that is older still raises up to 9 in its own line.

## 0.16.0 - 2026-12-31

- **What got slower, since when, and on which host.** A new page, History, shows the time per turn of any group of requests over 24 hours, 7 or 30 days, and where it went: waiting here, waiting at the host, reading, writing, paused. Groups are made of task, client, rank, host and model, such as voice on one host against voice on the other. It counts refused requests with the reason, those tried again, and those that went ahead or were paused. Clear changes against the week before are named in words, if there are enough requests. The same is at `GET /internal/stats/history`. See [History](docs/content/concepts/request-statistics.md#history).
- This is kept on disk for 90 days: numbers and names by the hour, never text, keys, addresses or chats. **Nothing has to be set** if Cholla may write beside its config file. With systemd add `StateDirectory=cholla` to the unit, and for a container mount a volume at `/app/data`. Otherwise it is in memory only, and the log says so. `history_folder` names another folder, `off` keeps it in memory.
- Only whoever runs the gateway may see it, no client and no linked gateway.
- Pages of other sites can no longer have a browser ask for the statistics or the status with an image or a link, where the dashboard is open to that browser without a key or behind a login. A script of such a page could not before either. Programs and the address bar are as before, and so are links to the dashboard itself.
- **What the [ranks](docs/content/concepts/ranks.md) 0 to 9 mean** has a page of its own: 8 and 9 for answers that somebody is waiting for, 7 for what should be done before normal work, 1 to 6 for normal work, and who decides if there are several.
- A limit that a Saguaro has for the rank of a key is forgotten an hour after the last request that met it, so raising it there is noticed also on a full host. The warning about it no longer comes again because of requests that had been sent earlier.
- If a Saguaro says that it had all of a prompt already, but the time until the first token says otherwise, the statistics no longer count the prompt as cached.

An older version can be started again at any time. It warns about `history_folder` if that is set, and leaves the files alone.

## 0.15.1 - 2026-12-31

- **Urgent requests keep to their preferred host.** A request of rank 8 or 9 of a task with `prefer_hosts` now goes ahead of less important ones on a listed host, before it takes a free place further down the list or on another host. So a voice assistant gets the host that answers it soonest, also while agents fill it. Until now any free place came first. Other ranks and tasks without `prefer_hosts` are as before. It needs `proxy.queue` and no new setting here, but the key that Cholla uses at a Saguaro needs `"max_priority": 9` there. See [Preferred hosts first](docs/content/concepts/queueing.md#preferred-first), also for two gateways that send at the same moment, and for what happens when nothing is free.
- **A Saguaro that gives Cholla's key a lower rank than asked for is noticed.** Without `"max_priority": 9` an urgent request went ahead there, paused nobody and waited in the host, and nothing said why. Cholla now counts with the rank that the host really uses, also in what it tells linked gateways, and logs a warning that says what to change. A rank in the endpoint's own `headers` counts as well.
- While the only host behind a linked gateway that may be large enough for a task's `context` is held or down, the client gets a `503` and can try again. Until now it got a final `404` if that host does not say how much it has. Take a host that is gone for good out of the config there, or the client waits up to `max_wait` for that `503`.
- The dashboard says "paused from here" for a host with a hold of this Cholla, with the note and since when. It said "on hold", which looked like a state of the machine, although other gateways may still use it. What the host says about itself stands apart from that, and is shown during a hold too. A host that a linked gateway holds is "paused by" that one. The status has `host_paused` for it.

## 0.15.0 - 2026-12-31

- **The dashboard is at the address itself**, such as `http://localhost:40114/`. `/internal/ui/` stays as it was, for reverse proxies that pass on to it. The same visitors may see it, and everybody else gets the same answer at `/` as before: `404`, or `401` with clients. Requests that come through a proxy without the viewer key count among those, as long as the proxy says that it is one. A plain `proxy_pass` of nginx adds no such header: its visitors look like the proxy itself, so give it `X-Forwarded-For` and a login. See [Getting there](docs/content/configuration/dashboard.md#getting-there).
- **Important requests go ahead of less important ones from elsewhere too.** A Saguaro lets a running answer pause for a more important request. Until now Cholla only counted on that for answers that it had sent there itself. A host that another gateway or its direct users had filled was full for requests of every rank. Now Cholla reads from the host which ranks are running there, and tells linked gateways as well. A second entry for the same host is no longer needed for this, nor is any setting. It needs `proxy.queue` and a Saguaro that lists its requests. A free place on another host still comes first. See [Ahead of a running request](docs/content/concepts/queueing.md#overtake).
- **Tasks with a `context` need no `context_size` any more.** What a Saguaro declares counts from the start, also for a model that it has never loaded. A linked gateway says how long requests may be on its hosts, and is told with each request what the task has promised. So a task with `context: 524288` can go to a gateway where one host of several has that much, and gets that host. Until now it needed a `context_size` for the gateway, and then got any host there with the model. Both gateways have to be new enough; with an older one everything is as before. A `context_size` is still an upper limit, and for a linked gateway it also stands for hosts there that do not say how much they have. See [Context Size](docs/content/concepts/model-ranking.md#context-size).
- **More headers show that a request came through a proxy**, for the dashboard and its data: also `X-Forwarded-Proto` and all others of `X-Forwarded-*`, `CF-Connecting-IP`, `True-Client-IP` and similar, and any of them without a value. They are the same as for `trusted_networks`.

**Before the upgrade:** look at a reverse proxy in front of the dashboard that sends no viewer key, connects from an address in `allowed_cidrs`, and sets none of `X-Forwarded-For`, `X-Forwarded-Host`, `X-Real-IP`, `Via` and `Forwarded`, but another such header, for example only `X-Forwarded-Proto`. Its visitors were taken for local ones. Now they get no data if there are `clients`, and no page either if there is a `viewer_key_file`. Let the proxy send the [viewer key](docs/content/configuration/dashboard.md#behind-a-reverse-proxy-that-does-the-login). With the key nothing changes, nor without `clients`, except that the page at `/` is not shown to them.

**After the upgrade:** a `context_size` that only stood in for a Saguaro or a linked gateway can go. **Take out a second entry for a host that was there to let important requests in.** With it, more requests than the host can make room for may go ahead at the same moment, and the rest wait there.

## 0.14.0 - 2026-12-31

- **A client needs no list of hosts any more.** A name and a key are enough: such a client may use every endpoint, linked gateways and those added later included, and a new host needs no change at any client. For exceptions write `hosts: all` and a keychain with only those: a key of its own, a `max_concurrent`, or `excluded: true`. A client with a keychain and no `hosts` still gets exactly what is listed. See [All hosts](docs/content/configuration/clients.md#all-hosts).
- The log and `--validate-config` name each client that may use all hosts. The log warns if it needs no key.
- The Models page names a host behind a linked gateway like your own in its table of hosts, and says which gateway only if two hosts have the same name. Where every client may use a host it says "all clients". The status has `all_clients` for that.
- `/olla/places` leaves out linked gateways for a request that came through an Olla, since it would not go on to them. So do the lists of models and `/internal/status` with its endpoints and models.

**Before the upgrade:** look for clients without a `keychain`. **Until now they could use no host, and now they may use all of them**, without a key if they have `trusted_networks`.

- Write `keychain: {}` for a client that is to have none.
- A `keychain:` line without a value is refused, since it does not say which of the two is meant.
- `keychain`, `hosts` or `excluded` outside of a client is refused, also in a section that Cholla does not read. With the wrong indentation the client would have none, and so every host. Keep shared parts in a top-level key that begins with `x-`.
- If an endpoint has `forward_client_key`, a client without a keychain is refused too, since there is no key to send there for it.

Run `--validate-config` of the new version first. It names every client that may use all hosts and finds the rest.

An older version does not start with `hosts` or `excluded` in its config, so take them out before you go back to one. A client without a keychain has no hosts there.

## 0.13.0 - 2026-12-31

- **A gateway that shows its hosts can be asked for one of them.** A client with `show_hosts` may send a request for a host in its keychain, or for the first of several that has a place, with the header `X-Olla-Host`. No other host gets it then, and keys, limits, ranks, filters and holds count as before. The report about the hosts can say what each has left for that key. This is the first step towards treating hosts behind a linked gateway like your own: Cholla does not send such requests itself yet. See [Requests for named hosts](docs/content/api-reference/fleet.md#named-hosts).
- A request that is asked back from a linked gateway before it has arrived there is asked for again after 50 milliseconds instead of a second, so it falls less behind younger ones.

## 0.12.1 - 2026-12-31

- The icons of the dashboard have new file names. Safari kept showing the old one, since it does not ask again for an address that it knows.
- **A host behind a linked gateway has all that concerns it on its own card**, like a host of your own: how many places you may use, when it gets new chats, and your holds with their reason. The gateway's card under Peers has only its state, version and the names of its hosts, and it has no column on the Models page any more. A gateway that does not show its hosts looks as before.
- Requests to a linked gateway with exactly one host are shown under that host's name on the Overview, in the queue and on the Requests page.
- A link in `dashboard.links` to a host that is not configured any more is left out with a warning. Until now Cholla refused the whole config file.

## 0.12.0 - 2026-12-31

- **Clients, keys and hosts change without a restart.** Cholla follows its config file and the files with keys and tokens. A few seconds after a change, or at once after a `SIGHUP`, new keys work, removed ones are refused, new hosts are used and removed ones get nothing new. It can start with `endpoints: []` and get its hosts later. Answers that are running go on, and what has not changed keeps its loaded models, chats and counts. If something is wrong in the file, nothing changes, and the log and the dashboard say what it is. Other settings still need a restart, and are named when they have changed. See [Changes without a restart](docs/content/configuration/clients.md#changes).
- **Keys as hashes:** a client can have `key_hash` instead of `key`, so that the config holds no key that opens Cholla. `olla --new-key`, or `./olla --new-key` in the folder of a release archive, makes a key and its hash. See [Keys as hashes](docs/content/configuration/clients.md#key-hash).
- A long queue costs less time when linked gateways are full, too: a look at 600 waiting requests with 16 hosts and 2 gateways takes about a quarter as long.
- When a linked gateway cuts the connection of a request that was asked back, the place kept for it here is free at once. Until now it stayed empty for up to 3 seconds.
- Errors in the config no longer repeat text of the file where it may be a key in the wrong place: a YAML error has only its line, and a missing environment variable is not named. The status and the dashboard show file names without their directories, and the log has the paths.

**After the upgrade:** saving the config file now changes a running Cholla. Edit a copy if you want to prepare something.

## 0.11.1 - 2026-12-31

- **A request that waits at a linked gateway comes back as soon as a host here has a place for it.** Until now it stayed there for up to 20 seconds. When a big host was held and came back, most of the waiting requests stood in line at a small linked gateway while the big host had free places. Now your gateway asks for a request back when its turn has come here, and keeps the place for it meanwhile. The other side gives it back only if it has not started it, so nothing is answered twice. Both sides need this version. With an older one on the other side, up to three requests at a time come back every 5 seconds, now also while your own host is held.
- Only as many requests stand in line at a linked gateway as it has places for them. The rest waits here, where any place that comes free can take them. A more important request still joins the line there. An older version does not say how many places it has, so what your requests take there counts, and at least one.
- A free place here goes to the most important request, then to the one that came first, no matter whether it waits here or at a linked gateway. One that is on its way to or from the other side may begin a few seconds after a younger one of its rank.
- Linked gateways have a section of their own on the dashboard's Overview, "Peers", below the hosts. The hosts behind them stay among your own, now marked "via peer other-site", so that a gateway and one of its hosts may have the same name. The tables of endpoints call a linked gateway `peer` instead of `openai-compatible`.

## 0.11.0 - 2026-12-31

- **The dashboard shows the hosts behind a linked gateway like your own.** Each has its card, with its models, places, memory, version, load progress and last error, and a column on the Models page. A marker such as "via other-site" says where it is. The gateway keeps its own card with the places that you may use there. The operator of the other gateway has to allow it with `show_hosts: true` at the client whose key your gateway uses. It is off by default, since it shows names, hardware and error messages. Both sides need this version, and an older one does not start with the setting in its config. See [what the other side sees](docs/content/concepts/peers.md#hosts). Where requests go has not changed.
- A link in `dashboard.links` can go on the card of a host behind a linked gateway, with `endpoint: other-site/gpu-1`.
- An endpoint's card says so if it has `join_at_percent`.

## 0.10.3 - 2026-12-31

- **Hosts with nothing loaded can be loaded before they are needed.** Until now a host that was restarted, or had unloaded its model, got no work while a loaded one had a free place, even one with a lower priority. The same went for a linked gateway with an empty host. With `proxy.model_affinity.load_empty_at_percent: 50` Cholla has the model loaded there once the loaded hosts of the same or a higher priority are half full, or at the host's own `join_at_percent`. No chat waits for the load, no loaded model is replaced, and with little work the host stays empty. It is off unless you set it. See [Load an empty host before it is needed](docs/content/concepts/load-balancing.md#load-empty-hosts).
- A chat whose host is busy no longer moves to a host that is only about to load the model. It moves once that host says that it has the model loaded. Until now such chats tried a host that could not load it every few seconds, and lost their turn meanwhile.

## 0.10.2 - 2026-12-31

- When a Saguaro has no room to load a model, the status, the dashboard and the log say why in a sentence, also with newer versions that send a code such as `cards_in_use`. The log only said `blocked` until now.
- A request during which a Saguaro's engine crashed is not sent to another host, also when the newer versions say so only with the code `engine_crashed`. The same request might bring that host down, too.
- With many requests waiting for busy hosts, a free place is given out three to six times as fast. With 600 waiting and 20 hosts it took almost a tenth of a second each time. Who comes first has not changed.
- A key for a Saguaro that may not load models there no longer makes requests fail that another host can answer. The log warns about it, since the key needs `"manage": "load"`. The [Saguaro page](docs/content/integrations/backend/saguaro.md#key) says what the key must be allowed to do.

## 0.10.1 - 2026-12-31

- **Hosts that go down or come back are noticed sooner:**
  - A host whose port is closed gets no more requests after the first health check that finds it so, even with `offline_after`. A host that is only slow to answer still has as many tries as before. Windows also refuses connections when it is too busy, so a host with it may be out for a moment then.
  - A host that is back is used again within about two check intervals. Until now it could take up to a minute.
  - A host that had died without a word, such as a machine without power, was put back into use for a moment after a request had found it dead. That is over.
  - A host that is out for only a moment, for example because a tunnel to it reconnects, keeps its chats. They are answered elsewhere meanwhile and then go back, unless the host says that it was restarted or no longer has the model loaded, or a second health check in a row has failed.
  - Requests that were lost in an outage no longer count against the host once it is back. It gets all its requests again at once.
- A request that goes on from an answer kept by a Saguaro (`previous_response_id`) no longer goes to another host while that Saguaro's cards are reserved. The other host does not know the answer, so the client got the wrong error. Now it gets the Saguaro's own.
- **What a Saguaro says is read better:**
  - A model that has been at work for longer than its idle time no longer counts as about to be unloaded, so requests keep going to it.
  - How much of a chat a host still has is no longer overestimated when the chat went another way there. A chat without a known host goes where most of it can really be used.
  - The list of the chats that a host keeps is read again every 30 seconds. Until now it was only read when a chat was added or dropped there, so newer turns were missing. A chat that a host drops right after its turn may be noticed up to 30 seconds later than before.
- Two rare cases are gone in which a model was loaded a second time, on another host, or a request went to a host that was just loading something else:
  - The client left while a host was loading the model that it had asked for.
  - A host changed its model while new requests came in all the time.
- Two warnings in the log no longer ask for a change that you have made already. One was the hint to add a line to `model_aliases` for [a linked gateway's model with another name](docs/content/concepts/peers.md#other-name), the other the complaint that the ranking lists a model alias, for an alias that lists itself.

## 0.10.0 - 2026-12-31

**Before you upgrade:**

- **A linked gateway has one of your models under another name?** If it offers yours only as an alias, it is no longer asked for that model, and other hosts have to do the work. The log warns once, and the Models page says "name used here". List both names, yours first, in `config.yaml` and restart: `model_aliases: {your-name: [your-name, its-name]}`. The log gives the line to write. It works on 0.9.1 too, so you can add it before the upgrade. With a ranking file, put both names on one level too. The other gateway does not have to change. See [the same model under another name](docs/content/concepts/peers.md#other-name).
- **An alias with `*` in your ranking file?** One like `claude-*` now also answers for the models of a linked gateway whose names it covers. A request for such a model then gets the alias's task, and the model is gone from your list. To keep it, put the model in the ranking.
- **A client has a `max_rank` below 5?** With a Saguaro or a linked gateway among the endpoints, or with `rank_header` set, hosts not entered with `type: saguaro` are now told `low` as well as the number, also when the client claims nothing. Until now they were told `normal`. Some run `low` only while they have nothing else to do, so it may wait long there. Give the client `max_rank: 5` or more if it must not.
- With a Saguaro or a linked gateway, requests of a client with `max_rank` must have a plain JSON body, now also with `body_field: ""`. Others are refused.
- **A task that sets `priority` or `rank`** for its requests makes the ranking file invalid if you have a Saguaro or a linked gateway, now also with `body_field: ""`. Take the setting out before the upgrade, or Cholla does not start.

**New and changed:**

- **Requests page:** the dashboard has a new page, with the same data in `/internal/stats/requests`. It shows what every request is doing, the last ones that ended, the time and tokens a turn takes by model, host and task, and an estimate of how long the next one will take. Times that may include waiting inside a host are marked and left out of its speed. A client's key shows only its own requests.
- **Models page:** the dashboard's Models page now sets every model against every host: loaded, with its free places, installed, loading or not there, and why requests do not get it there. Below it is what each host lists, its filter and the clients that may use it. The data is in `/internal/status/models?catalogue=true`. A client's key shows only its own hosts and models, and nothing that a filter keeps away.
- **Queue counters:** the Requests page and `/internal/stats/queue` count the requests that were refused, and those given up while they waited, since the start and per client.
- **Versions:** Cholla introduces itself by its own name and number, with the Olla version it is based on. They are in the log, in `/version`, in `/internal/status` and on the dashboard.
- **Versions of others:** the dashboard shows the version of linked gateways and of each Saguaro, and warns when the first two numbers of a linked gateway's version differ from its own, such as 0.10 and 0.9. They keep working together all the same.
- **Priority 9** goes ahead of requests that only waited their way up. Keep it for the few requests that somebody is waiting for, such as a voice assistant's.
- **Waiting at a linked gateway:** a request that has no place at your own hosts now waits in the linked gateway's queue, by its rank there, instead of only at home, where others always got the free place first. After at most 20 seconds it comes back, with nothing begun, and is handed over again if there is still no place at home.
  - Both gateways need 0.10.0 and the queue. With an older one, requests wait at home as before.
  - A proxy between the two must allow an answer to take 20 seconds plus the time a host needs to begin.
  - A waiting request counts for its client's `max_concurrent`, and its body is sent again each time.
  - If the connection breaks during the wait, the client gets a `502` that says so, because a host may have begun.
  - See [the queue with peers](docs/content/concepts/queueing.md#with-peers).
- A linked gateway's own limits (too many requests, or a request that is too large) no longer end a request here while another host could take it, nor make the gateway look unhealthy.
- Which model a host loads next goes by priority, also between hosts that have joined by `join_at_percent`.
- **Your own names count:** a task, alias or model of a linked gateway can no longer stop your ranking file from loading, nor answer for a name that means something at your side. The log says once which names are left out, and the Models page shows it. See [Peers](docs/content/concepts/peers.md#names).
- An alias with `*` now also covers models that only a linked gateway has. To use such a model by its name, put it in the ranking.
- **`max_rank` holds at every host.** Once a linked gateway was configured, a client with `max_rank: 2` could reach hosts that know only `low`, `normal` and `high` as `normal`. Every known rank header and body field is now held to the limit without any setting.
- **An endpoint's own `headers` win** over what a client sends and what Cholla makes of it. If they set a rank, that endpoint is told no other.
- When a Saguaro will not switch models for a request (`409`), another host that has the model gets it. Without one, the client is told at once. The same goes for one whose cards are reserved for a while (`cards_held`), though a client may wait for that one in the queue. A `409` to a request for unloading a model, or to one that goes on from an earlier answer, goes to the client.
- A model that a host no longer lists disappears from the model lists and is no longer looked for there. A Saguaro that has only unloaded its model, or is just loading it, keeps it.
- When a host changed its model twice within two seconds, the gateway could take the wrong one for loaded, for half a minute or, on a busy host, much longer. Linked gateways were told the same, so chats stayed on a full host instead of moving to the other gateway. Now what the host reports counts from its next report on. The model it no longer has can still count as loaded too, until one more report on an idle host, and up to 15 minutes while requests run there.
- The log warns when `join_at_percent` cannot work, because a host does not report what it has loaded.
- **Security:** a request with very deeply nested JSON could end the whole process. It now gets an error 400 that says why.
- **Security:** anyone who could reach the gateway could fill its memory without a key, by sending large requests to paths such as `/internal/health`. Paths that need no body now refuse one over 8 KB, and a request that is refused is read to its end only on the paths for models, after its key was accepted.
- `make release-cholla` checks and builds a release.

For programs that read `/version`: `name` is now `Cholla`, and `version` has no `v` in front. Headers and paths have not changed.

## 0.9.1 - 2026-12-30

- A request that an older Saguaro may have begun is not sent a second time.
- Linked gateways ask for shorter waits when a proxy between them cuts long ones off.
- Requests go to hosts with their length instead of in chunks, for servers that need that.
- A report from a linked gateway only counts as new when something in it has changed.

## 0.9.0 - 2026-12-30

The first version with a number, based on Olla 0.2.0.

- **`join_at_percent` per host:** a host gets new chats only once the hosts before it are filled to this share. A host in this rule has to report what it has loaded, or the setting has no effect there.
- **`return_to_priority` per host:** decides whether chats go back to a preferred host once there is room again.
- Linked gateways tell each other about changes at once, instead of being asked every few seconds.
- A host that is still loading its model no longer turns requests away. Another host answers them.
- Fixes from an independent review of priorities, waiting requests and chats that stay with their host.
