package discover

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/registry"
	relaycfg "github.com/GrayCodeAI/relay/config"
)

func appendSourceSuffix(source, suffix string) string {
	if source == "embedded" || source == catalog.BootstrapSource() || source == "cache-fallback" {
		if source == "cache-fallback" {
			return "cache-fallback+" + suffix
		}
		return suffix
	}
	return source + "+" + suffix
}

// liveDeploymentIDs returns the set of deployment IDs referenced by
// the offerings in a live-discovered catalog, so the caller can
// replace them in the base catalog.
func liveDeploymentIDs(v1Catalog catalog.Catalog) []string {
	var ids []string
	seen := map[string]bool{}
	for _, o := range v1Catalog.Offerings {
		if o.DeploymentID != "" && !seen[o.DeploymentID] {
			seen[o.DeploymentID] = true
			ids = append(ids, o.DeploymentID)
		}
	}
	return ids
}

// Options configures catalog discovery: published catalog + live provider APIs via API keys.
type Options struct {
	catalog.LoadCatalogOptions
	Credentials               catalog.Credentials
	DisableCredentialFallback bool
}

// Run loads the deployment-aware catalog, optionally refreshes the remote catalog,
// merges live provider model lists when API keys are supplied, writes the cache,
// and returns the compiled catalog.
func Run(ctx context.Context, opts Options) (*catalog.RefreshResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runMu.Lock()
	defer runMu.Unlock()
	return run(ctx, opts)
}

func run(ctx context.Context, opts Options) (*catalog.RefreshResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.CachePath == "" {
		opts.CachePath = catalog.DefaultCachePath()
	}

	var base *catalog.Catalog
	source := "embedded"
	refreshed := false
	remoteRefreshed := false
	remoteError := ""
	var liveProviders []catalog.LiveProviderEnrichment

	if opts.RefreshRemote {
		loadOpts := opts.LoadCatalogOptions
		loadOpts.RemoteURL = catalog.ResolvedRemoteCatalogURL(opts.RemoteURL)
		remote, err := catalog.FetchRemoteCatalog(ctx, loadOpts)
		if err != nil {
			remoteError = err.Error()
			if compiled, ok := catalog.LoadValidCatalogCache(opts.CachePath); ok && compiled.Catalog != nil {
				base = compiled.Catalog
				source = "cache-fallback"
			} else {
				bootstrap := catalog.BootstrapCatalog()
				base = &bootstrap
				source = catalog.BootstrapSource()
			}
		} else {
			base = remote
			source = "remote"
			refreshed = true
			remoteRefreshed = true
			opts.RemoteURL = loadOpts.RemoteURL
		}
	} else {
		compiled, err := catalog.LoadCatalog(ctx, opts.LoadCatalogOptions)
		if err != nil {
			return nil, fmt.Errorf("catalog discover: load: %w", err)
		}
		base = compiled.Catalog
		if base != nil && base.Provenance != nil && base.Provenance.Source != "" {
			source = base.Provenance.Source
		}
	}

	if base == nil {
		bootstrap := catalog.BootstrapCatalog()
		base = &bootstrap
		source = catalog.BootstrapSource()
	}
	catalog.EnsureDeploymentEnvFallbacks(base)
	catalog.EnsureCredentialRegistryInCatalog(base)

	env := opts.Credentials.Env()
	if len(env) == 0 && !opts.DisableCredentialFallback {
		env = relaycfg.DiscoveryCredentials(ctx).Env()
	}
	if len(env) > 0 {
		v1Catalog, enrichment := catalog.FetchLiveProviderCatalogWithContext(ctx, env)
		liveProviders = enrichment
		if remoteRefreshed {
			keepUnansweredModels(base, opts.CachePath, env, liveDeploymentIDs(v1Catalog))
		}
		if liveEnrichmentSucceeded(enrichment) {
			base = MergeCatalogWithPolicy(base, &v1Catalog, MergePolicy{
				PreferLive:                 true,
				ReplaceDeploymentOfferings: liveDeploymentIDs(v1Catalog),
			})
			now := time.Now().UTC().Truncate(time.Second)
			base.GeneratedAt = now
			base.StaleAfter = now.Add(catalog.LiveStaleDuration)
			if base.Provenance == nil {
				base.Provenance = &catalog.Provenance{}
			}
			source = appendSourceSuffix(source, "providers")
			base.Provenance.Source = source
			base.Provenance.ObservedAt = now
		}
	}

	catalog.PruneUnreferencedDeployments(base)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := catalog.WriteCatalogCache(opts.CachePath, base); err != nil {
		return nil, fmt.Errorf("catalog discover: write cache: %w", err)
	}
	compiled, err := catalog.CompileCatalog(base)
	if err != nil {
		return nil, fmt.Errorf("catalog discover: compile: %w", err)
	}
	if len(compiled.ModelsByID) == 0 {
		return nil, fmt.Errorf("catalog discover: no models available (remote fetch and live APIs returned nothing; check network and API keys)")
	}
	return &catalog.RefreshResult{
		Compiled:        compiled,
		CachePath:       opts.CachePath,
		Source:          source,
		RemoteURL:       opts.RemoteURL,
		Refreshed:       refreshed || liveEnrichmentSucceeded(liveProviders),
		RemoteRefreshed: remoteRefreshed,
		RemoteError:     remoteError,
		LiveProviders:   liveProviders,
		StaleAfter:      base.StaleAfter,
	}, nil
}

// keepUnansweredModels adds to a new published list the saved models of every
// provider that has a key but did not answer now.
func keepUnansweredModels(base *catalog.Catalog, cachePath string, env map[string]string, answered []string) {
	cached, ok := catalog.LoadValidCatalogCache(cachePath)
	if !ok {
		return
	}
	unanswered := map[string]bool{}
	for _, key := range registry.LiveFetcherKeys() {
		if spec, ok := registry.SpecForLiveFetcher(key); ok && registry.CredentialPresent(spec, registry.ScopedProviderEnv(spec, env)) {
			unanswered[spec.DeploymentID] = !slices.Contains(answered, spec.DeploymentID)
		}
	}
	saved := cached.Catalog
	kept := catalog.Catalog{
		Providers: saved.Providers, Protocols: saved.Protocols, Deployments: saved.Deployments,
		Models: map[string]catalog.Model{}, Aliases: map[string]string{},
	}
	for _, offering := range saved.Offerings {
		if unanswered[offering.DeploymentID] {
			kept.Offerings = append(kept.Offerings, offering)
			kept.Models[offering.CanonicalModelID] = saved.Models[offering.CanonicalModelID]
		}
	}
	for alias, id := range saved.Aliases {
		if _, ok := kept.Models[id]; ok {
			kept.Aliases[alias] = id
		}
	}
	MergeCatalog(base, &kept)
}

func liveEnrichmentSucceeded(enrichment []catalog.LiveProviderEnrichment) bool {
	for _, provider := range enrichment {
		if provider.Error == "" && provider.ModelCount > 0 {
			return true
		}
	}
	return false
}
