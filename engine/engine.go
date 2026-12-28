package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/registry"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/llm"
	providercache "github.com/GrayCodeAI/relay/provider/cache"
	"github.com/GrayCodeAI/relay/provider/core"
	provobs "github.com/GrayCodeAI/relay/provider/observability"
	"github.com/GrayCodeAI/relay/provider/resilience"
	"github.com/GrayCodeAI/relay/router"
	"github.com/GrayCodeAI/relay/setup"
)

// ContractVersion is the compatibility version of the host-facing API.
const ContractVersion = "2"

// Options supplies host-owned dependencies. A zero value uses Relay's safe
// defaults. Product-specific paths are deliberately not inferred here.
type Options struct {
	SecretStore        credentials.Store
	StateDir           string
	CatalogPath        string
	ProviderConfigPath string
	// RemoteCatalogURL is the trusted published catalog source used by full
	// refreshes. Empty selects Relay's compiled-in HTTPS catalog URL, never a
	// process-environment override.
	RemoteCatalogURL string
	// CustomGateways is snapshotted per Engine. A non-nil empty slice
	// explicitly declares that the host has no custom gateways.
	CustomGateways []CustomGateway
	// EnableRateLimiting wraps resolved transports with an adaptive rate
	// limiter that backs off when approaching provider limits. Off by default.
	EnableRateLimiting bool
	// RateLimitConfig configures the adaptive rate limiter. Zero value uses
	// sensible defaults (10% threshold, 10s max delay).
	RateLimitConfig resilience.AdaptiveRateLimitConfig
	// EnableCaching wraps resolved transports with a semantic response cache.
	// Only caches deterministic requests (temperature <= threshold). Off by
	// default.
	EnableCaching bool
	// CacheConfig configures the response cache. Zero value uses sensible
	// defaults (5min TTL, 100 entries, 0.5 temperature threshold).
	CacheConfig providercache.CacheConfig
	// AdaptiveRouting optionally enables live EWMA latency/cost/error/cache-aware
	// multi-provider deployment scoring persisted across calls on this Engine.
	AdaptiveRouting AdaptiveRoutingConfig
}

// Engine is Relay's narrow host facade. It is safe for concurrent use when
// the configured SecretStore is safe for concurrent use.
type Engine struct {
	secretStore        credentials.Store
	defaultSecretStore bool
	catalogPath        string
	providerConfigPath string
	remoteCatalogURL   string
	customGateways     map[string]CustomGateway
	resolveTransport   func(context.Context, Route) (core.Provider, error)
	enableRateLimiting bool
	rateLimitConfig    resilience.AdaptiveRateLimitConfig
	enableCaching      bool
	cacheConfig        providercache.CacheConfig
	cacheTelemetry     *provobs.CacheHitTelemetry
	adaptiveScorer     *router.AdaptiveScorer
}

