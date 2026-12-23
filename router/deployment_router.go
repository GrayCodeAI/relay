package router

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
	"github.com/GrayCodeAI/relay/types"
)

type DeploymentChoice struct {
	DeploymentID string `json:"deployment_id"`
	Weight       int    `json:"weight"`
}

type RoutingStage struct {
	Deployments []DeploymentChoice `json:"deployments"`
	Retries     int                `json:"retries,omitempty"`
}

type RoutingPolicy struct {
	Default   []RoutingStage            `json:"default,omitempty"`
	Providers map[string][]RoutingStage `json:"providers,omitempty"`
	Models    map[string][]RoutingStage `json:"models,omitempty"`
}

type DeploymentAdapter struct {
	DeploymentID  string
	Provider      core.Provider
	ModelMappings map[string]string
}

// CircuitBreakerConfig holds tunable circuit breaker parameters.
type CircuitBreakerConfig struct {
	Threshold int           `json:"threshold"` // failures before opening (default 5)
	Cooldown  time.Duration `json:"cooldown"`  // time before half-open (default 30s)
}

// DefaultCircuitBreakerConfig returns production defaults.
func DefaultCircuitBreakerConfig() CircuitBreakerConfig {
	return CircuitBreakerConfig{
		Threshold: 5,
		Cooldown:  30 * time.Second,
	}
}

type DeploymentRouterOptions struct {
	Catalog        *catalog.CompiledCatalog
	Deployments    map[string]DeploymentAdapter
	Routing        RoutingPolicy
	CircuitBreaker *CircuitBreakerConfig // optional, defaults applied if nil
	// Breakers, when set, outlives this router: a host that builds a router
	// per request passes the same set each time. CircuitBreaker is then unused.
	Breakers *CircuitBreakers
	// Provider is the provider the user chose: its deployments are tried
	// before anyone else's. A policy written for the exact model still wins.
	Provider string
	Adaptive *AdaptiveScorer // optional; enables EWMA latency/cost/error/cache-aware selection
}

type DeploymentRouter struct {
	catalog     *catalog.CompiledCatalog
	deployments map[string]DeploymentAdapter
	routing     RoutingPolicy
	provider    string
	adaptive    *AdaptiveScorer
	statsMu     sync.RWMutex
	stats       map[string]*atomic.Int64
	breakers    *CircuitBreakers
}

var _ core.Provider = (*DeploymentRouter)(nil)

func NewDeploymentRouter(opts DeploymentRouterOptions) (*DeploymentRouter, error) {
	if opts.Catalog == nil {
		return nil, fmt.Errorf("deployment router: catalog is required")
	}
	if len(opts.Deployments) == 0 {
		return nil, fmt.Errorf("deployment router: at least one deployment is required")
	}
	deployments := make(map[string]DeploymentAdapter, len(opts.Deployments))
	stats := make(map[string]*atomic.Int64, len(opts.Deployments))
	for id, adapter := range opts.Deployments {
		if adapter.DeploymentID == "" {
			adapter.DeploymentID = id
		}
		if adapter.DeploymentID != id {
			return nil, fmt.Errorf("deployment router: deployment key %q does not match adapter %q", id, adapter.DeploymentID)
		}
		if adapter.Provider == nil {
			return nil, fmt.Errorf("deployment router: deployment %q has nil provider", id)
		}
		if opts.Catalog.DeploymentsByID[id].ID == "" {
			return nil, fmt.Errorf("deployment router: deployment %q is not in catalog", id)
		}
		adapter.ModelMappings = cloneStrings(adapter.ModelMappings)
		deployments[id] = adapter
		stats[id] = &atomic.Int64{}
	}
	breakers := opts.Breakers
	if breakers == nil {
		cbConfig := DefaultCircuitBreakerConfig()
		if opts.CircuitBreaker != nil {
			cbConfig = *opts.CircuitBreaker
		}
		breakers = NewCircuitBreakers(cbConfig)
	}
	router := &DeploymentRouter{
		catalog:     opts.Catalog,
		deployments: deployments,
		routing:     cloneRoutingPolicy(opts.Routing),
		provider:    catalog.CanonicalProviderID(strings.TrimSpace(opts.Provider)),
		adaptive:    opts.Adaptive,
		stats:       stats,
		breakers:    breakers,
	}
	return router, nil
}

func (r *DeploymentRouter) Name() string {
	return "deployment-router"
}

