# Credential setup: reflect (face) + relay (brain)

**Principle:** Reflect renders UI only. Relay owns providers, keys, validation, catalog, models.

See also: [DYNAMIC-MODEL-DISCOVERY.md](./DYNAMIC-MODEL-DISCOVERY.md)

## Importing legacy files

Hosts can call `engine.MigrateEnvFileCredentials(ctx)` to import `env` and
`.env` from `~/.decoder` and `~/.hawk`. The count includes exact matches
already in the keychain. Relay removes each source only after verifying
its entries against the keychain and checking the file again.

If the call fails, leave the remaining files in place. Resolve any
conflicting values, move unrelated settings to a separate file, or unlock
the keychain as needed. Retry the same call to finish the import. Relay
writes `~/.decoder/.legacy-env-migrated` after all files succeed.

## Supported providers (29 — from `catalog/registry`)

| Provider | ID | Credential | Picker models |
|----------|-----|------------|---------------|
| Anthropic | `anthropic` | `ANTHROPIC_API_KEY` | live `/v1/models` only |
| OpenAI | `openai` | `OPENAI_API_KEY` | live `/v1/models` only |
| Google Gemini | `gemini` | `GEMINI_API_KEY` | live models API only |
| DeepSeek | `deepseek` | `DEEPSEEK_API_KEY` | live `/models` only |
| OpenRouter | `openrouter` | `OPENROUTER_API_KEY` | live `/models` only |
| xAI (Grok) | `grok` | `XAI_API_KEY` | live `/v1/models` only |
| Z.AI — Coding Plan | `zai_coding` | `ZAI_CODING_API_KEY` | live `/models` only |
| Z.AI — Pay-as-you-go | `zai_payg` | `ZAI_API_KEY` | live `/models` only |
| CanopyWave | `canopywave` | `CANOPYWAVE_API_KEY` | live `/models` only |
| OpenCode Go | `opencodego` | `OPENCODEGO_API_KEY` | live `/models` only |
| Kimi (Moonshot) | `kimi` | `MOONSHOT_API_KEY` | live `/models` only |
| Azure OpenAI | `azure` | `AZURE_OPENAI_API_KEY` | live deployments |
| Amazon Bedrock | `bedrock` | `AWS_SECRET_ACCESS_KEY` (+ `AWS_ACCESS_KEY_ID`, region) | live model list |
| Vertex AI | `vertex` | `VERTEX_ACCESS_TOKEN` (+ project/region) | live model list |
| Concentrate AI | `concentrate` | `CONCENTRATE_API_KEY` | live model list |
| OpenGateway | `opengateway` | `OPENGATEWAY_API_KEY` | live model list |
| StepFun | `stepfun` | `STEP_API_KEY` | live model list |
| Agnes AI | `agnes` | `AGNES_API_KEY` | live model list |
| LongCat | `longcat` | `LONGCAT_API_KEY` | live model list |
| Fireworks AI | `fireworks` | `FIREWORKS_API_KEY` | live model list |
| Reflection AI | `reflection` | `REFLECTION_API_KEY` | live model list |
| Poolside | `poolside` | `POOLSIDE_API_KEY` | live model list |
| Groq | `groq` | `GROQ_API_KEY` | live model list |
| ClinePass | `clinepass` | `CLINE_API_KEY` | live model list |
| Xiaomi (MiMo) Pay-as-you-go | `xiaomi_mimo_payg` | `XIAOMI_MIMO_PAYG_API_KEY` | `https://api.xiaomimimo.com/v1` (`sk-` keys) |
| Xiaomi (MiMo) Token Plan | `xiaomi_mimo_token_plan` | `XIAOMI_MIMO_TOKEN_PLAN_API_KEY` | region: `cn` / `sgp` / `ams` (`tp-` keys) |
| MiniMax (minimax) Token Plan | `minimax_token_plan` | `MINIMAX_TOKEN_PLAN_API_KEY` | `https://api.minimax.io/v1` |
| MiniMax (minimax) Pay-as-you-go | `minimax_payg` | `MINIMAX_PAYG_API_KEY` | `https://api.minimax.io/v1` |
| Ollama (local) | `ollama` | `OLLAMA_BASE_URL` | live `/api/tags` only |

Single source: `relay/catalog/registry/providers.go`

### Xiaomi MiMo (two gateways, one key each)

MiMo exposes **OpenAI-compatible** and **Anthropic-compatible** APIs on the same host. You store **one API key per product** (not separate OpenAI vs Anthropic keys). Chat uses OpenAI first; Anthropic compat is a fallback on retryable errors (401/403/5xx/timeout).

