# Changelog

What is new in each version of Cholla. The numbers are explained in [Versions and releases](docs/content/about/versions.md). For Olla, which Cholla is based on, see its [release notes](docs/content/about/release-notes.md).

## Unreleased

- **Versions:** Cholla has its own version numbers and introduces itself by its own name, with the Olla version it is based on. The number is in the log, in `/version`, in `/internal/status` and on the dashboard.
- **Versions of others:** the dashboard shows the version of linked gateways and of each Saguaro, and warns when a linked gateway is from another release. They keep working together all the same.
- **Request statistics:** a new page and `/internal/stats/requests` show what every request is doing, what turns take by model, host and task, and an estimate of how long the next one will take. A client's key shows only its own requests.
- Requests of priority 9 go ahead of those that only came that far by waiting.
- Which model a host loads next goes by priority, also between hosts that share a `join_at_percent` rule.
- A log warning when `join_at_percent` cannot work because a host does not report what it has loaded.
- Deeply nested JSON is refused, where it could bring the gateway down.
- A request that is refused while its client leaves is counted as an error.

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