func (r *DeploymentRouter) Ping(ctx context.Context) error {
	var lastErr error
	for _, id := range sortedDeploymentIDs(r.deployments) {
		if err := r.deployments[id].Provider.Ping(ctx); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr != nil {
		return fmt.Errorf("deployment router: all deployments failed ping: %w", lastErr)
	}
	return fmt.Errorf("deployment router: no deployments configured")
}

func (r *DeploymentRouter) Chat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.RelayResponse, error) {
	target, err := r.resolveTarget(opts.Model)
	if err != nil {
		return nil, err
	}
	var lastErr error
	attemptsMade := 0
	stages := r.routeFor(target.canonicalModelID)
	failed, insisted := map[string]bool{}, map[string]bool{}
	busy := "" // the first deployment that failed, but only for now
	for stageIndex := 0; stageIndex < len(stages); stageIndex++ {
		stage := stages[stageIndex]
		choices := r.eligibleChoices(target, stage, opts)
		if len(choices) == 0 {
			lastErr = r.noChoiceError(stageIndex, stage)
			continue
		}
		attempts := stage.Retries + 1
		if attempts < 1 {
			attempts = 1
		}
		// Track the deployment that just failed this stage so the next attempt
		// prefers a different deployment when one is available, instead of
		// re-selecting the same dead endpoint up to stage.Retries times.
		recentlyFailed := ""
		for attempt := 0; attempt < attempts; attempt++ {
			choice, admitted := r.acquireDeploymentChoice(target, choices, recentlyFailed)
			if !admitted {
				lastErr = fmt.Errorf("stage %d has no available deployments", stageIndex)
				break
			}
			attemptCtx, err := r.attemptContext(ctx, target, opts, choice.DeploymentID, choices, stages[stageIndex+1:], failed, insisted, attempt, attempts)
			if err != nil {
				r.getCircuitBreaker(choice.DeploymentID).Release()
				return nil, err
			}
			attemptsMade++
			start := time.Now()
			resp, err := r.chatWithDeployment(attemptCtx, messages, opts, target, choice.DeploymentID)
			if err == nil {
				r.recordSuccess(choice.DeploymentID)
				var usage *core.RelayUsage
				if resp != nil {
					usage = resp.Usage
				}
				r.recordAdaptiveSuccess(target, choice.DeploymentID, elapsedDurationMs(start), 0, usage)
				attachResponseRoute(resp, r.deploymentRoute(opts, target, choice.DeploymentID, attemptsMade))
				return resp, nil
			}
			lastErr = err
			if ctx.Err() != nil {
				// The caller cancelled or its deadline passed: stop, and do not
				// count the failure against the deployment.
				r.getCircuitBreaker(choice.DeploymentID).Release()
				return nil, err
			}
			r.recordFailure(choice.DeploymentID, err)
			failed[choice.DeploymentID] = true
			if !IsTransient(err) {
				if busy == "" && !ShouldTryNextDeployment(err) {
					return nil, err
				}
				stages, busy = afterRefusal(stages, stageIndex, err, busy), ""
				break
			}
			if busy == "" {
				busy = choice.DeploymentID
			}
			recentlyFailed = choice.DeploymentID
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no route configured")
	}
	return nil, fmt.Errorf("deployment router: all deployments failed for %q: %w", target.canonicalModelID, lastErr)
}

// retryPause bounds the wait before a deployment is tried again.
const (
	retryPauseBase = 250 * time.Millisecond
	retryPauseMax  = 2 * time.Second
)

// attemptContext prepares one attempt on deploymentID. While a later attempt
// could go to a deployment that has not failed yet, the client of this one does
// not retry by itself: the stage's Retries alone say how often it is tried.
// Otherwise it does so once per request, which insisted keeps track of. A
// deployment that just failed gets a moment before it is tried again.
func (r *DeploymentRouter) attemptContext(ctx context.Context, target deploymentTarget, opts core.ChatOptions, deploymentID string, choices []DeploymentChoice, later []RoutingStage, failed, insisted map[string]bool, attempt, attempts int) (context.Context, error) {
	untried := func(choices []DeploymentChoice) bool {
		return slices.ContainsFunc(choices, func(c DeploymentChoice) bool {
			return c.DeploymentID != deploymentID && !failed[c.DeploymentID]
		})
	}
	another := attempt+1 < attempts && untried(choices) || slices.ContainsFunc(later, func(stage RoutingStage) bool {
		return untried(r.eligibleChoices(target, stage, opts))
	})
	if !another && !insisted[deploymentID] {
		insisted[deploymentID] = true
		return ctx, nil
	}
	if failed[deploymentID] {
		pause := time.NewTimer(types.BackoffDelay(max(attempt-1, 0), retryPauseBase, retryPauseMax))
		defer pause.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-pause.C:
		}
	}
	return core.WithoutRetries(ctx), nil
}

// afterRefusal returns the route to follow once a deployment of stageIndex
// refused the request for good. If an earlier one was only busy, it was given
// up quickly because this one seemed able to stand in, so it is asked again at
// the end, now with its client's retries.
func afterRefusal(stages []RoutingStage, stageIndex int, refusal error, busy string) []RoutingStage {
	if !ShouldTryNextDeployment(refusal) {
		stages = stages[:stageIndex+1]
	}
	if busy == "" {
		return stages
	}
	return append(slices.Clip(stages), RoutingStage{Deployments: []DeploymentChoice{{DeploymentID: busy, Weight: 100}}})
}