| Product | Gateway ID | Env var | Key shape (hint only) | OpenAI base | Anthropic base |
|---------|------------|---------|----------------------|-------------|----------------|
| Pay-as-you-go | `xiaomi_mimo_payg` | `XIAOMI_MIMO_PAYG_API_KEY` | `sk-*` | `https://api.xiaomimimo.com/v1` | `https://api.xiaomimimo.com/anthropic` |
| Token Plan | `xiaomi_mimo_token_plan` | `XIAOMI_MIMO_TOKEN_PLAN_API_KEY` | `tp-*` | `https://token-plan-{cn,sgp,ams}.xiaomimimo.com/v1` | `https://token-plan-{cn,sgp,ams}.xiaomimimo.com/anthropic` |

Token Plan region (`cn`, `sgp`, `ams`) is stored in Relay's `provider.json` in the user config directory as `xiaomi_mimo_token_plan_region`. Reflect `/config` prompts for region before key paste on the Token Plan row.

**Auth:** `api-key` header on probe, live fetch, and chat; OpenAI paths also retry once with `Authorization: Bearer` on HTTP 401 (per [OpenAI API](https://platform.xiaomimimo.com/docs/en-US/api/chat/openai-api)).

**Paths (must match Console / docs):**

| Protocol | Pay-as-you-go | Token Plan (per region) |
|----------|---------------|-------------------------|
| OpenAI | `POST https://api.xiaomimimo.com/v1/chat/completions` | `POST {token-plan-*}/v1/chat/completions` |
| Anthropic | `POST https://api.xiaomimimo.com/anthropic/v1/messages` | `POST {token-plan-*}/anthropic/v1/messages` |

Relay stores Anthropic **base** as `…/anthropic` (no `/v1`); `AnthropicClient` appends `/v1/messages`, matching [Anthropic API](https://platform.xiaomimimo.com/docs/en-US/api/chat/anthropic-api) and the Python SDK `base_url="https://api.xiaomimimo.com/anthropic"`.

**Legacy:** `xiaomi_mimo` / `XIAOMI_MIMO_API_KEY` / keychain account `xiaomi_mimo_api_key` migrate to pay-as-you-go (`XIAOMI_MIMO_PAYG_API_KEY` / `xiaomi_mimo_payg_api_key`) on load and startup.

**Code:** `relay/catalog/xiaomi/` (URLs), `relay/provider/adapters/mimo.go` (dual-protocol client), `reflect/cmd/chat_config_region.go` (region UI).

**Not implemented (out of scope):** ASR/TTS ([Speech Recognition](https://platform.xiaomimimo.com/docs/en-US/api/audio/Speech-Recognition), speech synthesis guides), web-search billing plugins, user toggle for Anthropic-primary routing.

Official: [Token Plan quick access](https://platform.xiaomimimo.com/docs/en-US/price/tokenplan/quick-access), [Pay-as-you-go](https://platform.xiaomimimo.com/docs/en-US/price/pay-as-you-go), [First API call](https://platform.xiaomimimo.com/docs/en-US/quick-start/first-api-call).

### API keys (no prefix rules)

Setup is **gateway-first**: pick the gateway on the Gateways tab, paste any non-empty secret (min length 8; placeholders rejected). Relay does **not** validate or infer provider from key prefixes (`sk-ant-`, `tp-`, etc.). Live probe runs only for the selected gateway.

## Flow

```
/config hub (Keys tab — provider first)
  → Select gateway (Add key · Anthropic, …) → paste API key → SaveCredential (single probe) → Models tab
  → Ollama local  → URL → SaveCredential → Discover → ListModels (live) → pick model
  → Pick model    → ListModels (auto) when credentials exist
```

## Host API (reflect integrates through `relay/engine`)

- `(*engine.Engine).ResolveCredential` / `SaveCredential`
- `(*engine.Engine).ApplyCredentials`
- `(*engine.Engine).ListModels` / `ListLiveModels` — registry-driven live vs cache
- `config.LocalCredentialInference("ollama")`
- `engine.FormatSetupError(provider, err)`

## Adding a new provider

1. Add one `ProviderSpec` row in `catalog/registry/providers.go`
2. Implement fetcher in `catalog/live/fetchers.go` and register in `Registry`
3. Add deployment row to remote catalog JSON (metadata only; picker uses live list)
4. No reflect changes (registry-driven `/config`)
