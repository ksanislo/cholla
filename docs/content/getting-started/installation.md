---
title: Installation Guide - Cholla
description: Build Cholla from source, use a release archive, or build a container image of your own.
keywords: cholla installation, llm gateway install, build from source, release archive, docker
---

# Installation

Get Cholla running on your system. The binary is called `olla`, and so are its settings; see [the names](../index.md).

## Requirements

- **Operating System**: Linux or macOS. Release archives are built for Linux (amd64, arm64) and macOS (arm64). Other systems have to build from source.
- **To build**: git, make, Go 1.27 and [Bun](https://bun.sh) 1.3.5 or later
- **Network**: access to the LLM hosts you want to put behind it

## Installation Methods

=== "As a Service"

    On Linux with systemd, for a gateway that others depend on. This also does all later upgrades, see [Installing and upgrading as a service](upgrading.md):

    ```bash
    curl -fsSL https://github.com/ksanislo/cholla/releases/latest/download/deploy.sh | sudo bash -s -- install
    ```

    Needs a full release from 0.17.0 on. For a beta see [A beta or a release candidate](upgrading.md#beta), and if a Cholla runs on the machine already, [Taking over an installation from before](upgrading.md#take-over).

=== "From Source"

    ```bash
    git clone https://github.com/ksanislo/cholla.git
    cd cholla
    make build-release
    ./bin/olla --version
    ```

    The binary is at `./bin/olla`. Run it from the repository folder: it reads its backend profiles from `config/profiles/`.

=== "Release Archive"

    `make release-cholla` builds `cholla-X.Y.Z-OS-ARCH.tar.gz`, for example `cholla-0.17.0-linux-amd64.tar.gz`. Each holds the binary, the default settings and the profiles. Where a [release](https://github.com/ksanislo/cholla/releases) has such an archive attached:

    ```bash
    tar -xzf cholla-0.17.0-linux-amd64.tar.gz
    cd cholla-0.17.0-linux-amd64
    ./cholla --version
    ```

    If it has none, build from source.

=== "Docker"

    There are no published images of Cholla. You can build one:

    ```bash
    make docker-build-local          # amd64
    make docker-build-local-arm64    # arm64
    ```

    The tag it prints is `ghcr.io/thushan/olla:local-amd64` (or `-arm64`). The name is Olla's, but the image is your own build and is not pushed anywhere.

    ```bash
    docker run -t --name cholla -p 40114:40114 ghcr.io/thushan/olla:local-amd64
    ```

Olla's own install script, the images at `ghcr.io/thushan/olla:latest` and `go install github.com/thushan/olla@latest` all belong to Olla. `go install` cannot be used for Cholla, because the module keeps Olla's path.

## Verification

```bash
# Check version
./bin/olla --version

# Run with your settings
./bin/olla --config config.yaml

# Check health endpoint
curl http://localhost:40114/internal/health
```

`--version` shows Cholla's [version](../about/versions.md) and the Olla version it is based on.

## Command-line Flags

Olla exposes a deliberately small set of CLI flags. Configuration belongs in the YAML file or environment variables (see [Configuration Reference](../configuration/reference.md)).

| Flag | Description |
|---|---|
| `--version` | Print version, build commit, and Go runtime, then exit. Equivalent to `OLLA_SHOW_VERSION=true`. |
| `--profile` | Start a pprof profiling server on `localhost:19841` (visit `/debug/pprof/`). Equivalent to `OLLA_ENABLE_PROFILER=true`. Note: this is the profiling flag, not a port flag. There is no `-p`/`--port` flag; set the port in your config or via `OLLA_SERVER_PORT`. |
| `-c`, `--config <path>` | Path to a YAML config file. See below for what is read without it. |
| `--validate-config` | Validate `config.yaml`, `models.yaml` and all provider profiles, print a report, then exit without starting the server. See [Validating configuration](#validating-configuration) below. |

`-h` / `--help` is provided automatically by Go's flag package and prints the list above. Without `-c`/`--config`, Olla reads the file named by `OLLA_CONFIG_FILE`. Without that, it reads the first of `config/config.local.yaml`, `config/config.yaml`, `config.yaml` and `default.yaml` that exists in the current folder, and otherwise uses the built-in defaults.

## Validating configuration

Run `olla --validate-config` to check `config.yaml`, `config/models.yaml` and every provider profile in `config/profiles/` without starting the server. It loads each source the same way the running server does and prints one line per source:

```text
Olla Configuration Validation
==============================
[OK]   config.yaml  loaded from config/config.local.yaml
[OK]   models.yaml  loaded from config/models.yaml
[OK]   profiles     11 profile(s) loaded

Result: PASS - all configuration files are valid
```

A source that fails to parse or a `models.yaml` candidate that's found but unusable is reported as `[FAIL]` or `[WARN]` with detail, for example:

```text
[FAIL] config.yaml  failed to parse config.yaml: yaml: line 1: did not find expected ',' or ']'
[WARN] models.yaml  using embedded defaults (1 issue(s))
         - models.yaml: yaml: line 3: found unknown escape character
```

Exit code is `0` only when every file is clean, `1` otherwise. This is deliberately stricter than a running server, which warns and falls back to defaults for a broken `models.yaml` or profile rather than refusing to start - `--validate-config` exists to catch that ahead of time. Use it in CI or as a pre-restart check before rolling out a config change.

Unknown keys in `config.yaml` (typos, or keys Olla does not read) do not affect the result or exit code. They are listed after the per-source lines so they are easy to spot:

```text
Ignored keys in config/config.yaml (2) - not read by Olla, no effect on the result:
         - proxy.engnie (line 12)
         - server.rate_limit (line 20)
```

Each key is listed once, and at most 100 are shown, followed by `and N more` when there are others. The same keys are logged as a single WARN line when the server starts, capped the same way. Only the main config is checked, not `models.yaml` or profiles. Top-level keys starting with `x-` are skipped, so they can hold YAML anchors.

## Next Steps

- [Quick Start Guide](quickstart.md) - Get your first proxy running
- [Configuration Reference](../configuration/reference.md) - Understand all configuration options
- [Architecture Overview](../development/architecture.md) - Learn how Olla works

## Troubleshooting

### Common Issues

**Permission denied**
: On Linux/macOS, ensure the binary has execute permissions: `chmod +x olla`

**Port already in use**
: Change the port in your YAML config file (`server.port`) or via the `OLLA_SERVER_PORT` environment variable. There is no `--port` CLI flag.

**Config file not found**
: Specify the config file path with `--config /path/to/config.yaml`

For more help, check the [troubleshooting guide](../development/contributing.md#troubleshooting) or compare with [Olla's issues](https://github.com/thushan/olla/issues) if the fault is in what Cholla took over from Olla.