func (r *DeploymentRouter) StreamChat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.StreamResult, error) {
	target, err := r.resolveTarget(opts.Model)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	out := make(chan core.RelayStreamEvent, 64)
	go func() {
		defer close(out)
		var lastErr error
		var lastRoute *llm.ResolvedRoute
		attemptsMade := 0
		stages := r.routeFor(target.canonicalModelID)
		failed, insisted := map[string]bool{}, map[string]bool{}
		busy := "" // the first deployment that failed, but only for now
		for stageIndex := 0; stageIndex < len(stages); stageIndex++ {
			stage := stages[stageIndex]
			choices := r.eligibleChoices(target, stage, opts)
			if len(choices) == 0 {
				lastErr = r.noChoiceError(stageIndex, stage)
				continue
			}
			attempts := stage.Retries + 1
			if attempts < 1 {
				attempts = 1
			}
			// Prefer a different deployment than the one that just failed
			// this stage, instead of re-selecting the same dead endpoint
			// up to stage.Retries times.
			recentlyFailed := ""
			for attempt := 0; attempt < attempts; attempt++ {
				choice, admitted := r.acquireDeploymentChoice(target, choices, recentlyFailed)
				if !admitted {
					lastErr = fmt.Errorf("stage %d has no available deployments", stageIndex)
					break
				}
				attemptCtx, err := r.attemptContext(streamCtx, target, opts, choice.DeploymentID, choices, stages[stageIndex+1:], failed, insisted, attempt, attempts)
				if err != nil {
					r.getCircuitBreaker(choice.DeploymentID).Release()
					return
				}
				attemptsMade++
				route := r.deploymentRoute(opts, target, choice.DeploymentID, attemptsMade)
				lastRoute = route
				if !sendRouterEvent(streamCtx, out, core.RelayStreamEvent{Type: "route_changed", Route: route}) {
					r.getCircuitBreaker(choice.DeploymentID).Release()
					return
				}
				fallback, err := r.streamWithDeployment(attemptCtx, out, messages, opts, target, choice.DeploymentID, *route)
				if err == nil {
					r.recordSuccess(choice.DeploymentID)
					return
				}
				if streamCtx.Err() != nil {
					// The caller cancelled or its deadline passed. Only the
					// caller's context decides this: an upstream timeout also
					// matches context.DeadlineExceeded but must fail over. No
					// failover and no breaker failure; the coordinated wrapper
					// around this stream emits the terminal cancelled event.
					r.getCircuitBreaker(choice.DeploymentID).Release()
					return
				}
				lastErr = err
				r.recordFailure(choice.DeploymentID, err)
				failed[choice.DeploymentID] = true
				if !fallback {
					if !streamFailureForwarded(err) {
						sendRouterEvent(streamCtx, out, routerErrorEvent(err, route))
					}
					return
				}
				if !isRetryableStreamFailure(err) {
					if busy == "" && !ShouldTryNextDeployment(err) {
						sendRouterEvent(streamCtx, out, routerErrorEvent(err, route))
						return
					}
					stages, busy = afterRefusal(stages, stageIndex, err, busy), ""
					break
				}
				if busy == "" {
					busy = choice.DeploymentID
				}
				recentlyFailed = choice.DeploymentID
			}
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("no route configured")
		}
		sendRouterEvent(streamCtx, out, routerErrorEvent(
			fmt.Errorf("deployment router: all deployments failed for %q: %w", target.canonicalModelID, lastErr), lastRoute,
		))
	}()
	return core.CoordinateStreamResult(ctx, llm.NewStreamResult(out, "", cancel)), nil
}

func (r *DeploymentRouter) Stats() map[string]int64 {
	r.statsMu.RLock()
	defer r.statsMu.RUnlock()
	out := make(map[string]int64, len(r.stats))
	for id, counter := range r.stats {
		out[id] = counter.Load()
	}
	return out
}

// RouteCandidate is a deployment a request for a model may be sent to.
type RouteCandidate struct {
	// Stage counts from 0; a stage is tried once every earlier one failed.
	Stage        int
	DeploymentID string
	ProviderID   string
	Weight       int
	Offering     catalog.ModelOffering
	// Paused is set while the deployment's circuit breaker is open.
	Paused bool
}

// Candidates lists the deployments a request for model may be sent to, in the
// order of their stages, without calling any of them.
func (r *DeploymentRouter) Candidates(model string) ([]RouteCandidate, error) {
	target, err := r.resolveTarget(model)
	if err != nil {
		return nil, err
	}
	var out []RouteCandidate
	for i, stage := range r.routeFor(target.canonicalModelID) {
		for _, choice := range stage.Deployments {
			offering, _, err := r.resolveOffering(target, choice.DeploymentID)
			if err != nil || choice.Weight <= 0 {
				continue
			}
			out = append(out, RouteCandidate{
				Stage: i, DeploymentID: choice.DeploymentID, Weight: choice.Weight, Offering: offering,
				ProviderID: catalog.ProviderForDeployment(r.catalog, choice.DeploymentID),
				Paused:     !r.getCircuitBreaker(choice.DeploymentID).Ready(),
			})
		}
	}
	return out, nil
}

type deploymentTarget struct {
	canonicalModelID string
	nativeHint       string
}

func (r *DeploymentRouter) resolveTarget(requested string) (deploymentTarget, error) {
	if requested == "" {
		return deploymentTarget{}, fmt.Errorf("deployment router: model is required")
	}
	requested = strings.TrimSpace(requested)
	// Prefer offerings on configured deployments over global aliases (native mimo-v2.5-pro → xiaomi token plan).
	if target, ok := r.resolveViaConfiguredDeployments(requested); ok {
		return target, nil
	}
	if canonical, ok := r.catalog.CanonicalModelForAliasOrID(requested); ok {
		return deploymentTarget{canonicalModelID: canonical}, nil
	}
	var matches []string
	for _, offering := range r.catalog.Catalog.Offerings {
		if offering.NativeModelID == requested || offering.ID == requested {
			matches = append(matches, offering.CanonicalModelID)
		}
	}
	for _, adapter := range r.deployments {
		for canonical, native := range adapter.ModelMappings {
			if native == requested {
				matches = append(matches, canonical)
			}
		}
	}
	matches = uniqueStrings(matches)
	if len(matches) == 1 {
		return deploymentTarget{canonicalModelID: matches[0]}, nil
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		return deploymentTarget{}, fmt.Errorf("deployment router: model %q is ambiguous: %s", requested, strings.Join(matches, ", "))
	}
	if strings.Contains(requested, "/") {
		return deploymentTarget{canonicalModelID: requested, nativeHint: requested}, nil
	}
	return deploymentTarget{}, &core.CodedError{Snapshot: core.FailureSnapshot{
		Code:    core.FailureCodeUnknownModel,
		Message: fmt.Sprintf("deployment router: model %q is not in catalog", requested),
	}}
}

