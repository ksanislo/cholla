# CLAUDE.md

> Single source of truth for agent guidance. `AGENTS.md` is a symlink to this file - edit here only.

## Overview
Olla is a high-performance proxy and load balancer for LLM infrastructure, written in Go. It routes requests across local inference nodes (Ollama, LM Studio, LiteLLM, vLLM, vLLM-MLX, Rapid-MLX, Saguaro, SGLang, llama.cpp, Lemonade, LMDeploy, Docker Model Runner, Text Embeddings Inference, and OpenAI-compatible endpoints). The Anthropic Messages API is supported via passthrough or translation.

Two proxy engines: **Sherpa** (simple, maintenance-mode) and **Olla** (high-performance, where all new engine work goes). Olla is local-only - hosted API providers (Groq, Gemini, etc.) are out of scope.

Full documentation: https://thushan.github.io/olla/

## Commands
```bash
make ready           # Pre-commit gate: test-short + test-race + fmt + vet + lint + align
make ready-tools     # Tools only: fmt + vet + lint + align
make ci-web          # Frontend gate: vitest + svelte-check + font integrity
make test            # All tests          make test-race   # With race detection
make test-stress     # Stress tests       make bench        # All benchmarks
make build           # Optimised binary   make build-local  # Fast build to ./build/olla
make run             # Run                make run-debug    # Run with debug logging
make docker-build-local        # Build amd64 image locally (no goreleaser)
make docker-build-local-arm64  # Build ARM64 image locally (no goreleaser)
make release-cholla V=0.9.1-beta.1  # Check and build into dist/; tags and publishes nothing. -rc.N next, and the release only on the rc's commit
make ci              # Full CI pipeline locally
make help            # All targets
```
Always run `make ready` before reporting work complete or committing. `make ready` is Go-only, so also run `make ci-web` when anything under `web/` changed - CI runs it and it catches what `make ready` cannot (svelte-check type errors, frontend test failures).

Specific test patterns:
```bash
go test -v ./internal/adapter/proxy -run TestAllProxies   # or TestSherpa / TestOlla
```

## Project Structure
Hexagonal architecture - domain (`internal/core`) → infrastructure (`internal/adapter`) → application (`internal/app`):

- `main.go` - entry point
- `config.yaml` - default config; `config/config.local.yaml` - user overrides (gitignored)
- `config/profiles/*.yaml` - one profile per backend type (ollama, vllm, vllm-mlx, rapid-mlx, saguaro, sglang, llamacpp, lemonade, litellm, lmdeploy, dmr, text-embeddings-inference, openai-compatible). `type: "openai"` aliases `openai-compatible`.
- `config/models.yaml` - model configuration
- `internal/core/` - domain layer: `domain/` (entities), `ports/` (interfaces), `constants/`
- `internal/adapter/` - infrastructure: `balancer/`, `health/`, `resilience/` (circuit breaker), `proxy/` (`sherpa/`, `olla/`, shared `core/`), `registry/`, `translator/` (OpenAI ↔ provider), `unifier/`, `stats/`, `security/`, `discovery/`, `inspector/`, `metrics/`, `history/`, `converter/`, `filter/`
- `internal/app/` - `handlers/` (HTTP), `middleware/`, `services/`
- `internal/` (other) - `config/`, `router/`, `logger/`, `version/`, `integration/`, `env/`, `util/`
- `pkg/` - reusable: `container/` (DI), `eventbus/` (pub/sub), `pool/` (object pooling), `format/`, `nerdstats/`, `profiler/`
- `test/cmd/ollamock/` - multi-protocol mock backend with fault injection; `test/cmd/mockbackend/` - minimal auth-test backend
- `test/validate/` - `/olla-validate` harness configs; `test/scripts/` - e2e scenarios (auth, load, logic, platform, security, streaming)

### Key Files
- `internal/app/handlers/server_routes.go` - route registration & API setup
- `internal/app/handlers/handler_proxy.go` - request routing logic
- `internal/app/handlers/handler_translation.go` - translation handler with passthrough logic
- `internal/adapter/proxy/{sherpa,olla}/service.go` - proxy engine implementations
- `internal/adapter/translator/` - translation layer; `types.go` (PassthroughCapable interface), `anthropic/` (impl)
- `internal/adapter/stats/translator_collector.go` - translator metrics collector
- `internal/adapter/balancer/sticky.go` - sticky session wrapper
- `internal/core/constants/translator.go` - TranslatorMode and FallbackReason constants
- `internal/core/ports/stats.go` - StatsCollector interface (incl. translator tracking)
- `internal/core/domain/profile_config.go` - AnthropicSupportConfig for backend profiles
- `internal/version/version.go` - build-time version info
- `test/scripts/logic/test-model-routing.sh` - routing & header tests