// New constructs a host-facing Relay engine.
func New(opts Options) (*Engine, error) {
	usesDefaultStore := opts.SecretStore == nil
	store := opts.SecretStore
	if store == nil {
		store = credentials.DefaultStore()
	}
	if store == nil {
		return nil, &Error{Code: ErrorInternal, Operation: "new", Message: "relay engine: credential store unavailable"}
	}
	stateDir := strings.TrimSpace(opts.StateDir)
	catalogPath := strings.TrimSpace(opts.CatalogPath)
	providerPath := strings.TrimSpace(opts.ProviderConfigPath)
	if catalogPath == "" && stateDir != "" {
		catalogPath = filepath.Join(stateDir, "model_catalog.json")
	}
	if providerPath == "" && stateDir != "" {
		providerPath = filepath.Join(stateDir, "provider.json")
	}
	if catalogPath == "" {
		catalogPath = catalog.DefaultCachePath()
	}
	if providerPath == "" {
		resolvedProviderPath, err := config.GetProviderConfigPath()
		if err != nil {
			return nil, &Error{Code: ErrorInternal, Operation: "new", Message: err.Error(), Cause: err}
		}
		providerPath = resolvedProviderPath
	}
	remoteCatalogURL := strings.TrimSpace(opts.RemoteCatalogURL)
	if remoteCatalogURL == "" {
		remoteCatalogURL = catalog.SeedCatalogURL
	}
	customGateways, err := customGatewaysForOptions(opts.CustomGateways)
	if err != nil {
		return nil, err
	}
	engine := &Engine{
		secretStore: store, defaultSecretStore: usesDefaultStore,
		catalogPath: catalogPath, providerConfigPath: providerPath, remoteCatalogURL: remoteCatalogURL,
		customGateways:     customGateways,
		enableRateLimiting: opts.EnableRateLimiting,
		rateLimitConfig:    opts.RateLimitConfig,
		enableCaching:      opts.EnableCaching,
		cacheConfig:        opts.CacheConfig,
		cacheTelemetry:     provobs.NewCacheHitTelemetry(),
		adaptiveScorer:     newAdaptiveScorerForEngine(opts.AdaptiveRouting),
	}
	engine.resolveTransport = engine.defaultTransport
	return engine, nil
}

// SelectionRequest asks Relay to resolve a concrete provider/model route.
type SelectionRequest struct {
	Requirements Requirements
	Preference   Preference
}

// Resolve selects a concrete provider/model and verifies known catalog
// requirements before transport construction.
func (e *Engine) Resolve(ctx context.Context, req SelectionRequest) (Route, error) {
	ctx = nonNilContext(ctx)
	selection, err := e.resolveSelection(ctx, req)
	if err != nil {
		return Route{}, err
	}
	return selection, nil
}

// Generate performs a blocking generation through Relay's resolved transport.
func (e *Engine) Generate(ctx context.Context, req GenerateRequest) (*GenerateResponse, error) {
	ctx = nonNilContext(ctx)
	if err := validateGenerateRequest(req); err != nil {
		return nil, err
	}
	route, provider, err := e.resolveProvider(ctx, req)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := requestContext(ctx, req.Limits.Timeout)
	defer cancel()
	resp, err := provider.Chat(callCtx, toClientMessages(req.Messages), toClientOptions(req, route, false))
	if err != nil {
		return nil, classifyRequest(callCtx, "generate", route, err)
	}
	return fromClientResponse(resp, route), nil
}

// Stream starts a normalized streaming generation. The returned stream must be
// closed by the caller. The concrete type is *Stream; the signature returns
// EventStreamer so *Engine satisfies llm.Provider / llm.Generator.
//
// When the concrete *Stream is nil, this returns a typed-nil EventStreamer
// (interface nil) so callers can check stream == nil reliably.
func (e *Engine) Stream(ctx context.Context, req GenerateRequest) (EventStreamer, error) {
	s, err := e.stream(ctx, req)
	if s == nil {
		return nil, err
	}
	return s, err
}

// stream is the concrete implementation used by Stream and by callers that need
// the *Stream type without a type assertion.
func (e *Engine) stream(ctx context.Context, req GenerateRequest) (*Stream, error) {
	ctx = nonNilContext(ctx)
	if err := validateGenerateRequest(req); err != nil {
		return nil, err
	}
	route, provider, err := e.resolveProvider(ctx, req)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := requestContext(ctx, req.Limits.Timeout)
	source, err := streamWithContinuation(callCtx, provider, toClientMessages(req.Messages), toClientOptions(req, route, true), req.Limits)
	if err != nil {
		err = classifyRequest(callCtx, "stream", route, err)
		cancel()
		return nil, err
	}
	return newStream(callCtx, cancel, source, route), nil
}

