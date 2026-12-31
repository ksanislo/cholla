---
title: Versions and Releases
description: How Cholla's version numbers work, where to see which version is in use, and how to build a release.
keywords: cholla version, release, changelog, version number, linked gateways
---

# Versions and Releases

Cholla has version numbers of its own, apart from those of Olla, which it is based on. What is new in each is in the [changelog](https://github.com/ksanislo/cholla/blob/HEAD/CHANGELOG.md).

## The numbers

A version is `MAJOR.MINOR.PATCH`, such as `0.9.1`. The last number goes up for fixes, the middle one for new features, and the first one for changes that need work when you upgrade.

| Version | Means |
|---|---|
| `0.9.0` | Built from exactly this release |
| `0.9.0+5.g1a2b3c4` | Five commits after it, at commit `1a2b3c4` |
| `0.9.0-dirty`, `0.9.0+5.g1a2b3c4-dirty` | The same with changes that were not committed |
| `0.0.0-dev+1a2b3c4` | Built from a checkout without Cholla's tags, or with a plain `go build` |

The number comes from the nearest git tag that begins with `cholla-v`. Tags such as `v0.2.0` are Olla's and do not count. A shallow clone has no tags; `git fetch --tags --unshallow` gets them. `make version` shows what a build would be called.

## Which version is running

| Where | What |
|---|---|
| `olla -version`, and the banner at the start | Cholla's version and the Olla version it is based on |
| First line of the log | `version`, `commit` and `based_on` |
| [`GET /version`](../api-reference/system.md#get-version) | The same, for programs |
| [`GET /internal/status`](../api-reference/system.md#get-internalstatus) | `system.version`, `system.commit`, `system.based_on` |
| [Dashboard](../configuration/dashboard.md) | In the header and at the foot of the page |

The dashboard also shows the version of every [linked gateway](../concepts/peers.md#different-versions) and Saguaro that reports one. It warns when a linked gateway's first two numbers differ from its own. Gateways never refuse to work together because of that.

Where [client keys](../configuration/clients.md) are required, `/version` needs one too, except from where the dashboard may be opened. The versions of other hosts are not shown to clients.

## Making a release

1. In `CHANGELOG.md`, change the heading `## Unreleased` to `## 0.9.1 - <date>` and commit.
2. Run `make release-cholla V=0.9.1`.

It stops unless everything is committed, the changelog has an entry for the version, and the tag does not exist yet. Then it runs `make ready` and `make ci-web`, and builds archives for Linux (amd64 and arm64) and macOS (arm64) with a file of checksums and the release notes into `dist/`. It does not tag, push or publish, and ends with the commands that do.

The end-to-end checks are separate, because they take longer: `python3 test/scripts/fleet/test-fleet.py <binary>`.

The workflow `release.yml` publishes Olla's images and releases. It runs only for tags that begin with `v`, so not for `cholla-v` tags.
