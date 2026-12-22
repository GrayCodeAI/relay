package engine

import (
	"context"
	"io/fs"
	"os"
	"sync"

	"github.com/GrayCodeAI/relay/catalog"
)

// catalogCache keeps the compiled catalog until its file changes. Parsing and
// compiling it took most of the time Relay added to a request.
type catalogCache struct {
	mu       sync.Mutex
	file     fs.FileInfo
	compiled *catalog.CompiledCatalog
}

// loadCatalog returns the compiled catalog, which all requests share and
// nobody may change. Without a valid file it fails if required, and returns
// the built-in one otherwise.
func (e *Engine) loadCatalog(ctx context.Context, required bool) (*catalog.CompiledCatalog, error) {
	c := &e.catalogCache
	c.mu.Lock()
	defer c.mu.Unlock()
	// Looked at before reading: if the file is replaced in between, the next
	// request sees another file and reads again.
	file, err := os.Stat(e.catalogPath)
	if err == nil {
		if c.compiled != nil && os.SameFile(file, c.file) && file.ModTime().Equal(c.file.ModTime()) && file.Size() == c.file.Size() {
			return c.compiled, nil
		}
		if compiled, ok := catalog.LoadValidCatalogCache(e.catalogPath); ok {
			c.file, c.compiled = file, compiled
			return compiled, nil
		}
	}
	return catalog.LoadCatalog(ctx, catalog.LoadCatalogOptions{CachePath: e.catalogPath, RequireCache: required})
}