// ListModels returns provider models through the stable facade.
func (e *Engine) ListModels(ctx context.Context, providerID string, refresh bool) ([]Model, error) {
	ctx = nonNilContext(ctx)
	if gateway, ok := e.customGateway(providerID); ok {
		if gateway.DefaultModel == "" {
			return nil, nil
		}
		return []Model{customGatewayModel(gateway)}, nil
	}
	var snapshot CatalogSnapshot
	var err error
	if refresh {
		snapshot, err = e.RefreshCatalog(ctx, providerID)
	} else {
		snapshot, err = e.Catalog(ctx)
	}
	if err != nil {
		return nil, &Error{Code: ErrorCatalogUnavailable, Operation: "list_models", Provider: providerID, Message: err.Error(), Cause: err}
	}
	requestedProvider := strings.TrimSpace(providerID)
	if requestedProvider == "" {
		return snapshot.Models, nil
	}
	compiled, loadErr := catalog.LoadCatalog(ctx, catalog.LoadCatalogOptions{CachePath: e.catalogPath, RequireCache: true})
	if loadErr != nil {
		return nil, &Error{Code: ErrorCatalogUnavailable, Operation: "list_models", Provider: providerID, Message: loadErr.Error(), Cause: loadErr}
	}
	entries := catalog.ModelEntriesForProvider(compiled, requestedProvider)
	return modelsFromCatalogEntries(compiled, requestedProvider, entries, "cache", refresh, true), nil
}

func modelsFromCatalogEntries(compiled *catalog.CompiledCatalog, requestedProvider string, entries []catalog.ModelCatalogEntry, defaultSource string, metadataMarksLive, enrichCapabilities bool) []Model {
	gatewayID := NormalizeProviderID(requestedProvider)
	catalogProviderID := catalog.CanonicalProviderID(requestedProvider)
	out := make([]Model, 0, len(entries))
	for _, entry := range entries {
		capabilities := append([]string(nil), entry.ServerTools...)
		owner := catalogProviderID
		canonicalID := entry.ID
		if canonical, ok := catalog.CanonicalModelForProviderNative(compiled, requestedProvider, entry.ID); ok {
			canonicalID = canonical
			if enrichCapabilities {
				offering := offeringForProvider(compiled, requestedProvider, canonical, entry.ID)
				capabilities = capabilityNames(offering.Capabilities)
			}
			if resolvedOwner := catalog.ProviderForModel(compiled, canonical); resolvedOwner != "" {
				owner = resolvedOwner
			}
		}
		priceKnown := modelPriceKnown(entry.ID, entry.DisplayName, entry.InputPricePer1M, entry.OutputPricePer1M,
			offeringForProvider(compiled, requestedProvider, canonicalID, entry.ID).Pricing.Status, requestedProvider)
		source := defaultSource
		if metadataMarksLive && len(entry.LiveMetadata) > 0 {
			source = "live"
		}
		m := Model{
			ID: entry.ID, CanonicalID: canonicalID, DisplayName: entry.DisplayName, Description: entry.Description,
			Owner: entry.Owner, ProviderID: owner, GatewayID: gatewayID,
			ContextWindow: entry.ContextWindow, MaxOutputTokens: entry.MaxOutput,
			InputPricePer1M: entry.InputPricePer1M, OutputPricePer1M: entry.OutputPricePer1M,
			PriceKnown:   priceKnown,
			Capabilities: capabilities, Source: source,
			LiveMetadata: append([]byte(nil), entry.LiveMetadata...),
		}
		applyProviderThinkingDefaults(&m)
		out = append(out, m)
	}
	return out
}

// modelPriceKnown reports whether a model's prices can be trusted. Zero prices
// mean free only when the catalog or the name says so or the provider runs on
// the user's computer. Otherwise the provider just did not list a price.
func modelPriceKnown(id, displayName string, input, output float64, status catalog.PricingStatus, providerID string) bool {
	if input > 0 || output > 0 || status == catalog.PricingFree {
		return true
	}
	if spec, ok := registry.SpecByProviderID(providerID); ok && spec.IsLocal {
		return true
	}
	text := strings.ToLower(strings.TrimSpace(id) + " " + strings.TrimSpace(displayName))
	if strings.Contains(text, ":free") || strings.Contains(text, "/free") ||
		strings.HasSuffix(text, "-free") || strings.Contains(text, " free") {
		return true
	}
	return false
}

