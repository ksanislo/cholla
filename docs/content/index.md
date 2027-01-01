---
title: Cholla - A Gateway for Your Own LLM Hosts
description: Cholla is a gateway in front of your own LLM hosts, a fork of Olla. One address, priorities, queueing, sticky chats, linked gateways and a dashboard.
keywords: llm gateway, llm proxy, saguaro, llama.cpp, ollama, vllm, load balancer, queueing, sticky sessions
---

# Cholla

Cholla is a gateway in front of your own LLM hosts. Programs talk to one address with the OpenAI or Anthropic API, and Cholla picks the host.

It is a fork of [Olla](https://github.com/thushan/olla) by [Thushan Fernando](https://github.com/thushan) ([TensorFoundry](https://tensorfoundry.io)). Start with [Olla's site](https://thushan.github.io/olla/) if you want the original. The pages here describe Cholla.

!!! info "Why the pages say Olla"
    The binary (`olla`), the response headers (`X-Olla-*`), the paths (`/olla/...`) and the environment variables (`OLLA_*`) keep their names on purpose, so that clients and linked gateways go on working. Most pages also call the program Olla. They mean Cholla.

## What Cholla adds to Olla

- [A key for every client](configuration/clients.md), with its own hosts, limits and priority
- [Model ranking and tasks](concepts/model-ranking.md): "this model or a better one"
- [A queue](concepts/queueing.md) by priority, when the hosts are full
- [Sticky chats](concepts/sticky-sessions.md) that move on when waiting costs too much
- [Linked gateways](concepts/peers.md) that share their hosts
- [Saguaro](integrations/backend/saguaro.md): places, contexts and models come from the host
- [Request statistics](concepts/request-statistics.md) and estimates
- [Dashboard](configuration/dashboard.md) pages for the hosts, every model on every host, and every request
- [Replacing llama-swap](configuration/home-machine.md) in front of small home services

The [changelog](https://github.com/ksanislo/cholla/blob/HEAD/CHANGELOG.md) says what is new in each [version](about/versions.md).

!!! info "Local-First"
    Cholla is built for self-hosted inference. Hosted APIs are not a first-class use case: health checks, rate limits and model unification are not guaranteed for them. See [Remote Backend Auth (Experimental)](configuration/endpoint-auth-remote.md).

## Start

[Install it](getting-started/installation.md), then follow the [quick start](getting-started/quickstart.md). There are no container images of Cholla; those of Olla, and its install script, install Olla.

## Core Concepts

Understand these key concepts to get the most from Olla:

- **[Proxy Engines](concepts/proxy-engines.md)** - Choose between Sherpa (simple) or Olla (high-performance) engines
- **[Proxy Profiles](concepts/proxy-profiles.md)** - Learn about different proxy behaviours for streaming or buffering
- **[Load Balancing](concepts/load-balancing.md)** - Distribute requests across multiple endpoints
- **[Model Routing](concepts/model-routing.md)** - Different ways Olla routes traffic based on model availability & health
- **[Model Unification](concepts/model-unification.md)** - Single catalogue of models across all your backends
- **[Health Checking](concepts/health-checking.md)** - Automatic endpoint monitoring and intelligent failover
- **[Profile System](concepts/profile-system.md)** - Customise backend behaviour without writing code

---

## Response Headers

Cholla provides detailed response headers for observability:

| Header | Description |
|--------|-------------|
| `X-Olla-Endpoint` | Backend endpoint name |
| `X-Olla-Model` | Model used for the request |
| `X-Olla-Backend-Type` | Backend type (ollama/openai/openai-compatible/lm-studio/llamacpp/vllm/vllm-mlx/sglang/lemonade/lmdeploy/docker-model-runner/omlx/rapid-mlx/text-embeddings-inference) |
| `X-Olla-Request-ID` | Unique request identifier |
| `X-Olla-Response-Time` | Total processing time |

The [API reference](api-reference/overview.md#response-headers) lists them all.

## Next Steps

- [Installation Guide](getting-started/installation.md)
- [Quick Start](getting-started/quickstart.md)
- [Architecture Overview](development/architecture.md)
- [Configuration Reference](configuration/reference.md)
