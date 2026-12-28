package credentials

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// CombinedStore persists secrets in the OS secret store (macOS Keychain / Linux Secret Service).
type CombinedStore struct {
	Keychain Store
	mu       sync.RWMutex
	cache    map[string]combinedCacheEntry
	// A write invalidates any cache fills already in flight. Avoid holding
	// the cache lock across potentially slow OS keychain calls.
	generation uint64
}

// combinedCacheEntry caches a decrypted secret in memory for a short TTL
// (2s) to avoid repeated OS keychain round-trips on hot paths.
//
// Security tradeoff: plaintext secrets in heap memory are readable via core
// dumps or process inspection tools (gops, /proc/pid/mem). This is accepted
// because (a) the TTL is very short, (b) the alternative — a keychain call
// per credential lookup — adds measurable latency to every LLM request, and
// (c) the process already holds the secret in transit for the HTTP request.
// Go's string immutability prevents explicit zeroing; if stronger guarantees
// are needed, switch to a []byte-based cache with manual memclr on eviction.
type combinedCacheEntry struct {
	secret   string
	found    bool
	cachedAt time.Time
}

const combinedGetCacheTTL = 2 * time.Second

func NewCombinedStore() *CombinedStore {
	return &CombinedStore{
		Keychain: newPlatformKeyringStore(),
	}
}

func (c *CombinedStore) Set(ctx context.Context, account, secret string) error {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil
	}
	if c.Keychain == nil {
		return ErrKeychainUnavailable
	}
	if err := c.Keychain.Set(ctx, account, secret); err != nil {
		return fmt.Errorf("%w: %s", err, KeyringUnavailableHelp())
	}
	c.invalidateAccount(account)
	return nil
}

func (c *CombinedStore) Get(ctx context.Context, account string) (string, error) {
	if c.Keychain == nil {
		return "", ErrNotFound
	}
	secret, generation, ok := c.cachedGet(account)
	if ok {
		if secret == "" {
			return "", ErrNotFound
		}
		return secret, nil
	}
	secret, err := c.Keychain.Get(ctx, account)
	if err == nil {
		c.storeCachedGet(account, secret, true, generation)
		return secret, nil
	}
	if err == ErrNotFound {
		c.storeCachedGet(account, "", false, generation)
	}
	return secret, err
}

func (c *CombinedStore) Delete(ctx context.Context, account string) error {
	if c.Keychain == nil {
		return nil
	}
	err := c.Keychain.Delete(ctx, account)
	if err == nil {
		c.invalidateAccount(account)
	}
	return err
}

func (c *CombinedStore) cachedGet(account string) (string, uint64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.cache[c.cacheKey(account)]
	if !ok || time.Since(entry.cachedAt) >= combinedGetCacheTTL {
		return "", c.generation, false
	}
	if !entry.found {
		return "", c.generation, true
	}
	return entry.secret, c.generation, true
}

func (c *CombinedStore) storeCachedGet(account, secret string, found bool, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != generation {
		return
	}
	if c.cache == nil {
		c.cache = make(map[string]combinedCacheEntry)
	}
	c.cache[c.cacheKey(account)] = combinedCacheEntry{
		secret:   strings.TrimSpace(secret),
		found:    found,
		cachedAt: time.Now(),
	}
}

func (c *CombinedStore) invalidateAccount(account string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	delete(c.cache, c.cacheKey(account))
}

func (c *CombinedStore) cacheKey(account string) string {
	return strings.ToLower(strings.TrimSpace(account))
}
