# Changelog

What is new in each version of Cholla. The numbers are explained in [Versions and releases](docs/content/about/versions.md). For Olla, which Cholla is based on, see its [release notes](docs/content/about/release-notes.md).

## Unreleased

- **Your own names count:** a task, alias or model of a linked gateway can no longer stop your ranking file from loading, nor answer for a name that means something at your side. The log says once which names are left out. See [Peers](docs/content/concepts/peers.md#names).
- **Check before you upgrade:** if a linked gateway has one of your models under another name and offers yours only as an alias, it stops helping with that model until you list both names under `model_aliases`. The log gives the line. See [the same model under another name](docs/content/concepts/peers.md#other-name).
- An alias with `*` now also covers models that only a linked gateway has. To use such a model by its name, put it in the ranking.
- When a Saguaro will not switch models for a request (`409`), another host that has the model gets it.
- A model that a host no longer lists disappears from the model lists and is no longer looked for there. A Saguaro that has only unloaded its model keeps it.
- **`max_rank` holds at every host.** Once a linked gateway was configured, a client with `max_rank: 2` could reach hosts that know only `low`, `normal` and `high` as `normal`. Every known rank header and body field is now held to the limit without any setting. With a Saguaro or a linked gateway the body is checked even with `body_field: ""`, and refused if it cannot be. Below a limit of 5 such hosts are told `low`, also with `rank_header` set.
- **An endpoint's own `headers` win** over what a client sends and what Cholla makes of it. If they set a rank, that endpoint is told no other.

## 0.10.0 - 2026-12-30

- **Requests page:** the dashboard has a new page, with the same data in `/internal/stats/requests`. It shows what every request is doing, the last ones that ended, the time and tokens a turn takes by model, host and task, and an estimate of how long the next one will take. Times that may include waiting inside a host are marked and left out of its speed. A client's key shows only its own requests.
- **Versions:** Cholla introduces itself by its own name and number, with the Olla version it is based on. They are in the log, in `/version`, in `/internal/status` and on the dashboard.
- **Versions of others:** the dashboard shows the version of linked gateways and of each Saguaro, and warns when a linked gateway is from another release. They keep working together all the same.
- **Priority 9** goes ahead of requests that only waited their way up. Keep it for the few requests that somebody is waiting for, such as a voice assistant's.
- Which model a host loads next goes by priority, also between hosts that have joined by `join_at_percent`.
- The log warns when `join_at_percent` cannot work, because a host does not report what it has loaded.
- **Security:** a request with very deeply nested JSON could end the whole process. It now gets an error 400 that says why.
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