func offeringForProvider(compiled *catalog.CompiledCatalog, providerID, canonicalID, nativeID string) catalog.ModelOffering {
	spec, ok := registry.SpecByProviderID(providerID)
	if !ok {
		return firstOffering(compiled.OfferingsByCanonicalModel[canonicalID])
	}
	for _, offering := range compiled.OfferingsByDeployment[spec.DeploymentID] {
		if offering.CanonicalModelID == canonicalID && (nativeID == "" || offering.NativeModelID == nativeID) {
			return offering
		}
	}
	return firstOffering(compiled.OfferingsByCanonicalModel[canonicalID])
}

func (e *Engine) resolveProvider(ctx context.Context, req GenerateRequest) (Route, core.Provider, error) {
	route, err := e.resolveSelection(ctx, SelectionRequest{Requirements: req.Requirements, Preference: req.Preference})
	if err != nil {
		return Route{}, nil, err
	}
	provider, err := e.resolveTransport(ctx, route)
	if err != nil {
		return Route{}, nil, classifyRequest(ctx, "resolve_transport", route, err)
	}
	// Guard against a transport that returns (nil, nil): resolveTransport is a
	// pluggable func field (custom gateways can override it), and a nil
	// provider paired with a nil error would nil-panic at the provider.Chat /
	// provider.StreamChat call sites. Surface it as a classified error instead.
	if provider == nil {
		return Route{}, nil, classify("resolve_transport", route,
			fmt.Errorf("resolved transport is nil for provider %q", route.Provider))
	}
	if e.cacheTelemetry != nil {
		provider = provobs.NewCacheTelemetryProvider(provider, e.cacheTelemetry)
	}
	return route, provider, nil
}

func (e *Engine) defaultTransport(ctx context.Context, route Route) (core.Provider, error) {
	if transportProvider, ok, err := e.customGatewayTransport(ctx, route); ok {
		return transportProvider, err
	}
	compiled, cfg, err := e.loadRuntimeState(ctx)
	if err != nil {
		return nil, err
	}
	if e.isPrivateProvider(route.Provider) {
		if err := keepOnlyProvider(cfg, compiled, route.Provider); err != nil {
			return nil, err
		}
	}
	var transportProvider core.Provider
	if e.adaptiveScorer != nil {
		transportProvider, err = setup.DeploymentProviderFromStateWithOptions(cfg, compiled, setup.WithAdaptiveScorer(e.adaptiveScorer))
	} else {
		transportProvider, err = setup.DeploymentProviderFromState(cfg, compiled)
	}
	if err != nil {
		return nil, err
	}
	// Wrap with opt-in middleware: rate limiting first (outermost), then cache.
	if e.enableRateLimiting {
		rlProvider, rlErr := resilience.NewAdaptiveRateLimitProvider(transportProvider, e.rateLimitConfig)
		if rlErr == nil {
			transportProvider = rlProvider
		}
		// On error, proceed without rate limiting rather than failing the request.
	}
	if e.enableCaching {
		transportProvider = providercache.NewCachedProvider(transportProvider, e.cacheConfig)
	}
	return transportProvider, nil
}

