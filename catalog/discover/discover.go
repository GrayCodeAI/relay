package discover

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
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

	var saved *catalog.Catalog // the list as the last refresh left it
	if compiled, ok := catalog.LoadValidCatalogCache(opts.CachePath); ok {
		saved = compiled.Catalog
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
			if saved != nil {
				base = saved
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
		if saved != nil && remoteRefreshed {
			keepUnansweredModels(base, saved, env, liveDeploymentIDs(v1Catalog))
			keepModelIDs(&v1Catalog, saved)
		}
		keepModelIDs(&v1Catalog, base)
		keepKnownDetails(&v1Catalog, base)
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
func keepUnansweredModels(base, saved *catalog.Catalog, env map[string]string, answered []string) {
	unanswered := map[string]bool{}
	for _, key := range registry.LiveFetcherKeys() {
		if spec, ok := registry.SpecForLiveFetcher(key); ok && registry.CredentialPresent(spec, registry.ScopedProviderEnv(spec, env)) {
			unanswered[spec.DeploymentID] = !slices.Contains(answered, spec.DeploymentID)
		}
	}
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
	keepModelIDs(&kept, base)
	MergeCatalog(base, &kept)
}

// keepModelIDs calls the models in list as known does and turns their former
// ids into aliases. A selection is saved by model id, but a provider's API does
// not say which id the published list uses, and that list may rename a model.
func keepModelIDs(list, known *catalog.Catalog) {
	ids := make(map[string]string, len(known.Offerings))
	for _, offering := range known.Offerings {
		ids[offering.ID] = offering.CanonicalModelID
	}
	renamed := map[string]string{}
	models := make(map[string]catalog.Model, len(list.Models))
	for i, offering := range list.Offerings {
		model := list.Models[offering.CanonicalModelID]
		if id := ids[offering.ID]; id != "" && id != model.ID {
			renamed[model.ID] = id
			model.ID, model.ProviderID = id, known.Models[id].ProviderID
			list.Offerings[i].CanonicalModelID = id
		}
		if _, listed := models[model.ID]; !listed || fromOwnProvider(model) {
			models[model.ID] = model
		}
	}
	list.Models = models
	for alias, id := range list.Aliases {
		if now, ok := renamed[id]; ok {
			list.Aliases[alias] = now
		}
	}
	maps.Copy(list.Aliases, renamed)
}

// fromOwnProvider reports whether a listed model is described by the company
// that serves it, not by a gateway that offers it too.
func fromOwnProvider(model catalog.Model) bool {
	return strings.HasPrefix(model.ID, catalog.CanonicalProviderID(model.ProviderID)+"/")
}

// unnamed reports whether a list gave only the id of a model.
func unnamed(model catalog.Model) bool {
	return model.Name == model.ID || strings.HasSuffix(model.ID, "/"+model.Name)
}

// keepKnownDetails fills what a provider's API leaves out, often everything but
// the id, with what known says about the same model. A gateway's answer about
// another company's model only fills gaps itself.
func keepKnownDetails(list, known *catalog.Catalog) {
	for id, model := range list.Models {
		other, ok := known.Models[id]
		if !ok {
			continue
		}
		if !fromOwnProvider(model) {
			model, other = other, model
		}
		if unnamed(model) && !unnamed(other) {
			model.Name = other.Name
		}
		model.Family = cmp.Or(model.Family, other.Family)
		model.ContextWindow = cmp.Or(model.ContextWindow, other.ContextWindow)
		model.MaxOutput = cmp.Or(model.MaxOutput, other.MaxOutput)
		if len(model.Aliases) == 0 {
			model.Aliases = other.Aliases
		}
		list.Models[id] = model
	}
	offerings := make(map[string]catalog.ModelOffering, len(known.Offerings))
	for _, offering := range known.Offerings {
		offerings[offering.ID] = offering
	}
	for i, offering := range list.Offerings {
		if before, ok := offerings[offering.ID]; ok {
			if offering.Pricing.Status == catalog.PricingUnknown {
				list.Offerings[i].Pricing = before.Pricing
			}
			list.Offerings[i].Capabilities = mergeCapabilities(before.Capabilities, offering.Capabilities)
		}
	}
}

func liveEnrichmentSucceeded(enrichment []catalog.LiveProviderEnrichment) bool {
	for _, provider := range enrichment {
		if provider.Error == "" && provider.ModelCount > 0 {
			return true
		}
	}
	return false
}