func (r *DeploymentRouter) resolveViaConfiguredDeployments(requested string) (deploymentTarget, bool) {
	var matches []string
	for depID := range r.deployments {
		for _, offering := range r.catalog.OfferingsByDeployment[depID] {
			if offering.NativeModelID == requested || offering.CanonicalModelID == requested {
				matches = append(matches, offering.CanonicalModelID)
			}
		}
	}
	matches = uniqueStrings(matches)
	if len(matches) != 1 {
		return deploymentTarget{}, false
	}
	return deploymentTarget{canonicalModelID: matches[0]}, true
}

func (r *DeploymentRouter) routeFor(canonicalModelID string) []RoutingStage {
	if explicit := r.routing.Models[canonicalModelID]; len(explicit) > 0 {
		return appendAutomaticFallback(cloneRoutingStages(explicit), r.automaticStages(canonicalModelID))
	}
	return r.providerFirst(r.policyStages(canonicalModelID))
}

// providerFirst moves the chosen provider's deployments ahead of the others,
// keeping the order within each group.
func (r *DeploymentRouter) providerFirst(stages []RoutingStage) []RoutingStage {
	if r.provider == "" {
		return stages
	}
	var own, others []RoutingStage
	for _, stage := range stages {
		var mine, rest []DeploymentChoice
		for _, choice := range stage.Deployments {
			if catalog.CanonicalProviderID(catalog.ProviderForDeployment(r.catalog, choice.DeploymentID)) == r.provider {
				mine = append(mine, choice)
			} else {
				rest = append(rest, choice)
			}
		}
		if len(mine) > 0 {
			own = append(own, RoutingStage{Deployments: mine, Retries: stage.Retries})
		}
		if len(rest) > 0 {
			others = append(others, RoutingStage{Deployments: rest, Retries: stage.Retries})
		}
	}
	return append(own, others...)
}

// policyStages is the provider or default policy for a model, then every other
// deployment that serves it.
func (r *DeploymentRouter) policyStages(canonicalModelID string) []RoutingStage {
	var stages []RoutingStage
	providerID := ownerProviderID(canonicalModelID)
	if model := r.catalog.ModelsByID[canonicalModelID]; model.ID != "" {
		providerID = model.ProviderID
	}
	if providerID != "" {
		if explicit, ok := r.routing.Providers[providerID]; ok && len(explicit) > 0 {
			stages = cloneRoutingStages(explicit)
		} else {
			for key, explicit := range r.routing.Providers {
				if catalog.CanonicalProviderID(key) == providerID && len(explicit) > 0 {
					stages = cloneRoutingStages(explicit)
					break
				}
			}
		}
	}
	if len(stages) == 0 {
		if r.routing.Default != nil {
			stages = cloneRoutingStages(r.routing.Default)
		} else {
			return r.automaticStages(canonicalModelID)
		}
	}
	return appendAutomaticFallback(stages, r.automaticStages(canonicalModelID))
}

func (r *DeploymentRouter) automaticStages(canonicalModelID string) []RoutingStage {
	var choices []DeploymentChoice
	for _, id := range sortedDeploymentIDs(r.deployments) {
		if _, _, err := r.resolveOffering(deploymentTarget{canonicalModelID: canonicalModelID}, id); err == nil {
			choices = append(choices, DeploymentChoice{DeploymentID: id, Weight: 100})
		}
	}
	if len(choices) == 0 {
		return nil
	}
	return []RoutingStage{{Deployments: choices}}
}

func (r *DeploymentRouter) eligibleChoices(target deploymentTarget, stage RoutingStage, opts core.ChatOptions) []DeploymentChoice {
	var choices []DeploymentChoice
	var toolCapable []DeploymentChoice
	requiredTools := requestedServerTools(opts.Tools)
	for _, choice := range stage.Deployments {
		if choice.DeploymentID == "" || choice.Weight <= 0 {
			continue
		}
		// Filtering must not reserve the single half-open probe.
		if cb := r.getCircuitBreaker(choice.DeploymentID); !cb.Ready() {
			continue
		}
		offering, _, err := r.resolveOffering(target, choice.DeploymentID)
		if err != nil {
			continue
		}
		choices = append(choices, choice)
		if len(requiredTools) == 0 || offeringSupportsTools(offering, requiredTools) {
			toolCapable = append(toolCapable, choice)
		}
	}
	if len(requiredTools) > 0 && len(toolCapable) > 0 {
		return toolCapable
	}
	return choices
}

// acquireDeploymentChoice selects and reserves an available deployment. A
// different request may claim a half-open probe after filtering, so selection
// retries the remaining candidates before giving up.
func (r *DeploymentRouter) acquireDeploymentChoice(target deploymentTarget, choices []DeploymentChoice, exclude string) (DeploymentChoice, bool) {
	remaining := append([]DeploymentChoice(nil), choices...)
	for len(remaining) > 0 {
		var choice DeploymentChoice
		if r.adaptive != nil {
			selected, ok := r.adaptive.Select(r.adaptiveCandidates(target, remaining), exclude)
			if ok {
				for _, c := range remaining {
					if c.DeploymentID == selected.ID {
						choice = c
						break
					}
				}
			}
		}
		if choice.DeploymentID == "" {
			choice = selectDeploymentChoice(remaining, exclude)
		}
		if r.getCircuitBreaker(choice.DeploymentID).Allow() {
			return choice, true
		}
		for i, candidate := range remaining {
			if candidate.DeploymentID == choice.DeploymentID {
				remaining = append(remaining[:i], remaining[i+1:]...)
				break
			}
		}
	}
	return DeploymentChoice{}, false
}