func (e *Engine) resolveSelection(ctx context.Context, req SelectionRequest) (Route, error) {
	if route, ok, err := e.resolveCustomSelection(req); ok {
		return route, err
	}
	compiled, cfg, err := e.loadRuntimeState(ctx)
	if err != nil {
		return Route{}, err
	}
	selection := Route{
		Provider:          strings.TrimSpace(req.Preference.PreferredProvider),
		Model:             strings.TrimSpace(req.Preference.PreferredModelID),
		DeploymentRouting: true,
	}
	if selection.Provider == "" {
		selection.Provider = config.ActiveProvider(cfg)
	}
	if selection.Model == "" {
		selection.Model = config.ActiveModel(cfg)
	}
	if selection.Provider == "" && selection.Model != "" {
		selection.Provider = catalog.GatewayForModel(compiled, selection.Model)
		if selection.Provider == "" {
			selection.Provider = catalog.ProviderForModel(compiled, selection.Model)
		}
	}
	// A model asked for by name goes to a provider that serves it, not to the
	// saved private one that doesn't.
	if req.Preference.PreferredProvider == "" && req.Preference.PreferredModelID != "" && e.isPrivateProvider(selection.Provider) {
		if provider := providerOffering(compiled, selection.Model, selection.Provider); provider != "" {
			selection.Provider = provider
		}
	}
	if strings.TrimSpace(selection.Model) != "" {
		err := validateRequirementsFromCatalog(compiled, selection.Model, req.Requirements)
		if err == nil {
			return selection, nil
		}
		// A user-selected exact model is a hard constraint unless fallback was
		// explicitly permitted. Persisted/default selections may be replaced by
		// a capability-compatible route.
		if req.Preference.PreferredModelID != "" && !req.Preference.AllowFallback {
			return Route{}, err
		}
		// A private provider's requests stay with it, on another of its
		// models if one fits.
		if e.isPrivateProvider(selection.Provider) {
			own := req
			own.Preference.PreferredProvider = selection.Provider
			modelID, _ := selectCompatibleModel(compiled, own)
			if modelID == "" {
				return Route{}, err
			}
			selection.Model = modelID
			return selection, nil
		}
	}
	modelID, providerID := selectCompatibleModel(compiled, req)
	if modelID == "" {
		return Route{}, &Error{Code: ErrorCapabilityMismatch, Operation: "resolve", Message: "relay engine: no catalog model satisfies the requested capabilities"}
	}
	selection.Model = modelID
	selection.Provider = providerID
	return selection, nil
}

type modelCandidate struct {
	model    catalog.Model
	offering catalog.ModelOffering
	provider string
	cost     float64
}

func selectCompatibleModel(compiled *catalog.CompiledCatalog, req SelectionRequest) (string, string) {
	if compiled == nil {
		return "", ""
	}
	preferredProvider := catalog.CanonicalProviderID(req.Preference.PreferredProvider)
	var candidates []modelCandidate
	for id, model := range compiled.ModelsByID {
		if req.Requirements.MinimumContext > 0 && model.ContextWindow < req.Requirements.MinimumContext {
			continue
		}
		if !offeringSupports(compiled, id, req.Requirements) {
			continue
		}
		provider := catalog.CanonicalProviderID(catalog.GatewayForModel(compiled, id))
		if provider == "" {
			provider = catalog.CanonicalProviderID(model.ProviderID)
		}
		if preferredProvider != "" && provider != preferredProvider {
			continue
		}
		offering := firstOffering(compiled.OfferingsByCanonicalModel[id])
		cost := offering.Pricing.RatesPer1M["input_tokens"] + offering.Pricing.RatesPer1M["output_tokens"]
		candidates = append(candidates, modelCandidate{model: model, offering: offering, provider: provider, cost: cost})
	}
	if len(candidates) == 0 {
		return "", ""
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		switch req.Preference.Intent {
		case llm.IntentEconomical:
			if a.cost != b.cost {
				return a.cost < b.cost
			}
		case llm.IntentReasoning:
			if a.model.ContextWindow != b.model.ContextWindow {
				return a.model.ContextWindow > b.model.ContextWindow
			}
		case llm.IntentFast:
			// Prefer smaller context windows as a latency proxy: models with
			// smaller context windows tend to have lower TTFT and higher
			// throughput. MaxOutput ascending is a secondary tiebreaker
			// (smaller output caps correlate with lighter models).
			if a.model.ContextWindow != b.model.ContextWindow {
				return a.model.ContextWindow < b.model.ContextWindow
			}
			if a.model.MaxOutput != b.model.MaxOutput {
				return a.model.MaxOutput < b.model.MaxOutput
			}
		}
		return a.model.ID < b.model.ID
	})
	return candidates[0].model.ID, candidates[0].provider
}

