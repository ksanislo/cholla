# Changelog

What is new in each version of Cholla. The numbers are explained in [Versions and releases](docs/content/about/versions.md). For Olla, which Cholla is based on, see its [release notes](docs/content/about/release-notes.md).

## 0.10.0 - 2026-12-30

- **Requests page:** the dashboard has a new page, with the same data in `/internal/stats/requests`. It shows what every request is doing, the last ones that ended, the time and tokens a turn takes by model, host and task, and an estimate of how long the next one will take. Times that may include waiting inside a host are marked and left out of its speed. A client's key shows only its own requests.
- **Models page:** the dashboard's Models page now sets every model against every host: loaded, with its free places, installed, loading or not there, and why requests are kept away from it. Below it is what each host lists, its filter and the clients that may use it. The data is in `/internal/status/models?catalogue=true`. A client's key shows only its own hosts and models, and nothing that a filter keeps away.
- **Queue counters:** the Requests page and `/internal/stats/queue` count the requests that were refused, and those given up while they waited, since the start and per client.
- **Versions:** Cholla introduces itself by its own name and number, with the Olla version it is based on. They are in the log, in `/version`, in `/internal/status` and on the dashboard.
- **Versions of others:** the dashboard shows the version of linked gateways and of each Saguaro, and warns when a linked gateway is from another release. They keep working together all the same.
- **Priority 9** goes ahead of requests that only waited their way up. Keep it for the few requests that somebody is waiting for, such as a voice assistant's.
- Which model a host loads next goes by priority, also between hosts that have joined by `join_at_percent`.
- When a host changed its model twice within two seconds, the gateway could take the wrong one for loaded, for half a minute or, on a busy host, much longer. Linked gateways were told the same, so chats stayed on a full host instead of moving to the other gateway. Now what the host reports counts from its next report on. The model it no longer has can still count as loaded too, until one more report on an idle host, and up to 15 minutes while requests run there.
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
