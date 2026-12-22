<p align="center">
  <img src="assets/logo.svg" alt="relay" width="480"/>
</p>

<h1 align="center">Universal LLM Provider Runtime</h1>

<p align="center">
  One interface for every model. Authentication, routing, streaming, retries, caching — handled.
</p>

<p align="center">
  <a href="https://golang.org/"><img src="https://img.shields.io/badge/Go-1.27.2+-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue?style=flat-square" alt="License"></a>
  <a href="https://github.com/GrayCodeAI/relay/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/GrayCodeAI/relay/ci.yml?style=flat-square&label=tests" alt="CI"></a>
  <a href="https://github.com/GrayCodeAI/relay/releases"><img src="https://img.shields.io/github/v/release/GrayCodeAI/relay?style=flat-square&label=release&color=green" alt="Release"></a>
  <a href="https://pkg.go.dev/github.com/GrayCodeAI/relay"><img src="https://img.shields.io/badge/godoc-reference-00ADD8?style=flat-square&logo=go" alt="GoDoc"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick Start</a> ·
  <a href="#features">Features</a> ·
  <a href="#documentation">Docs</a> ·
  <a href="#examples">Examples</a> ·
  <a href="#supported-providers">Providers</a> ·
  <a href="#architecture">Architecture</a> ·
  <a href="#contributing">Contributing</a>
</p>

---

## What is relay

Relay is an independent open-source LLM provider runtime from GrayCodeAI, built
for any application that needs model access. It handles authentication, model
resolution, streaming, retries, rate limiting, and caching.

When your app calls a model, relay figures out which provider to use, how to talk to it, and how to stream the response back. Switch from Anthropic to Ollama? relay handles the translation. API returns 529? relay retries with backoff. Response hits `max_tokens`? relay continues automatically.

**Your app never talks to an LLM API directly. relay does.**