func validateGenerateRequest(req GenerateRequest) error {
	if len(req.Messages) == 0 {
		return invalid("generate", "relay engine: at least one message is required")
	}
	for _, message := range req.Messages {
		if strings.TrimSpace(message.Role) == "" {
			return invalid("generate", "relay engine: every message requires a role")
		}
	}
	if req.Limits.MaxOutputTokens < 0 {
		return invalid("generate", "relay engine: max output tokens cannot be negative")
	}
	if req.Limits.MaxContinuations < 0 || req.Limits.MaxTotalOutputTokens < 0 {
		return invalid("generate", "relay engine: continuation limits cannot be negative")
	}
	if req.Requirements.MinimumContext < 0 {
		return invalid("generate", "relay engine: minimum context cannot be negative")
	}
	return nil
}

func validateRequirementsFromCatalog(compiled *catalog.CompiledCatalog, modelID string, req Requirements) error {
	if req.MinimumContext <= 0 && !req.Tools && !req.Vision && !req.StructuredJSON && !req.Reasoning {
		return nil
	}
	if compiled == nil {
		return &Error{Code: ErrorCatalogUnavailable, Operation: "validate_capabilities", Model: modelID, Message: "relay engine: catalog unavailable for capability validation"}
	}
	canonical, ok := compiled.CanonicalModelForAliasOrID(modelID)
	if !ok {
		canonical = modelID
	}
	model, ok := compiled.ModelsByID[canonical]
	if !ok {
		return &Error{Code: ErrorModelUnavailable, Operation: "validate_capabilities", Model: modelID, Message: fmt.Sprintf("relay engine: model %q is not in the catalog", modelID)}
	}
	if req.MinimumContext > 0 && model.ContextWindow < req.MinimumContext {
		return &Error{Code: ErrorCapabilityMismatch, Operation: "validate_capabilities", Model: canonical, Message: fmt.Sprintf("relay engine: model %q has context window %d, need at least %d", canonical, model.ContextWindow, req.MinimumContext)}
	}
	if req.Tools || req.Vision || req.StructuredJSON || req.Reasoning {
		if !offeringSupports(compiled, canonical, req) {
			return &Error{Code: ErrorCapabilityMismatch, Operation: "validate_capabilities", Model: canonical, Message: fmt.Sprintf("relay engine: model %q does not satisfy requested capabilities", canonical)}
		}
	}
	return nil
}

func offeringSupports(compiled *catalog.CompiledCatalog, modelID string, req Requirements) bool {
	offerings := compiled.OfferingsByCanonicalModel[modelID]
	if len(offerings) == 0 {
		return !req.Tools && !req.Vision && !req.StructuredJSON && !req.Reasoning
	}
	for _, offering := range offerings {
		caps := offering.Capabilities
		if req.Tools && caps.FunctionCalling != catalog.CapabilitySupported {
			continue
		}
		if req.Vision && caps.ImageInput != catalog.CapabilitySupported {
			continue
		}
		if req.StructuredJSON && caps.StructuredOutput != catalog.CapabilitySupported {
			continue
		}
		if req.Reasoning && caps.ExplicitThinkingBudget != catalog.CapabilitySupported && caps.AdaptiveThinking != catalog.CapabilitySupported && caps.Effort != catalog.CapabilitySupported {
			continue
		}
		return true
	}
	return false
}

func requestContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
