<div align="center">
    <img src="web/dashboard/src/assets/logo/cholla.svg" width="160" alt="Cholla, a teddy bear cholla cactus" />

# Cholla

**One address for all the machines that run your local LLMs.**
</div>

Cholla is a gateway that sits in front of your own LLM hosts, such as Saguaro, llama.cpp, vLLM, Ollama or LM Studio. Programs talk to one address with the OpenAI or Anthropic API, and Cholla picks the host.

It is a fork of [Olla](https://github.com/thushan/olla) by [Thushan Fernando](https://github.com/thushan) ([TensorFoundry](https://tensorfoundry.io)). Olla provides the proxy engines, load balancing, health checks, model discovery, API translation and the dashboard that Cholla is built on. Cholla adds what a small fleet of home or lab machines needs when several people, programs and agents share it.

## What Cholla adds

| Feature | Read more |
|---|---|
| A key for every client, each with its own hosts, limits and priority | [Clients](docs/content/configuration/clients.md) |
| "This model or a better one": a ranking file, tasks, and model names that programs have built in | [Model ranking](docs/content/concepts/model-ranking.md) |
| Requests wait for a free place, in order of priority, instead of piling up on a busy host | [Queueing](docs/content/concepts/queueing.md) |
| Chats stay with the host that has them in its cache, and move on when that costs too much | [Sticky sessions](docs/content/concepts/sticky-sessions.md) |
| Two gateways can share their hosts | [Peers](docs/content/concepts/peers.md) |
| Places, contexts and models come from the host itself, best with Saguaro | [Saguaro](docs/content/integrations/backend/saguaro.md) |
| Hosts can join only when the others fill up, or be held for other work | [Load balancing](docs/content/concepts/load-balancing.md) |
| Hosts that go down or come back are noticed quickly | [Health checking](docs/content/concepts/health-checking.md) |
| What every request is doing, how long turns take, and an estimate for the next one | [Request statistics](docs/content/concepts/request-statistics.md) |
| A dashboard of the whole fleet, with every model against every host | [Dashboard](docs/content/configuration/dashboard.md) |
| Can stand in for llama-swap in front of small home services | [Home machine](docs/content/configuration/home-machine.md) |

[CHANGELOG.md](CHANGELOG.md) says what is new in each version. Cholla has [version numbers](docs/content/about/versions.md) of its own.

## Quick start

You need git, make, Go 1.27 and [Bun](https://bun.sh) 1.3.5 or later (for the dashboard).

```bash
git clone https://github.com/ksanislo/cholla.git
cd cholla
make build-release      # writes ./bin/olla
```

Write a `my-config.yaml` that lists your hosts:

```yaml
discovery:
  type: "static"
  static:
    endpoints:
      - url: "http://localhost:11434"
        name: "local-ollama"
        type: "ollama"
        priority: 100
```

Start it from the repository folder, where it finds its backend profiles in `config/profiles/`:

```bash
./bin/olla --config my-config.yaml
```

Then, with a model that your host has:

```bash
curl http://localhost:40114/olla/proxy/v1/models

curl http://localhost:40114/olla/proxy/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model": "llama3.2", "messages": [{"role": "user", "content": "Hello"}]}'
```

The dashboard is at <http://localhost:40114/>. By default Cholla listens on `localhost` only and asks for no key. Before you let others reach it, [give each client a key](docs/content/configuration/clients.md).

**Release archives.** `make release-cholla` builds `cholla-X.Y.Z-OS-ARCH.tar.gz` for `linux-amd64`, `linux-arm64` and `darwin-arm64`. Where a [release](https://github.com/ksanislo/cholla/releases) has such an archive attached, unpack it and run `./cholla --config my-config.yaml` inside its folder. Otherwise build from source as above.

**As a service.** On Linux with systemd, `deploy.sh` from a release installs Cholla, and later tests each upgrade beside the live one before it goes live: see [Installing and upgrading as a service](docs/content/getting-started/upgrading.md).

**Not available for Cholla:** container images and `go install`. Those named in Olla's material install Olla, without the additions above.

**Names.** The binary, the headers (`X-Olla-*`), the paths (`/olla/...`) and the environment variables (`OLLA_*`) keep Olla's names on purpose, so that clients and linked gateways go on working. Most of the documentation calls the program Olla for the same reason.

## Documentation

It is in this repository. Olla's hosted site describes Olla only.

- [Overview](docs/content/index.md)
- [Installation](docs/content/getting-started/installation.md) and [quick start](docs/content/getting-started/quickstart.md)
- [Configuration](docs/content/configuration/overview.md) and [every setting](docs/content/configuration/reference.md)
- [Concepts](docs/content/concepts/overview.md)
- [Backends and clients](docs/content/integrations/overview.md)
- [API reference](docs/content/api-reference/overview.md)
- [Development](docs/content/development/overview.md)

## Status

In daily use by its author, and changing quickly.

## Licence and credit

Apache License 2.0, see [LICENSE](LICENSE). Olla is by Thushan Fernando and TensorFoundry; its [readme](https://github.com/thushan/olla#readme) lists its own credits, its AI disclosure and its dependencies.
