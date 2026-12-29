# Changelog

All notable changes to relay are documented here.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.0.0/) · Versioning: [SemVer](https://semver.org/)

---

## [Unreleased]

## [0.0.3] — 2026-12-29

Version numbering restarts here. The code is the same as 1.3.0, and every 1.x version is retracted.

## [1.3.1] — 2026-12-29

The last 1.x release. Version numbering restarts at 0.0.3, because 0.0.1 and 0.0.2 were already published. The code is the same as 1.3.0.

### Changed

- All 1.x versions are retracted, so `go get github.com/GrayCodeAI/relay@latest` selects the 0.0.x line. Builds that already use a 1.x version keep working. To move, run `go get github.com/GrayCodeAI/relay@v0.0.3`.
- The Python and TypeScript clients have their own version, starting at 0.0.1, and are published by `sdk-v*` tags. Their publishing workflow no longer points to missing action versions.

## [1.3.0] — 2026-12-29

### Added

- `relay serve` and the `httpapi` package: an OpenAI-compatible HTTP gateway with chat completions (blocking and streaming), embeddings, model listing and health endpoints. It listens on `127.0.0.1:8787` by default and refuses a non-loopback address without an API key unless `-allow-unauthenticated` is given.
- Python (`graycode-relay`) and TypeScript (`@graycodeai/relay`) clients for the gateway.
- `Engine.Embed` for embeddings through the engine facade.

### Fixed

- A conversation that disconnects before completion now ends with an error. If a continuation fails, the error includes the last saved reply ID. The internal OpenAI-compatible endpoint no longer sends a success marker after an error.
- Follow-ups retain the complete answer after a continuation and inherit the model chosen for the first turn. Missing usage no longer allows unbounded continuations.
- Reopened conversation histories follow their parent links, including histories saved with repeated sequence numbers. A failed branch deletion keeps the active conversation in place.
- Python and TypeScript clients preserve partial text and raise `RelayStreamError` for malformed stream events, including invalid text and tool call deltas.
- Legacy credential imports preserve the source on conflicting values, unknown entries, failed writes and unverified copies. Retrying skips verified matches.
- Models without a listed price now report an unknown price. A known context size no longer makes them look free. Local models stay free.
- A delayed keychain read can no longer cache an obsolete value or a miss after a successful update or deletion.

## [1.2.0] — 2026-12-15

### Added

- Adaptive latency/cost/error/cache-aware multi-provider routing (`router.AdaptiveScorer`, `router.AdaptiveRouter`, optional `DeploymentRouterOptions.Adaptive`, and `setup.DeploymentProviderFromStateWithOptions` + `setup.WithAdaptiveScorer`) tracking live EWMA latency, TTFT, error rate, prompt-cache hit affinity, and realized cost per 1M tokens across blocking and streaming calls.
- Live prompt-cache hit-rate telemetry (`provider/observability.CacheHitTelemetry` and `CacheTelemetryProvider`) computing lifetime, rolling-window, and EWMA token-weighted hit ratios, cache-write ratios, TTFT, and estimated cost savings across providers and models.
- Zero-leak host-contract telemetry & adaptive-routing facade in `engine/telemetry_facade.go` (`engine.Options.AdaptiveRouting`, `(*engine.Engine).CacheTelemetry()`, `ResetCacheTelemetry()`, `RouteTelemetry()`, `ResetRouteTelemetry()`, and standalone `engine.CacheHitTelemetry`), preserving `engine/host_surface_test.go` and all 10 frozen internal symbols.

## [1.1.0] — 2026-12-15

### Added

- Ported DeepSeek Harness LLM, credential, identity, and host-telemetry modules cleanly behind Relay's `engine` v2 contract:
  - Canonical provider failure taxonomy (`types.IsContextWindowExceededError`, `types.IsQuotaExceededError`, `types.RenderErrorChain`, `core.FailureCode`, `core.ClassifyFailureCode`, `core.NormalizeFailure`), wired into `provider/core/provider_errors.go` and `engine/classify.go`.
  - Host-contract DeepSeek facade DTOs in `engine/deepseek_facade.go` (`ErrorChain`, `FailureSnapshot`/`NormalizeFailure`, `NormalizeAPIKey`, `RequiredImageOffload`, `EstimateMessageTokens`, `EstimateToolsTokens`, `ContextPressureTracker`, `CollectHostEnvironment`, `AnonymousUserID`), preserving `engine/host_surface_test.go`.
  - Bounded `normal` / unbounded `always` retry policy resolution, per-provider `RetryStateTracker`, fractional `Retry-After` parsing (`provider/core/retry.go`), and wire-fidelity `CallConfig` pipeline (`provider/resilience/call_config.go`).
  - RFC 9110 `AppIdentity` User-Agent attribution (`RELAY_USER_AGENT_SUFFIX` / `DSH_USER_AGENT_SUFFIX`) wired across `core.UserAgent()`, `core.ExtractRequestID` across `openai` and `anthropic` adapters, SHA-256 `BindThinkingToPrefix` cache validator (`provider/cache/prefix_binding.go`), and collision-checked `PrepareRequestExtensions`.
  - DeepSeek Messages versioned replay validation, `v41` vision-token fixpoint calculator, `RequiredImageOffload`, `DeepSeekFilesClient`, and atomic `DeepSeekUploadIndex`.
  - Token-meter projections (`provider/observability/token_meter.go`), HTTP-header ASCII API key validation (`credentials.NormalizeAPIKey` wired into `config/credential/resolve.go`), single-attempt-per-key `AuthorizationRegistry`, home-scoped `.anonymous-user-id`, host environment/shell probes, and contiguous `SessionLogBatch` validation.

## [1.0.2] — 2026-12-13

### Security

- Upgraded `golang.org/x/net` to `v0.65.0` (with transitive `golang.org/x/sys` `v0.51.0` and `golang.org/x/text` `v0.45.0`) and bumped CI/CodeQL toolchains to Go `1.27.5`, clearing `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`, and `GO-2026-7038` (`govulncheck ./...` reports zero reachable vulnerabilities).

### Changed

- Enforced `deadcode` in CI against unreachable code outside the public API and removed stale research notes and duplicate root `CODEOWNERS` (updating `.github/CODEOWNERS` to current paths).
- Aligned documentation, provider guides, snippets, and tooling references with the `1.0.x` release line.

## [1.0.1] — 2026-12-02

### Fixed

- `LICENSE` now names GrayCode AI as the copyright holder. The 1.0.0 source
  archive still credited the legacy host product name "Decoder Contributors";
  the MIT grant itself is unchanged. No API, module-path or behavior changes.

## [1.0.0] — 2026-12-01

### Version metadata

- `VERSION` is the single source for runtime defaults, SDK manifests and OpenAPI metadata; `make version-sync` regenerates outputs and CI rejects drift.

### Changed

- The module, public API names, SDKs, configuration prefixes and telemetry now use Relay; Go 1.27.2 is required.

### Security

- OpenTelemetry 1.47 and the Go 1.27.4 toolchain clear GO-2026-6974 and GO-2026-6859; `govulncheck ./...` reports zero reachable vulnerabilities.
- gRPC 1.85, `x/net` 0.63 and `x/crypto` 0.59 replace versions flagged by OSV. Workflow tokens are scoped to the jobs that need write access, and Dependabot keeps module and action pins current.

### Added
- Versioned instance-local deployment routing and signed peer-manifest
  replication. Replicas validate whole snapshots, resolve credentials locally,
  and continue serving the last valid route during refresh failures.
- Strict explicit-state replica constructor in `runtime`; no process-global
  credential lookup is required for the replicated route.
- Client-owned OpenAI-compatible provider registration through
  `RelayClient.RegisterCustomProvider`.
- Streams end with exactly one terminal event. When the caller's context is
  cancelled or its deadline passes, `provider/core` stream wrappers emit a
  terminal `cancelled` event and the engine emits `engine.EventCancelled`
  (with `ErrorInfo` and the route) before `Err()` reports `ErrorCancelled`.
  Hosts that switch on event types should handle `cancelled`. Cancelling
  the context releases the provider request immediately, but the terminal is
  delivered like any other event, so callers must still read the stream to
  the end or call `Close` (as `StreamResult`, `EventStreamer` and
  `engine.Stream` now document).
- Terminal `error`/`cancelled` stream events leaving `provider/core` always
  carry a `StreamErrorInfo` (`Kind`/`Retryable`), inferred from the provider
  message when the adapter set none. Existing `ErrorInfo` is never
  overwritten, and a cancellation never reports as an internal fault.
- Responses and stream events report the route that actually served the
  request: `ResolvedRoute.DeploymentID` and `Attempts` after a deployment
  failover, a `route_changed` event per deployment attempt, and the route on
  engine events.

### Fixed
- Circuit breakers now admit at most one concurrent half-open probe and do
  not reserve probes during route filtering.
- `DeploymentRouter` records a circuit-breaker failure only for errors that
  describe the deployment's health (5xx, 529, transport failures). Caller
  cancellation, rate limits and 4xx request errors no longer take a healthy
  deployment out of rotation.
- Upstream timeouts and provider messages that merely contain "cancelled" are
  no longer mistaken for the caller's cancellation. Only the caller's own
  context decides that: `DeploymentRouter` fails over from an upstream
  timeout (including net/http `Client.Timeout`) and counts it against the
  deployment, and the engine reports it as a retryable
  `ErrorProviderUnavailable` instead of `ErrorCancelled`.
- Engine stream errors keep the provider's classification: a stream error's
  `ErrorInfo.Kind` now maps to `ErrorRateLimited`, `ErrorAuthentication`,
  `ErrorContextExceeded` or `ErrorInvalidRequest` (content filtering
  included), carries `Retryable`, and names the route's provider and model,
  instead of every stream failure becoming a non-retryable
  `ErrorProviderUnavailable`.
- `DeploymentRouter` streams no longer end at the first non-output event
  after output. A `usage`, `ttft` or `provider_block` event between content
  events (Anthropic reports output usage before `message_stop`) used to end
  the deployment stream, dropping the remaining content and `done` and
  surfacing a truncation error.
- `DeploymentRouter` treats warning-marked diagnostic `error` events (for
  example a reasoning-only response) as non-fatal, like `provider/core` and
  the engine already did, instead of ending the stream or failing over.
- SSE parsing is bounded per event. `core.ParseSSEStream` capped each line at
  2 MiB but accumulated an event's `data:` lines without limit, and the
  Concentrate Responses reader bounded neither lines nor events, so a hostile
  or broken endpoint could grow client memory indefinitely. Both now stop
  with a stream error once one event exceeds `core.SSEMaxEventBytes`
  (16 MiB).
- The response cache key now covers the whole request. It hashed only the
  model, system prompt, temperature and message text/tool data, so with
  caching enabled a reply produced for one tool set, `max_tokens`, stop
  sequence, sampling or thinking setting, response format, image or caller
  was served to a different request. Keys now hash every `ChatOptions` and
  message field under a versioned prefix, and requests that cannot be
  encoded bypass the cache.
- A `provider/core` stream cancelled while its consumer was behind (the
  forwarder blocked delivering an event) now still ends with the terminal
  `cancelled` event instead of closing silently.
- Catalog refresh and single-provider refresh accept nil contexts, honor
  cancellation between providers, and no longer write a stale cache after the
  caller has gone away.
- Credential probe errors redact the submitted secret before it reaches logs
  or error messages.
- Catalog cache writes are serialized and atomic: a temporary file in the
  destination directory is renamed into place, and concurrent refreshes can no
  longer interleave or leave a partial cache behind.
- `ParseCatalog` rejects trailing data after the JSON document, so a corrupted
  or concatenated cache fails loudly instead of validating the first value.
- Zero-priced OpenRouter models are reported as `pricing_unknown` unless their
  ID is explicitly marked `:free`, instead of being advertised as free.
- Live OpenRouter enrichment carries capability data through: tool use,
  reasoning, structured output, temperature and penalty support are reflected
  in entry features, and deployment fallbacks prefer field-specific cloud
  credentials over the registry's coarse defaults, including Z.AI regions.
- The Vertex provider uses the Anthropic Messages protocol and the
  `anthropic-vertex` deployment, matching the deployment already present in
  the catalog.

### Changed
- `core.CoordinateStreamResult` returns a stream unchanged when it is already
  coordinated under the same context and request ID, so layers that re-wrap
  an adapter's stream with the caller's context (`Router`, `ProtocolRouter`)
  no longer add a goroutine and buffer per layer.
- Removed process-global custom gateway and dynamic provider registration,
  the ambient `OPENAI_API_BASE` auto-registration path, and no-op API-key
  prefix inference. Custom gateways and endpoints now require explicit,
  instance-local configuration.
- **Frozen legacy identifiers.** For compatibility, host config paths (`~/.decoder/`),
  the `decoder_build`/`decoder_build_concise` tool namespaces, the `decoder_response`
  schema name, and the `EXPORT_DECODER_FIXTURE` env var retain the decoder identity;
  the product is now Relay. References to retired ecosystem repos were removed.
- **Credential env-file migration falls back to the pre-rename host config
  directory** so installs created before the rename still migrate.

## [0.0.1] — 2026-09-15

Reset to v0.0.1 for the rename to `relay`.

### Changed
- **Renamed the project to relay.** Module path is now
  `github.com/GrayCodeAI/relay`. All packages, docs, SDK stubs, CI workflows,
  and issue templates reference the new name; no Go API surface changed.
- **Logo redesigned** for the relay identity — abstract flow arcs around a
  glowing bolt; the previous nest artwork is gone.
- **Makefile drops linker LDFLAGS.** relay is a library; the version is
  embedded from the VERSION file, not injected into a main package.

Versions v0.3.0–v0.6.0 were published under the previous module paths. They
remain on the Go module proxy under those old paths; new consumption starts at
v0.0.1 of `github.com/GrayCodeAI/relay`.

### Changed — Shared MiMo auth-retry helper (2026-08-16)
- **Deduplicated `doRequestWithMimoAuthRetry`** between the OpenAI and
  Anthropic adapters into one `doWithMimoAuthRetry` helper (provider/adapters,
  next to `mimoAuthHeaders`); the two adapters now differ only in the Bearer
  headers they apply to the 401 retry. No behavior change.

### Fixed — Gemini stream request IDs (2026-08-16)
- **Gemini `StreamChat` now propagates the provider request ID.** The client
  captured `X-Goog-Request-Id` from the response headers but passed an empty
  string to the stream result, so hosts lost the correlation ID on
  successful streams (it was only preserved on errors). Both the shared
  parser path and the legacy opt-out parser now carry it.

### Fixed — Non-fatal stream diagnostics no longer fail the stream (2026-08-16)
- **Stream health diagnostics are now warnings, not terminal errors.**
  `provider/core`'s OpenAI stream processor emits end-of-stream diagnostics
  (reasoning-only responses, empty responses) as error-type events followed
  by the terminal `done` — but the engine mapped *every* error event to
  `provider_unavailable`, stopped forwarding, and set `Err()` even though
  content had been delivered. Diagnostic events are now marked non-fatal via
  the existing `RelayStreamEvent.Warning` field (additive); the engine
  forwards them as `warning` events and still delivers the final
  `done`/usage event with `Err()` unset. Genuinely fatal stream errors keep
  the previous behavior. The deprecated client continuation helper and the
  tracing middleware treat warning-marked events the same way.

### Fixed — Concentrate adapter robustness (2026-08-16)
- **Concentrate Responses client now uses the shared pooled HTTP client**
  (`core.NewPooledHTTPClient(core.DefaultTimeout)`) instead of a private
  `&http.Client{Timeout: 120s}` literal — long streams are no longer cut off
  at 2 minutes and connections reuse the process-wide transport pool like
  every other adapter.
- **Concentrate requests are retried via `core.DoWithRetry`** (chat and
  stream paths) on 429/500/502/503/529 with backoff and `Retry-After`
  support; `SetRetry` previously discarded the config with a comment claiming
  the HTTP client handled retries (it never does).
- **Concentrate errors are structured `*core.RelayError`s** built by
  `core.ParseProviderError`/`core.FormatAPIError` (8KB bounded read,
  provider/op/status/request-ID preserved), so `IsRetriable()`/`IsAuthError()`
  and the engine's error classification work; the captured `X-Request-Id` is
  also propagated to stream results.
- **`normalizeToolParams` no longer mutates the caller's tool schema map** —
  a shallow copy gets `additionalProperties:false` injected for strict mode.

### Added — Round 3 ecosystem improvements (2026-06-06)
- **Reasoning controls** — `reasoning_effort` and Anthropic extended-thinking
  `thinking_budget_tokens` passthrough on `ChatOptions` (omitted when unset).
- **GitHub OIDC keyless CI auth** — mints a short-lived OIDC token in GitHub
  Actions and exchanges it for AWS Bedrock (STS `AssumeRoleWithWebIdentity`) or
  GCP Vertex (Workload Identity Federation) credentials, no stored secrets.
- **OpenAI-compatible proxy** — `POST /v1/chat/completions` endpoint so existing
  OpenAI SDK clients can talk to relay unchanged.
- **Named load-balancing strategies** — `simple-shuffle`, `least-busy`,
  `latency-based`, `cost-based`, and `usage-based` alongside the default
  weighted router.
- **Pluggable cache backend** — distributed `CacheBackend` interface
  (in-memory default, RESP/Redis-capable, stdlib-only).
- **Audit log sink** — pluggable `AuditSink` interface with a no-op default and
  a JSONL file sink recording privacy-preserving call metadata.
- **Model role slots** — named `primary` / `weak` / `editor` slots with
  fallback to primary, plus an LLM summarizing condenser for long histories.
- **`/rerank` endpoint** — provider-backed reranking with a lexical fallback.
- **`/ready` readiness probe** — alongside the existing `/health` check.
- **gRPC skeleton** — dependency-free gRPC API skeleton behind the `grpc`
  build tag, ready to wire when generated stubs are available.

### Changed
- **Version re-baselined to `0.1.0`** in `relay.go` (`const Version`) and
  `provider/provider.go` (`var Version`, used in the `User-Agent` header).

### Added — Round 2 ecosystem improvements (2026-06-01)
- **`internal/shrink`** package: tool-description shrink for LLM tool
  definitions before they are sent to the provider.
  Compresses `[]types.Tool` descriptions before they are sent to
  the provider. Stages:
  1. Auto-clarity safety check (security/destructive keywords pass
     through verbatim)
  2. Dictionary substitution (long phrases → short equivalents)
  3. Drop-list (articles, filler, second-person pronouns)
  4. 200-char length cap
  5. Whitespace collapse
  Reports aggregate `BytesSaved` and `PercentOff` across all tools
  in the slice. Safe to call concurrently.
  Aligns relay with the rest of the graycode-eco ecosystem.

### Added
- Output guardrails framework (PII, secrets, injection, harmful content)
- Request coalescing for identical concurrent LLM requests
- Lifecycle callback hooks (8 events)
- Structured output validation with retry-on-failure

### Added — Production Hardening (top-50 OSS parity)
- Same-style hardening pass already on this branch:
  strict `golangci-lint` v2 config, unchecked-error fixes across
  `observability.go`, `sdk/go/provider.go`, `storage/dag.go`,
  `storage/sqlite.go`, dead-code removal, and gofmt cleanup of the
  residual blank-line drift in `provider/provider.go`.
- `CONTRIBUTING.md` — development setup, branch flow, conventional
  commits, test/lint requirements.
- `CODE_OF_CONDUCT.md` — Contributor Covenant 2.1.
- `.gitattributes` — LF line-ending normalization, binary detection,
  GitHub linguist hints.
- `.github/PULL_REQUEST_TEMPLATE.md` — Summary / Changes / Testing /
  Checklist.
- `.github/ISSUE_TEMPLATE/bug_report.yml` — structured bug report.
- `.github/ISSUE_TEMPLATE/feature_request.yml` — feature request with
  developer fit checks.
- `.github/ISSUE_TEMPLATE/config.yml` — routes security reports to
  GitHub Security Advisories, questions to Discussions, blocks blank
  issues.

### Fixed (2026-05-16)
- Flaky test `TestOpenAIStreamChat_MultipleToolCalls` order assertion ([f5e7f3b](https://github.com/GrayCodeAI/relay/commit/f5e7f3b21d092886971b092027a8184c6fd8a385))
- gofumpt formatting ([7de54e3](https://github.com/GrayCodeAI/relay/commit/7de54e352170e456bbfe9bfee9b79e244210db72))
- gofumpt formatting + `go mod tidy` ([8bd58dc](https://github.com/GrayCodeAI/relay/commit/8bd58dcea346eb9df8d13d9020d936df2ceba1b5))
- Remaining errcheck issues ([a0a746a](https://github.com/GrayCodeAI/relay/commit/a0a746aa95cd9acdf5d29ef836985e13ab864ba1))
- Resolve all lint errors (bodyclose, errcheck, gocritic, noctx, unlambda) ([566980f](https://github.com/GrayCodeAI/relay/commit/566980f39bdd7ebba072ce4c17bc19bc0f3cf2a0))
- Syntax errors in test files ([51809bc](https://github.com/GrayCodeAI/relay/commit/51809bcb181a27eb344a1493501f59c593b3065b))
- Upgrade Go from 1.26.1 to 1.26.3 to patch stdlib vulnerabilities ([f4a6594](https://github.com/GrayCodeAI/relay/commit/f4a65944a6f777947071c9b870a6f2c4f74891be))

### Tests (2026-05-16)
- Fix flaky `TestBackoffDelay` by accounting for jitter ([5fa573f](https://github.com/GrayCodeAI/relay/commit/5fa573fe3ec8074a84bf81d10ea59837bf40b7bc))

## [0.1.0] — 2026-05-12

> Initial release.

### Added

**Clients**
- `Provider` interface — `Chat`, `StreamChat`, `Ping`, `Name` — composable and mockable
- `AnthropicClient` — Anthropic Messages API with full content block support
- `OpenAIClient` — OpenAI and all OpenAI-compatible providers
- `MockProvider` — testing without API keys (echo / fixed / tool_use / error / max_tokens modes)
- `RelayClient` — thread-safe universal client with cached provider instances

**Streaming**
- SSE parser for Anthropic and OpenAI formats
- Tool call streaming — `input_json_delta` accumulation (Anthropic), index-based accumulation (OpenAI)
- Thinking block streaming (`thinking_delta`)
- `StreamResult` with `Close()` — no goroutine leaks
- Buffered channels (64) with goroutine-owned close

**Reliability**
- Retry — exponential backoff, full jitter, `Retry-After` header support
- `ChatWithContinuation` — auto-retry on `max_tokens` (up to 3 continuations)
- `WithRateLimit` — token bucket rate limiter decorator
- Fallback provider chains with automatic failover on retriable errors
- Provider health checking and success/failure stat tracking

**Caching**
- `AddCacheBreakpoints` — Anthropic `cache_control` on system prompt and conversation prefix
- Semantic caching for repeated queries
- Cache analytics (hit/miss stats)

**Catalog**
- Embedded model catalog — pricing, context windows, max output for 8 providers
- Live fetch from OpenRouter and CanopyWave
- Model tier resolution — opus / sonnet / haiku → concrete model IDs
- Model name canonicalization and marketing display names
- Deprecation warnings per provider

**Config**
- Provider detection from env vars (priority order)
- `~/.decoder/provider.json` config file I/O
- `ApplyProviderConfigToEnv` — applies config to `os.Environ`
- OpenAI-compatible runtime resolution
- Provider profile management

**Advanced**
- Call metrics collector for provider usage tracking
- Role merge utility for message optimization
- Dynamic provider registration with registry freezing
- Weighted provider selection for load balancing
- Batch API support (Anthropic Message Batches)
- Cost estimator for pre-call cost prediction
- Embedding support

**Quality**
- `User-Agent: relay/0.1.0` on all HTTP requests
- Request ID captured from response headers
- 4 KB error body cap — prevents OOM on large error responses
- `"relay: "` prefix on all errors with `%w` wrapping
- Zero external dependencies · Go 1.26