## API Endpoints
**Internal** (`/internal/...`): `health`, `status`, `status/endpoints`, `status/models`, `stats/models`, `stats/translators`, `stats/sticky` (`{"enabled":false}` when off), `stats/queue`, `stats/requests` (`?recent=`), `stats/history` (`?from=&step=&by=`, operator only), `process`. Plus `/version`.

**Peers**: `/olla/fleet` (GET) reports this Olla's own hosts (loaded models, free slots) to another Olla; 503 when nothing is usable.

**Capacity**: `/olla/places` (GET) tells a client how many requests it can run at once, and whether a held host is drained.

**Without a prefix** (`server.root_routes`, off by default): `/v1/{chat/completions,completions,embeddings,models,messages}` and `/health`.

**Unified models**: `/olla/models` (listing with filtering), `/olla/models/{id}` (by ID or alias).

**Proxy**: `/olla/proxy/` (POST), `/olla/proxy/v1/models` (GET, OpenAI-compatible).

**Provider prefixes** (profile-driven, see `server_routes.go`): `/olla/{ollama,vllm,vllm-mlx,rapid-mlx,saguaro,sglang,lmdeploy,llamacpp,lemonade,litellm,dmr,tei,text-embeddings-inference}/`, `/olla/lmstudio/` (+ `lm-studio`, `lm_studio` aliases), `/olla/openai/` and `/olla/openai-compatible/` (both served by `openai-compatible.yaml`).

**Translator** (dynamically registered): `/olla/anthropic/v1/messages` (POST, passthrough + translation), `/olla/anthropic/v1/models` (GET), `/olla/anthropic/v1/messages/count_tokens` (POST).

## Response Headers
`X-Olla-Endpoint` (backend name), `X-Olla-Model`, `X-Olla-Backend-Type` (ollama, lm-studio, litellm, vllm, vllm-mlx, rapid-mlx, sglang, llamacpp, lmdeploy, lemonade, openai, openai-compatible, docker-model-runner, omlx, saguaro, text-embeddings-inference), `X-Olla-Request-ID`, `X-Olla-Response-Time`, `X-Olla-Mode` (`passthrough` or absent for translation), `X-Olla-Routing-{Strategy,Decision,Reason}`, `X-Olla-Rank` (rank routing only), `X-Olla-Queue-Time` (only after waiting), `X-Olla-Sticky-Session` (hit/miss/repin/disabled), `X-Olla-Sticky-Key-Source`, `X-Olla-Session-ID`, `X-Olla-Degraded` (`min=<tier> got=<tier>`, only when below the requested quality).