func (r *DeploymentRouter) adaptiveCandidates(target deploymentTarget, choices []DeploymentChoice) []AdaptiveCandidate {
	cands := make([]AdaptiveCandidate, 0, len(choices))
	for _, choice := range choices {
		cand := AdaptiveCandidate{
			ID:         choice.DeploymentID,
			BaseWeight: choice.Weight,
		}
		if offering, _, err := r.resolveOffering(target, choice.DeploymentID); err == nil {
			cand.InputCostPer1M, cand.OutputCostPer1M, cand.CacheReadCostPer1 = offeringRatesPer1M(offering)
			cand.Free = offering.Pricing.Status == catalog.PricingFree || r.catalog.DeploymentsByID[choice.DeploymentID].Local
		}
		cands = append(cands, cand)
	}
	return cands
}

func (r *DeploymentRouter) recordAdaptiveSuccess(target deploymentTarget, deploymentID string, latencyMs, ttftMs float64, usage *core.RelayUsage) {
	if r.adaptive == nil {
		return
	}
	var inCost, outCost, cacheCost float64
	if offering, _, err := r.resolveOffering(target, deploymentID); err == nil {
		inCost, outCost, cacheCost = offeringRatesPer1M(offering)
	}
	r.adaptive.RecordSuccess(deploymentID, latencyMs, ttftMs, usage, inCost, outCost, cacheCost)
}

func offeringRatesPer1M(offering catalog.ModelOffering) (inputPer1M, outputPer1M, cacheReadPer1M float64) {
	if len(offering.Pricing.RatesPer1M) == 0 {
		return 0, 0, 0
	}
	inputPer1M = offering.Pricing.RatesPer1M["input_tokens"]
	outputPer1M = offering.Pricing.RatesPer1M["output_tokens"]
	cacheReadPer1M = offering.Pricing.RatesPer1M["cache_read_input_tokens"]
	if cacheReadPer1M == 0 {
		cacheReadPer1M = offering.Pricing.RatesPer1M["cached_input_tokens"]
	}
	return inputPer1M, outputPer1M, cacheReadPer1M
}

func (r *DeploymentRouter) getCircuitBreaker(deploymentID string) *CircuitBreaker {
	return r.breakers.get(deploymentID)
}

// noChoiceError explains why no deployment of a stage can take a request.
func (r *DeploymentRouter) noChoiceError(stageIndex int, stage RoutingStage) error {
	for _, choice := range stage.Deployments {
		if choice.Weight > 0 && !r.getCircuitBreaker(choice.DeploymentID).Ready() {
			return fmt.Errorf("stage %d: deployment %q is temporarily unavailable: paused after repeated failures", stageIndex, choice.DeploymentID)
		}
	}
	return fmt.Errorf("stage %d has no eligible deployments", stageIndex)
}

func (r *DeploymentRouter) chatWithDeployment(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions, target deploymentTarget, deploymentID string) (*core.RelayResponse, error) {
	offering, adapter, err := r.resolveOffering(target, deploymentID)
	if err != nil {
		return nil, err
	}
	nativeOpts := optsForOffering(opts, offering)
	return adapter.Provider.Chat(ctx, messages, nativeOpts)
}

// deploymentRoute describes the deployment that served (or is serving) a
// request, so hosts can attribute usage and price to the actual backend.
//
// The provider keeps the caller's spelling ("gemini", not "google") unless
// the deployment belongs to someone else.
func (r *DeploymentRouter) deploymentRoute(opts core.ChatOptions, target deploymentTarget, deploymentID string, attempts int) *llm.ResolvedRoute {
	provider := strings.TrimSpace(opts.Provider)
	if owner := catalog.ProviderForDeployment(r.catalog, deploymentID); owner != "" && catalog.CanonicalProviderID(provider) != catalog.CanonicalProviderID(owner) {
		provider = owner
	}
	if provider == "" {
		provider = ownerProviderID(target.canonicalModelID)
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = target.canonicalModelID
	}
	return &llm.ResolvedRoute{
		Provider: provider, Model: model, DeploymentRouting: true,
		DeploymentID: deploymentID, Attempts: attempts,
	}
}

// attachResponseRoute fills the response route from the router's view without
// overwriting anything the deployment already reported.
func attachResponseRoute(resp *core.RelayResponse, route *llm.ResolvedRoute) {
	if resp == nil || route == nil {
		return
	}
	if resp.Route == nil {
		resp.Route = route
		return
	}
	merged := *resp.Route
	if merged.Provider == "" {
		merged.Provider = route.Provider
	}
	if merged.Model == "" {
		merged.Model = route.Model
	}
	if !merged.DeploymentRouting {
		merged.DeploymentRouting = route.DeploymentRouting
	}
	if merged.DeploymentID == "" {
		merged.DeploymentID = route.DeploymentID
	}
	if merged.Attempts < route.Attempts {
		merged.Attempts = route.Attempts
	}
	resp.Route = &merged
}