The [Reflect](https://github.com/GrayCodeAI/reflect) coding agent is one consumer:
it owns UX, agent orchestration, tools, permissions,
sessions, and product semantics. Relay is the provider engine: it owns
credentials, catalog and route resolution, provider transports, normalized
streams, retry/fallback, usage, and provider telemetry. Reflect integrates through
the stable [`engine`](engine/) facade rather than assembling Relay's internal
provider packages.

## Ecosystem Boundaries

Relay and Reflect are independently usable, versioned, and released projects.
Relay has no dependency on Reflect. Any host application can integrate through
Relay's public API; agent behavior and product UX belong to that host.

Hosts may import exactly four packages:

| Package | Carries |
|---|---|
| `engine` | the stable host-facing facade |
| `llm` | host-facing DTOs and the `Provider` port that `engine` re-exports as aliases |
| `graph` | the portable execution-graph vocabulary |
| `tools` | tool-call and tool-result contracts |

Everything else is engine-internal: `provider`, `catalog`, `config`,
`credentials`, `router`, `runtime`, and their subpackages are not shared
contracts. Enforced by `reflect/scripts/check-relay-engine-boundary.sh`
and two Go AST tests in `reflect/internal/testaudit/`.

Exception: a fixed set of engine-internal symbols is reachable through the
facade (for example `credentials.Store` behind `engine.Options.SecretStore`
and `operationsgraph.Input` behind `engine.OperationsGraphInput`). Those
symbols are frozen as part of the contract; see
[Frozen engine-internal types](docs/architecture/HOST-ENGINE-BOUNDARY.md#frozen-engine-internal-types).
`engine/host_surface_test.go` fails when that set changes.

- do not import `reflect/internal/*`
- do not import the removed legacy path `decoder/shared/types`

## Quick Start

```bash
go get github.com/GrayCodeAI/relay@v1.2.0
```

Requires Go 1.27.2+ and a configured provider credential. Direct dependencies:
UUID, tiktoken tokenizer, OS keyring, OpenTelemetry, pure-Go SQLite, and gRPC
(linked only into `-tags grpc` builds of `internal/grpc`).

```go
import (
    "context"
    "fmt"

    "github.com/GrayCodeAI/relay/engine"
)

// Hosts (like reflect) must use the stable engine facade
eng, err := engine.New(engine.Options{})
if err != nil { panic(err) }

sr, err := eng.Stream(context.Background(), engine.GenerateRequest{
    Messages: []engine.Message{{Role: "user", Content: "Hello"}},
    Requirements: engine.Requirements{Streaming: true},
    Preference: engine.Preference{
        PreferredProvider: "anthropic",
        PreferredModelID: "anthropic/claude-sonnet-4-6",
    },
})
if err != nil { panic(err) }
defer sr.Close()

for sr.Next() {
    if evt := sr.Event(); evt.Type == engine.EventContentDelta {
        fmt.Print(evt.Content)
    }
}
if err := sr.Err(); err != nil { panic(err) }
```

Provider construction lives under [`provider/`](provider/); hosts use the
stable [`engine`](engine/) contract. See
[`docs/architecture/HOST-ENGINE-BOUNDARY.md`](docs/architecture/HOST-ENGINE-BOUNDARY.md)
and the [feature-oriented architecture](docs/architecture/FEATURE-MONOREPO.md).

## Features

### Provider Routing & Adaptive Scoring

Automatically detects and routes to the right provider based on environment variables, config files, or explicit selection. With adaptive routing enabled (`engine.Options.AdaptiveRouting`), Relay scores live deployments using EWMA time-to-first-token (TTFT), error rates, prompt-cache hit ratios, and cost-per-1k-tokens while keeping all metrics available through `(*Engine).CacheTelemetry()` and `(*Engine).RouteTelemetry()`.

A selected local provider (Ollama) or custom gateway is never swapped for another one: if it can't serve a request, the request fails. A cloud provider that isn't configured may be; `EffectiveSelection` then names it in `ReplacedProvider`.

### Model Resolution

Maps abstract tiers (opus/sonnet/haiku) to concrete model IDs per provider. Ships with an embedded catalog of pricing, context windows, and capabilities.

### Streaming

Parses SSE for Anthropic and OpenAI formats — text, tool calls, and thinking blocks.

### Reliability

- Retries on 429/500/529 with exponential backoff and `Retry-After` support
- Auto-continuation when `stop_reason == max_tokens`
- Provider fallback chains for high availability

### Rate Limiting

Token bucket rate limiter per provider — prevents hitting API limits before they happen.

### Caching

- Response caching with configurable TTL
- Semantic similarity caching for repeated prompts
- Anthropic prompt caching breakpoints on system prompt and conversation prefix

### Cost Tracking

Built-in cost estimation per call, with per-provider pricing from the embedded model catalog.

### Reasoning Controls

Passes `reasoning_effort` and Anthropic extended-thinking `thinking_budget_tokens` through to capable models — omitted when unset.

### Keyless CI Auth

GitHub OIDC keyless authentication for cloud deployments — mints a short-lived token in GitHub Actions and exchanges it for AWS Bedrock (STS `AssumeRoleWithWebIdentity`) or GCP Vertex (Workload Identity Federation) credentials, no stored secrets.

### OpenAI-Compatible Proxy

`relay serve` (or any host embedding `relay/httpapi`) serves
`POST /v1/chat/completions` (SSE streaming, tool calls, structured output),
`POST /v1/embeddings`, `GET /v1/models`, `GET /healthz` and `GET /ready`, so
OpenAI SDK clients and Python/TypeScript hosts (`sdk/python`,
`sdk/typescript`) can talk to relay. Provider credentials stay in relay's
secret store; the wire never carries them.

```bash
go install github.com/GrayCodeAI/relay/cmd/relay@latest
relay refresh                                 # fetch the model list
relay login openai                            # asks for the key and saves it in the OS keychain
relay use openai gpt-4o                       # where requests go by default
relay doctor                                  # what is still missing, if anything
relay serve                                   # http://127.0.0.1:8787
RELAY_API_KEY=... relay serve -addr :8787     # reachable from other machines
```

`relay providers`, `relay models` and `relay route [MODEL]` show what is
configured, what it costs and where a request would go; each takes `-json`.
On a machine without a keychain, `-env-keys` makes a command, `serve`
included, also use provider keys from the environment.

Without an API key, `relay serve` accepts only a loopback address. A stream
that fails ends with an `error` event and never with `[DONE]`, and parameters
the gateway cannot honor are rejected. The contract is
[`api/gateway.openapi.yaml`](api/gateway.openapi.yaml).

### Routing You Can Check

A request for a provider goes to that provider first. Another one that serves
the same model is tried only after a failure it could fix, such as an outage or
used-up credit, and never for a local or custom provider. That usually takes
less than half a second ([benchmarks](docs/BENCHMARKS.md)).
`Engine.ExplainRoute` (`relay route`) lists the deployments in the order they
would be tried, their prices, and what was left out and why, without sending
anything.

A price nobody published is reported as unknown, never as zero.
`Preference.MaximumCostUSD` refuses a request that could cost more than the
limit, or whose price is unknown, before it is sent. Circuit breakers, rate
limits and the response cache last as long as the `Engine`, so keep one
instead of creating one per request.

### Load-Balancing Strategies

Named routing strategies beyond weighted random: `simple-shuffle`, `least-busy`, `latency-based`, `cost-based`, and `usage-based`.

### Pluggable Cache & Audit Sinks

Distributed `CacheBackend` interface (in-memory default, RESP/Redis-capable) and an `AuditSink` interface (no-op default, JSONL file sink) for privacy-preserving call metadata.

### Model Role Slots

Named `primary` / `weak` / `editor` model slots with fallback to primary, plus an LLM summarizing condenser that shrinks long conversation histories using the weak model.

### Rerank & Readiness

`POST /rerank` endpoint (provider-backed with lexical fallback) and a `GET /ready` readiness probe alongside the existing health check.

### gRPC Transport (opt-in, internal)

`internal/grpc` holds an optional gRPC transport behind the `grpc` build tag. It serves `relay.v1.ChatService/Chat` with a registered `json` content subtype (no `.proto` files or generated stubs; clients call with `grpc.CallContentSubtype("json")`), backed by `EngineChatService` over `conversation.Engine`. The package is internal, so hosts cannot import it, and nothing in relay starts it. `google.golang.org/grpc` is a direct requirement in `go.mod`, so it appears in consumers' module graphs, but only `-tags grpc` builds link it.

## Documentation

Detailed documentation is available in the [docs/](docs/) directory:

- **[Architecture](docs/ARCHITECTURE.md)** — System design, data flow, and reliability features
- **[Provider Setup Guide](docs/guides/CREDENTIAL-SETUP-FLOW.md)** — Credential configuration and provider setup
- **[Dynamic Model Discovery](docs/guides/DYNAMIC-MODEL-DISCOVERY.md)** — Live model discovery architecture

## SDKs

- **Python** — [`sdk/python/`](sdk/python/): `Relay.chat()` / `chat_stream()`, zero deps beyond the standard library.
- **TypeScript** — [`sdk/typescript/`](sdk/typescript/): `Relay.chat()` / `chatStream()`, Node 20+ `fetch`, no runtime dependencies.

Both talk to the OpenAI-compatible HTTP surface above, so they work with
`relay serve` or any host embedding `relay/httpapi`.

## Examples

Runnable examples are in the [examples/](examples/) directory:

- **[Basic Chat](examples/basic/)** — Simple synchronous chat
- **[Streaming](examples/streaming/)** — SSE streaming with event handling
- **[Multi-Provider](examples/multi-provider/)** — Fallback chains across providers

Run any example with:

```bash
ANTHROPIC_API_KEY=sk-... go run ./examples/basic/
```

## Supported Providers

29 provider gateways in `catalog/registry/providers.go` (reflect `/config` uses the same list), listed in registry `SortOrder`. `catalog/registry/docs_test.go` fails when this table, the count, or `.env.example` drift from the registry.

| Provider | ID | Env variable |
|---|---|---|
| **Agnes** | `agnes` | `AGNES_API_KEY` |
| **Amazon Bedrock** | `bedrock` | `AWS_SECRET_ACCESS_KEY` (+ `AWS_ACCESS_KEY_ID`, `AWS_SESSION_TOKEN`) |
| **Anthropic** | `anthropic` | `ANTHROPIC_API_KEY` |
| **Azure OpenAI** | `azure` | `AZURE_OPENAI_API_KEY` (+ `AZURE_OPENAI_ENDPOINT`) |
| **CanopyWave** | `canopywave` | `CANOPYWAVE_API_KEY` |
| **ClinePass** | `clinepass` | `CLINE_API_KEY` |
| **Concentrate** | `concentrate` | `CONCENTRATE_API_KEY` |
| **DeepSeek** | `deepseek` | `DEEPSEEK_API_KEY` |
| **Google Gemini** | `gemini` | `GEMINI_API_KEY` |
| **Groq** | `groq` | `GROQ_API_KEY` |
| **Kimi (Moonshot)** | `kimi` | `MOONSHOT_API_KEY` |
| **LongCat** | `longcat` | `LONGCAT_API_KEY` |
| **MiniMax — Pay-as-you-go** | `minimax_payg` | `MINIMAX_PAYG_API_KEY` |
| **MiniMax — Token Plan** | `minimax_token_plan` | `MINIMAX_TOKEN_PLAN_API_KEY` |
| **OpenAI** | `openai` | `OPENAI_API_KEY` |
| **OpenCode Go** | `opencodego` | `OPENCODEGO_API_KEY` |
| **OpenRouter** | `openrouter` | `OPENROUTER_API_KEY` |
| **Ollama** | `ollama` | `OLLAMA_BASE_URL` (local; no API key) |
| **Poolside** | `poolside` | `POOLSIDE_API_KEY` |
| **Vertex AI** | `vertex` | `VERTEX_ACCESS_TOKEN` (or `GOOGLE_OAUTH_ACCESS_TOKEN`) |
| **xAI (Grok)** | `grok` | `XAI_API_KEY` |
| **Xiaomi (MiMo) Pay-as-you-go** | `xiaomi_mimo_payg` | `XIAOMI_MIMO_PAYG_API_KEY` |
| **Xiaomi (MiMo) Token Plan** | `xiaomi_mimo_token_plan` | `XIAOMI_MIMO_TOKEN_PLAN_API_KEY` (+ region `cn` / `sgp` / `ams`) |
| **Z.AI — Coding Plan** | `zai_coding` | `ZAI_CODING_API_KEY` (+ region `international` / `cn`) |
| **Z.AI — Pay-as-you-go** | `zai_payg` | `ZAI_API_KEY` (+ region `international` / `cn`) |
| **StepFun** | `stepfun` | `STEP_API_KEY` (+ region `global` / `cn`) |
| **OpenGateway** | `opengateway` | `OPENGATEWAY_API_KEY` |
| **Fireworks AI** | `fireworks` | `FIREWORKS_API_KEY` |
| **Reflection AI** | `reflection` | `REFLECTION_API_KEY` |

Runtime auto-detection uses a separate priority order (`config.APIProviderDetectionOrder`) when no deployment is pinned.

## Usage

### Basic Chat

```go
resp, err := c.Chat(ctx, messages, llm.ChatOptions{
    Model: "gpt-4o",
})
```

### Streaming with Continuation

```go
// Auto-continues when max_tokens is hit
resp, err := resilience.ChatWithContinuation(ctx, p, messages,
    llm.ChatOptions{Model: model},
    core.DefaultContinuationConfig(),
)
```

### Mock Provider for Testing

```go
mock := testkit.NewMockProvider(testkit.MockModeFixed)
mock.Response = "Here is the code you asked for..."

resp, _ := mock.Chat(ctx, messages, opts)
// No real API calls — perfect for tests
```

### Model Catalog

```go
cat := catalog.SeedModelCatalog()

// Get the best model for a tier
model := catalog.GetPreferredProviderModel("anthropic", catalog.TierSonnet, &cat)

// Check deprecation warnings
warn := catalog.GetModelDeprecationWarning("claude-3-7-sonnet", "anthropic")
```

### Provider Configuration

```go
cfg := config.LoadProviderConfig("")             // load from disk
config.ApplyProviderConfigToEnv(cfg, false, nil) // apply to environment
config.SaveProviderConfig(cfg, "")               // save changes
```

## Architecture

```
relay/
├── engine/                 # Stable host-facing facade (hosts import engine, llm, graph, tools)
├── llm/                    # Host-facing DTOs and the Provider port that engine re-exports
├── graph/                  # Portable execution-graph vocabulary
├── tools/                  # Tool-call and tool-result contracts
├── provider/               # Provider runtime composition root (RelayClient)
│   ├── core/               # Provider-neutral wire, stream, retry, and transport primitives
│   ├── adapters/           # Provider protocol adapters and construction registry
│   ├── resilience/         # Rate limits, continuation, guardrails, and error policy
│   ├── cache/              # Response and semantic caches
│   ├── batch/              # Batch execution
│   ├── embeddings/         # Embedding clients, cache, and defaults
│   ├── media/              # Image and audio clients, structured prompts
│   ├── extraction/         # Structured extraction
│   ├── observability/      # Usage, cost, metrics, tracing, and recording
│   └── testkit/            # Mock provider for tests
├── catalog/                # Model catalog & tier system
│   ├── registry/           # Provider registry (single source of truth for providers)
│   ├── discover/           # Model discovery
│   ├── live/               # Live model listing per provider
│   ├── capabilities/       # Capability and deprecation data
│   └── concentrate/ opencodego/ opengateway/ xiaomi/ zai/  # Gateway-specific helpers
├── config/                 # Provider configuration & routing
│   └── credential/         # Credential file management
├── credentials/            # Keyring/env credential stores and OIDC keyless auth
├── router/                 # Routing strategies, deployment router, circuit breakers
│   └── controlplane/       # Versioned, signed peer manifests and replicas
├── runtime/                # Engine-internal provider/model/credential resolution
├── setup/                  # Catalog-backed deployment wiring
├── operationsgraph/        # Privacy-safe route and generation telemetry projection
├── conversation/           # Conversation engine with branching
├── storage/                # SQLite conversation DAG store, virtual keys, budgets
├── codeagent/              # Code agent retry & fallback strategies
├── verify/                 # Provider conformance harness
├── types/                  # Shared message types & API errors
├── constants/              # API limits
├── utils/                  # Error utilities
├── api/                    # OpenAPI spec for internal/api
├── internal/
│   ├── api/                # HTTP API server (library code; no relay binary starts it)
│   ├── cache/              # Cache backends and response cache warmer
│   ├── grpc/               # Optional gRPC transport (build tag grpc)
│   ├── health/             # Provider health checker
│   ├── httputil/ probehttp/ shrink/  # HTTP, probe, and tool-description helpers
│   ├── observability/      # OpenTelemetry spans, metrics, and audit sinks
│   └── sdk/                # Go, Python, TypeScript clients for the internal/api HTTP surface
├── docs/                   # Documentation & guides
├── examples/               # Runnable code examples
├── scripts/                # CI guards and helper scripts
└── assets/                 # Logo and branding
```

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for detailed system design and data flows.

`operationsgraph.Build` projects resolved routes and normalized usage into
`relay.graph/v1` operations nodes. Provider, model, request ID, and generated
content are represented only by SHA-256 digests; token counts, finish reason,
tool-call count, and deployment-routing state remain queryable.

## Ecosystem

GrayCodeAI maintains these independent open-source projects:

| Component | Repository | Purpose |
|---|---|---|
| **reflect** | [GrayCodeAI/reflect](https://github.com/GrayCodeAI/reflect) | AI coding agent |
| **relay** | This repo | LLM provider runtime |

## Development

### Prerequisites

- Go 1.27.2+

### Build & Test

```bash
go build ./...               # Verify the library compiles
go test -race ./...           # Run all tests with race detector
make ci                       # Run full CI suite (lint, test, security)
make cover                    # Generate coverage report
```

## Contributing

We welcome contributions! Please see [CONTRIBUTING.md](CONTRIBUTING.md) for development setup, commit conventions, and the PR process.

Quick start:

1. Fork and create a branch: `git checkout -b feat/short-description`
2. Make changes in small, focused commits
3. Run `make ci` locally
4. Open a pull request

Use [Conventional Commits](https://www.conventionalcommits.org/) for commit messages — they drive the release notes and the hand-written CHANGELOG.

## License

MIT — see [LICENSE](LICENSE) for details.

© 2026 GrayCode AI

## Project version

[`VERSION`](./VERSION) is the single version source. Edit it once, then run
`make version-sync` to regenerate package and OpenAPI metadata. CI and release
workflows run `make version-check` to reject stale metadata. Plain Go builds
also carry the canonical version when run outside the checkout.