## Architecture Notes
- **Translator layer** - API format translation (e.g. OpenAI ↔ Anthropic) with passthrough optimisation. **Passthrough mode**: when a backend natively supports the Anthropic Messages API (vLLM, vLLM-MLX, Rapid-MLX, SGLang, LMDeploy, llama.cpp, LM Studio, Ollama, oMLX, Docker Model Runner, Saguaro), requests bypass translation entirely.
- **Translator metrics** - thread-safe per-translator stats (passthrough/translation rates, fallback reasons, latency, streaming breakdown) in `stats/translator_collector.go`.
- **Sticky sessions** - optional decorator on the endpoint selector that pins multi-turn conversations to the backend that handled the first turn, maximising KV-cache reuse. 64-bit FNV-1a hashed keys, TTL + LRU bounded, purged once a second health check in a row has failed (`domain/outage.go`) (`balancer/sticky.go`).
- **Peers** - an endpoint with `peer: true` is another Olla. It is ranked per model from its `/olla/fleet` report (`balancer/fleet.go`), never receives a request that already came through an Olla, and marks refusals no host saw with `X-Olla-Unserved` so the caller may retry. A request without any place here is handed to a peer's queue (`joinLine` in `balancer/admission.go`, header `X-Olla-Peer-Wait`, `Place.Line`), one per place there (`lineIsLong`). When its turn has come here, `takeBack` keeps a place and `proxy/core/recall.go` asks the peer for it (`POST /olla/fleet?recall=`, `GiveBack`); only the peer's refusal of the request itself says that it was not started. For a client with `show_hosts` the report also describes the hosts behind it (`handlers/fleet_hosts.go`, read by `discovery/peer_hosts.go`), for display only. Such a client may also name the hosts for a request (`X-Olla-Host`, `domain/named_hosts.go`), and gets with `states=` what each host has left for it (`balancer/share.go`); our side does not use either yet. `domain.MayUse` is the one place that decides which hosts a request may use.
- **Paused endpoints** - `domain.Availability`, shared by all copies of an endpoint, says whether it may get new requests apart from health: `hold_files`, a backend's own state, `only_when_loaded`. The repository leaves paused endpoints out (`WithPausedEndpoints` includes them) and the retry handler checks again before every attempt.
- **Installed models** - a Saguaro lists what it could load (`discovery/installed.go`). `domain/installed.go` keeps those facts and the load that a request of ours has caused: until it ends the endpoint is paused, its closed port is no outage, and waiting requests make no other host load the model. `balancer/swap_choice.go` picks the host that loads.
- **Start** - `services/discovery.go` (`lookAtAll`) waits for no endpoint longer than `startWait`. `domain/first_look.go` says which have not been asked yet; `acceptingEndpoints` in `handler_proxy.go` lets a request wait for them and answers 503, not 404.
- **Loading ahead** - `model_affinity.load_empty_at_percent`: the selector (`balancer/load_ahead.go`) names an empty endpoint whose turn has come through `domain.LoadAhead` in the context, and the retry handler (`proxy/core/load_ahead.go`) sends it a request for one token. Clients go there before the endpoint reports the model only if the loaded ones are full.
- **Machine pages** - `handlers/machine_pages.go` passes `/NAME/` on to an own Saguaro, for whoever may see the dashboard. It is no route: `RequireClientKey` asks it for paths that no route has, before the client's key. Headers go both ways by short lists only, and the page gets a script that divides the browser's storage by machine (`machine_storage.js`). A shutdown ends these requests at once.
- **Declined requests** - a 503 with `Retry-After` fails over without touching health (`proxy/core/unavailable.go`).
- **Capacity from the host** - Saguaro's `GET /capacity` (`discovery/capacity.go`), else `/slots`, sets limits and contexts per model. `domain.Availability` remembers them; `Limit` and `Endpoint.ReliableContext` combine them with the config, which is an upper limit. For a peer the latter goes by `data[].context` of its report; a request for a task with a context carries `X-Olla-Min-Context` there, which `handlers/needed_context.go` honours.
- **Model ranking** - `model_ranking_file` (`config/ranking.go`, polled by `handlers/ranking_file.go`) orders models and names tasks meaning "this model or better". A request reads one `modelNaming` snapshot; `ModelChoice.Levels()` tells the balancer how the candidates compare (`balancer/ranking.go`). `handlers/wildcards.go` turns a name nothing here knows into a task; `addContextEndings` in `handlers/levels.go` gives each task its `-256`, `-512` and `-1024` (aliases ending in `*`, a client's `any_model`, `default_model`). A ranked model that is named itself comes first, and a better one answers only where it has no place and cannot be loaded (`balancer/named.go`, `or_better`).
- **Back to the default model** - `handlers/go_back.go` is the timer, `balancer/go_back.go` decides whose turn it is: a host whose better model nothing has needed for `quality.downgrade_after`. What counts as a need is in one place, `enoughOn` with `noteNeed` (`balancer/ranking.go`): the default model is not among what is left of the request's own choice on that host (`RequestTask.Enough` for one from a linked gateway). Work of others counts through `NoteOthers` and `NoteIdle`, and `returnGuard` doubles the time after a quick return. `NamedToLoad` (`balancer/named.go`) uses the same timer for models that were named while a better one was busy. Both send a request that may load only once (`domain/load_once.go`). `modelWatch` keeps one such request per host, lets one host load at a time, and gives up a turn whose host is `Withheld`. A load that somebody else's took the place of is over at once (`LostLoadSince`, `ForgetLoad`). `balancer/chat_turns.go` keeps recent chats apart, so that a chat's own turns do not protect a model that cannot answer it.
- **Capability routing** - only model-less requests are narrowed by capability (vision, tools, embeddings, TEI `rerank`/`classification` from the path); a request naming a model skips it. The capabilities must all sit on one model. TEI kinds (embedding, reranker, classifier) come from `/info` `model_type` and are never `text-generation`.
- **Load balancing** - priority-based recommended for production. Optional `proxy.rank_routing` sends low-rank requests to the lowest-priority endpoint when all are full.
- **Admission** - `balancer/admission.go` wraps the selector when `proxy.queue` or a client's `max_concurrent` is set. It finds and takes a place under one lock; the retry handler releases it exactly once per attempt.
- **Request statistics** - `domain.RequestProgress` travels in the context: the retry handler notes each attempt, `proxy/core/answer.go` reads the answer as it passes (only when the engine asks for more, so it delays nothing), and `stats/request_log.go` keeps the last 20,000 records in memory, never text. `discovery/requests.go` adds a Saguaro's `GET /requests`, which also says what ranks others have running there (`domain/other_ranks.go`, used by `balancer/overtake.go`). `EstimateTurn` predicts a turn; routing does not use it.
- **History of requests** - `adapter/history/` adds up what `stats/request_log.go` hands over (`Settled`) into one entry per hour and group (task, client, rank, host, model), with histograms of fixed buckets, and writes a file per day off the request path. `Config.HistoryPlace` finds the folder. A change of the format needs a new name of the files (`history-v2-`); the one before it (`history-v1-`) is still read and never written again.
- **Deployment** - `packaging/deploy.sh` is the only way a live install changes: three folders (`X-staging`, `X`, `X-old`), stage, test, activate, revert. `internal/trial` compares the staged one with the live one (`--trial`), and `OLLA_TRIAL` keeps it from making a host load a model (`Availability.WithoutLoads`). Try changes with `test/scripts/install/test-install.sh` (docker, systemd).
- **Version management** - build-time injection via `internal/version`. `scripts/version.sh` is the only place that works the version out, from tags `cholla-v*`. The program is Cholla, but headers and paths keep the name Olla (`version.WireName`): linked gateways recognise forwarded requests by it. The fleet report carries `cholla_version`.

## Testing Strategy
Unit (isolation) · integration (full request flow through engines) · benchmark (balancers, engines, repos) · security (rate/size limits, `test/scripts/security/`) · stress (under load) · script (e2e, `test/scripts/`).

### Validation Harness (`/olla-validate`)
Agent-driven end-to-end validation against mock backends - no Docker, no real inference, CI-safe. Defined in `.claude/skills/olla-validate/`.

- `/olla-validate --quick` - 5–10 min gate after major changes
- `/olla-validate --nightly` - multi-hour pre-release gate (chaos, soak, Sherpa pass, forced-translation pass, benchmarks)
- No flag - prompts for depth

Gates on `make ready` first, then boots seven `test/cmd/ollamock` instances (ports 19431–19437) plus two Olla instances (`test/validate/config.validate*.yaml`, ports 41141/41142) and fans out parallel agents per area. Reports land in `test/results/`. ollamock speaks OpenAI, Ollama-native, LM Studio, Lemonade and Anthropic wire formats with runtime fault injection via `/_mock/behaviour` (see `test/cmd/ollamock/README.md`). Full docs: `docs/content/development/validation.md`.

## Development Guidelines
- **Go 1.27** - the `go` line sets the minimum and the GODEBUG defaults; `toolchain go1.27.4` sets the toolchain CI and releases build with (setup-go reads it). Raise the toolchain line, not the `go` line, to pick up stdlib security patches.
- Australian English for comments and documentation. No em-dashes.
- New texts a person reads follow the Names standard in `docs/content/concepts/overview.md#names`: endpoint, host, peer, task, model, client, place. A link never stands in the place of an endpoint.
- Comment on **why**, not **what**. Concise and direct.
- Production code must not panic - guard closes with CAS or `sync.Once`.
- Always run `make ready` before committing, plus `make ci-web` if `web/` changed.
- modernize linter enforced

## Dependencies (Endorsed)
Do not add dependencies unless explicitly asked.
```go
"github.com/docker/go-units"     // Human-readable sizes
"github.com/json-iterator/go"    // High-performance JSON
"github.com/puzpuzpuz/xsync/v4"  // Concurrent maps/counters
"github.com/tidwall/gjson"       // Fast JSON parsing
"github.com/jellydator/ttlcache" // TTL cache
"github.com/rs/cors"             // CORS middleware (off by default)
"golang.org/x/sync"              // errgroup
"golang.org/x/time"              // rate limiting
```

## Sub-Agent Delegation
CRITICAL: delegate work to the appropriate subagent; use the main context only for orchestration and task decomposition.

- Code review / code changes → language subagent (e.g. Go Architect) or reviewer/implementer
- Research / exploration → explore subagent
- Testing → test subagent
