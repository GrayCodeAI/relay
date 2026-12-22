package catalog

import "errors"

// ErrCatalogCacheRequired is returned when no valid ~/.relay/model_catalog.json exists.
// Refreshing the catalog (relay refresh / reflect models refresh) creates it.
var ErrCatalogCacheRequired = errors.New("model catalog cache required")