func sendRouterEvent(ctx context.Context, out chan<- core.RelayStreamEvent, event core.RelayStreamEvent) bool {
	select {
	case out <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

// deploymentStreamError is a stream failure a deployment reported. It keeps
// the event's ErrorInfo so breaker accounting and the router's own terminal
// event do not have to re-parse the message.
type deploymentStreamError struct {
	message string
	info    *llm.StreamErrorInfo
	// forwarded is set when the failing event was already sent downstream.
	forwarded bool
}

func (e *deploymentStreamError) Error() string { return e.message }

func streamFailureForwarded(err error) bool {
	var streamErr *deploymentStreamError
	return errors.As(err, &streamErr) && streamErr.forwarded
}

// isRetryableStreamFailure extends IsTransient with the kinds a deployment
// reported in-band: an upstream timeout or an unavailable deployment is worth
// trying elsewhere even when its message matches no transient pattern.
func isRetryableStreamFailure(err error) bool {
	var streamErr *deploymentStreamError
	if errors.As(err, &streamErr) && streamErr.info != nil {
		switch streamErr.info.Kind {
		case llm.ErrKindTimeout, llm.ErrKindUnavailable:
			return true
		}
	}
	return IsTransient(err)
}

// routerErrorEvent builds the router's terminal error event. It is only used
// while the caller's context is live, so it never reports a cancellation.
func routerErrorEvent(err error, route *llm.ResolvedRoute) core.RelayStreamEvent {
	event := core.RelayStreamEvent{Type: "error", Route: cloneResolvedRoute(route)}
	if err != nil {
		event.Error = err.Error()
	}
	var streamErr *deploymentStreamError
	if !errors.As(err, &streamErr) {
		event.Cause = err
	} else if streamErr.info != nil {
		info := *streamErr.info
		event.ErrorInfo = &info
	}
	return event
}

// isStreamFailureEvent reports whether a deployment event ends its stream
// with a failure. Warning-marked "error" events are non-fatal diagnostics
// (for example a reasoning-only response) that precede the real terminal,
// matching provider/core and the engine.
func isStreamFailureEvent(event core.RelayStreamEvent) bool {
	return event.Type == "error" && event.Warning == "" || event.Type == "cancelled" || event.Type == "canceled"
}

// providerFailureEvent normalizes a failure a deployment reported while the
// caller's context is still live. A "cancelled" event or a canceled kind here
// comes from a context the deployment owns (for example an adapter-side
// timeout), so it is an upstream failure the router may fail over from, not
// the caller's cancellation.
func providerFailureEvent(event core.RelayStreamEvent, deploymentID string) core.RelayStreamEvent {
	cancelled := event.Type == "cancelled" || event.Type == "canceled"
	event.Type = "error"
	if event.Error == "" {
		event.Error = fmt.Sprintf("deployment %q stream failed", deploymentID)
	}
	if event.ErrorInfo == nil && !cancelled {
		return event
	}
	info := llm.StreamErrorInfo{Kind: llm.ErrKindCanceled}
	if event.ErrorInfo != nil {
		info = *event.ErrorInfo
	}
	switch info.Kind {
	case llm.ErrKindCanceled:
		info.Kind, info.Retryable = llm.ErrKindUnavailable, true
	case llm.ErrKindTimeout:
		info.Retryable = true
	}
	event.ErrorInfo = &info
	return event
}

func cloneResolvedRoute(route *llm.ResolvedRoute) *llm.ResolvedRoute {
	if route == nil {
		return nil
	}
	cloned := *route
	return &cloned
}

func (r *DeploymentRouter) streamWithDeployment(ctx context.Context, out chan<- core.RelayStreamEvent, messages []core.RelayMessage, opts core.ChatOptions, target deploymentTarget, deploymentID string, route llm.ResolvedRoute) (fallback bool, err error) {
	offering, adapter, err := r.resolveOffering(target, deploymentID)
	if err != nil {
		return true, err
	}
	nativeOpts := optsForOffering(opts, offering)
	start := time.Now()
	stream, err := adapter.Provider.StreamChat(ctx, messages, nativeOpts)
	if err != nil {
		return true, err
	}
	if stream == nil {
		return true, fmt.Errorf("deployment %q returned a nil stream", deploymentID)
	}
	defer stream.Close()
	emitted := false
	var buffered []core.RelayStreamEvent
	var ttftMs float64
	var mergedUsage *core.RelayUsage
	annotate := func(event core.RelayStreamEvent) core.RelayStreamEvent {
		if event.Route == nil {
			event.Route = cloneResolvedRoute(&route)
		}
		return event
	}
	flush := func() bool {
		for _, event := range buffered {
			if !sendRouterEvent(ctx, out, event) {
				return false
			}
		}
		buffered = nil
		return true
	}
	for event := range stream.Events {
		event = annotate(event)
		if ttftMs == 0 {
			switch {
			case event.TTFTms > 0:
				ttftMs = float64(event.TTFTms)
			case event.TTFT > 0:
				ttftMs = float64(event.TTFT)
			case isOutputEvent(event):
				ttftMs = elapsedDurationMs(start)
			}
		}
		if event.Usage != nil {
			mergedUsage = core.MergeUsage(mergedUsage, event.Usage)
		}
		if isStreamFailureEvent(event) {
			if ctx.Err() != nil {
				// The caller cancelled or its deadline passed; the deployment
				// is only reporting the consequence.
				return false, ctx.Err()
			}
			event = providerFailureEvent(event, deploymentID)
			failure := &deploymentStreamError{message: event.Error, info: event.ErrorInfo}
			if emitted {
				failure.forwarded = sendRouterEvent(ctx, out, event)
				return false, failure
			}
			return true, failure
		}
		if isOutputEvent(event) {
			if !emitted {
				// It answers again: let others in now, not when the stream ends.
				r.getCircuitBreaker(deploymentID).Release()
			}
			emitted = true
			if !flush() || !sendRouterEvent(ctx, out, event) {
				return false, ctx.Err()
			}
			continue
		}
		if event.Type == "done" {
			if !flush() || !sendRouterEvent(ctx, out, event) {
				return false, ctx.Err()
			}
			r.recordAdaptiveSuccess(target, deploymentID, elapsedDurationMs(start), ttftMs, mergedUsage)
			return false, nil
		}
		if emitted {
			// Usage, TTFT and provider-block events arrive between output
			// events; only done ends a successful stream.
			if !sendRouterEvent(ctx, out, event) {
				return false, ctx.Err()
			}
			continue
		}
		// Before output, hold non-output events so a failover leaves no
		// trace of the failed deployment.
		buffered = append(buffered, event)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if emitted {
		return false, &deploymentStreamError{
			message: fmt.Sprintf("deployment %q stream ended after output without done", deploymentID),
			info:    &llm.StreamErrorInfo{Kind: llm.ErrKindTruncated, Retryable: true},
		}
	}
	return true, &deploymentStreamError{
		message: fmt.Sprintf("deployment %q stream ended before output", deploymentID),
		info:    &llm.StreamErrorInfo{Kind: llm.ErrKindUnavailable, Retryable: true},
	}
}

func (r *DeploymentRouter) resolveOffering(target deploymentTarget, deploymentID string) (catalog.ModelOffering, DeploymentAdapter, error) {
	adapter, ok := r.deployments[deploymentID]
	if !ok {
		return catalog.ModelOffering{}, DeploymentAdapter{}, fmt.Errorf("deployment %q is not configured", deploymentID)
	}
	if offering, ok := r.catalog.OfferingForDeployment(target.canonicalModelID, deploymentID); ok {
		if nativeID := adapter.ModelMappings[target.canonicalModelID]; nativeID != "" {
			offering.NativeModelID = nativeID
			offering.ID = deploymentID + ":" + nativeID
		}
		return offering, adapter, nil
	}
	for _, tmpl := range r.catalog.TemplatesByCanonicalModel[target.canonicalModelID] {
		if tmpl.DeploymentID != deploymentID {
			continue
		}
		nativeID := adapter.ModelMappings[target.canonicalModelID]
		if nativeID == "" {
			return catalog.ModelOffering{}, DeploymentAdapter{}, fmt.Errorf("deployment %q requires model mapping for %q", deploymentID, target.canonicalModelID)
		}
		return materializeTemplate(tmpl, nativeID), adapter, nil
	}
	if target.nativeHint != "" {
		deployment := r.catalog.DeploymentsByID[deploymentID]
		if deployment.ID != "" && deployment.NativeModelIDSource == catalog.NativeModelIDDiscovered {
			return catalog.ModelOffering{
				ID:               deploymentID + ":" + target.nativeHint,
				CanonicalModelID: target.canonicalModelID,
				DeploymentID:     deploymentID,
				NativeModelID:    nativeModelHintForDeployment(target.nativeHint, deployment),
				Pricing:          catalog.Pricing{Status: catalog.PricingUnknown},
			}, adapter, nil
		}
	}
	return catalog.ModelOffering{}, DeploymentAdapter{}, fmt.Errorf("deployment %q cannot serve %q", deploymentID, target.canonicalModelID)
}

func materializeTemplate(tmpl catalog.ModelOfferingTemplate, nativeID string) catalog.ModelOffering {
	return catalog.ModelOffering{
		ID:               tmpl.DeploymentID + ":" + nativeID,
		CanonicalModelID: tmpl.CanonicalModelID,
		DeploymentID:     tmpl.DeploymentID,
		NativeModelID:    nativeID,
		Capabilities:     tmpl.Capabilities,
		Pricing:          tmpl.Pricing,
		Provenance:       tmpl.Provenance,
	}
}

func optsForOffering(opts core.ChatOptions, offering catalog.ModelOffering) core.ChatOptions {
	copied := opts
	copied.Model = offering.NativeModelID
	copied.Provider = offering.DeploymentID
	if len(copied.Tools) > 0 {
		copied.Tools = filterTools(copied.Tools, offering)
	}
	return copied
}

func filterTools(tools []core.RelayTool, offering catalog.ModelOffering) []core.RelayTool {
	if len(offering.Capabilities.ServerTools) == 0 {
		return tools
	}
	filtered := make([]core.RelayTool, 0, len(tools))
	for _, tool := range tools {
		if offering.Capabilities.ServerTools[tool.Name] == catalog.CapabilityUnsupported ||
			offering.Capabilities.ServerTools[tool.Name] == catalog.CapabilityUnknown {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func requestedServerTools(tools []core.RelayTool) []string {
	seen := map[string]bool{}
	var out []string
	for _, tool := range tools {
		if tool.Name == "" || seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		out = append(out, tool.Name)
	}
	sort.Strings(out)
	return out
}

func offeringSupportsTools(offering catalog.ModelOffering, tools []string) bool {
	for _, tool := range tools {
		if offering.Capabilities.ServerTools[tool] != catalog.CapabilitySupported {
			return false
		}
	}
	return true
}

// selectDeploymentChoice picks a deployment from choices using weighted random
// selection. The deployment whose ID equals exclude is skipped when more than
// one option is available, so a retry after a failure prefers a different
// endpoint instead of hammering the same dead one.
func selectDeploymentChoice(choices []DeploymentChoice, exclude string) DeploymentChoice {
	if len(choices) == 1 {
		return choices[0]
	}
	alternatives := choices
	if exclude != "" {
		filtered := make([]DeploymentChoice, 0, len(choices))
		for _, c := range choices {
			if c.DeploymentID != exclude {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) > 0 {
			alternatives = filtered
		}
	}
	total := 0
	for _, choice := range alternatives {
		total += choice.Weight
	}
	if total <= 0 {
		return alternatives[0]
	}
	n := rand.IntN(total) // #nosec G404 -- non-cryptographic weighted load-balancing choice, not a security decision
	for _, choice := range alternatives {
		n -= choice.Weight
		if n < 0 {
			return choice
		}
	}
	return alternatives[len(alternatives)-1]
}

func isOutputEvent(event core.RelayStreamEvent) bool {
	return event.Content != "" || event.Thinking != "" || event.ToolCall != nil || event.Type == "content" || event.Type == "thinking" || event.Type == "tool_call"
}

func ownerProviderID(canonicalModelID string) string {
	owner, _, _ := strings.Cut(canonicalModelID, "/")
	return catalog.CanonicalProviderID(owner)
}

func nativeModelHintForDeployment(model string, deployment catalog.Deployment) string {
	if deployment.ID == "openrouter" {
		if native, ok := strings.CutPrefix(model, "openrouter/"); ok {
			return native
		}
		return model
	}
	if native, ok := strings.CutPrefix(model, deployment.ProviderID+"/"); ok {
		return native
	}
	return model
}

func sortedDeploymentIDs(deployments map[string]DeploymentAdapter) []string {
	ids := make([]string, 0, len(deployments))
	for id := range deployments {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func appendAutomaticFallback(stages, automatic []RoutingStage) []RoutingStage {
	if len(automatic) == 0 {
		return stages
	}
	tried := map[string]bool{}
	for _, stage := range stages {
		for _, choice := range stage.Deployments {
			tried[choice.DeploymentID] = true
		}
	}
	var remaining []DeploymentChoice
	for _, stage := range automatic {
		for _, choice := range stage.Deployments {
			if choice.DeploymentID == "" || choice.Weight <= 0 || tried[choice.DeploymentID] {
				continue
			}
			remaining = append(remaining, choice)
			tried[choice.DeploymentID] = true
		}
	}
	if len(remaining) == 0 {
		return stages
	}
	return append(stages, RoutingStage{Deployments: remaining, Retries: 1})
}

func cloneRoutingPolicy(policy RoutingPolicy) RoutingPolicy {
	return RoutingPolicy{
		Default:   cloneRoutingStages(policy.Default),
		Providers: cloneRoutingStageMap(policy.Providers),
		Models:    cloneRoutingStageMap(policy.Models),
	}
}

func cloneRoutingStageMap(in map[string][]RoutingStage) map[string][]RoutingStage {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]RoutingStage, len(in))
	for key, stages := range in {
		out[key] = cloneRoutingStages(stages)
	}
	return out
}

func cloneRoutingStages(stages []RoutingStage) []RoutingStage {
	if stages == nil {
		return nil
	}
	out := make([]RoutingStage, len(stages))
	for i, stage := range stages {
		out[i].Retries = stage.Retries
		out[i].Deployments = append([]DeploymentChoice(nil), stage.Deployments...)
	}
	return out
}

func cloneStrings(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (r *DeploymentRouter) recordSuccess(deploymentID string) {
	r.statsMu.RLock()
	counter := r.stats[deploymentID]
	r.statsMu.RUnlock()
	if counter != nil {
		counter.Add(1)
	}
	if cb := r.getCircuitBreaker(deploymentID); cb != nil {
		cb.Success()
	}
}

// recordFailure records a deployment failure on its circuit breaker when the
// error says something about the deployment's health. Callers must not pass a
// failure caused by the caller's own cancellation or deadline.
func (r *DeploymentRouter) recordFailure(deploymentID string, err error) {
	if !shouldRecordBreakerFailure(err) {
		r.getCircuitBreaker(deploymentID).Release()
		return
	}
	if cb := r.getCircuitBreaker(deploymentID); cb != nil {
		cb.Failure()
	}
	if r.adaptive != nil {
		r.adaptive.RecordFailure(deploymentID)
	}
}

// shouldRecordBreakerFailure reports whether err describes the deployment's
// health. A deadline that reaches it is the deployment timing out (net/http's
// Client.Timeout matches context.DeadlineExceeded), because callers filter out
// their own cancellation first.
func shouldRecordBreakerFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var streamErr *deploymentStreamError
	if errors.As(err, &streamErr) && streamErr.info != nil {
		switch streamErr.info.Kind {
		case llm.ErrKindTimeout, llm.ErrKindUnavailable, llm.ErrKindTruncated:
			return true
		case llm.ErrKindRateLimited, llm.ErrKindAuth, llm.ErrKindContextExceeded,
			llm.ErrKindContentFiltered, llm.ErrKindInvalidRequest, llm.ErrKindCanceled:
			return false
		}
		// Internal or unknown kinds fall through to the message checks.
	}
	var providerErr *core.RelayError
	if errors.As(err, &providerErr) {
		if providerErr.StatusCode == 0 {
			return true
		}
		switch providerErr.StatusCode {
		case 500, 502, 503, 504, 529:
			return true
		default:
			return false
		}
	}
	message := strings.ToLower(err.Error())
	for _, code := range []string{"500", "502", "503", "504", "529"} {
		if strings.Contains(message, "http "+code) || strings.Contains(message, "http/"+code) || strings.Contains(message, "status "+code) || strings.Contains(message, "code "+code) {
			return true
		}
	}
	if strings.Contains(message, "429") || strings.Contains(message, "rate limit") {
		return false
	}
	return strings.Contains(message, "connection") || strings.Contains(message, "transport") || strings.Contains(message, "unavailable") || strings.Contains(message, "bad gateway") || strings.Contains(message, "service unavailable")
}
