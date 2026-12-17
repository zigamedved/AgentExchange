package platform

import (
	"fmt"
	"sync"
	"time"
)

// DefaultSignatureFreshness is how far x-ax-ts may drift from now, and how
// long a used (from, nonce) pair is remembered. Five minutes is long enough
// for clock skew and short enough that a captured signed call cannot be
// billed again for long.
const DefaultSignatureFreshness = 5 * time.Minute

// DefaultNonceCacheLimit is the maximum number of live entries in the
// default in-memory cache. When the cache is full, new signed calls are
// rejected instead of dropping a nonce that is still inside its ttl.
const DefaultNonceCacheLimit = 65536

// NonceCache remembers recent (from, nonce) pairs so a verified signature
// cannot be accepted twice. Implementations must expire entries.
//
// The default implementation is process-local. A restart forgets every pair,
// so the same signed call can be accepted again until its timestamp leaves
// the freshness window. That is not a single-use billing guarantee.
// SQLiteNonceCache persists pairs in a SQLite file across restarts.
// Processes share it only when they open that same file. A deployment can
// also pass WithNonceCache with its own implementation.
type NonceCache interface {
	// Use records (from, nonce) for ttl. replay is true when that pair is
	// already recorded and has not expired. A non-nil error means the pair
	// was not stored; the platform rejects the call and does not bill it.
	Use(from, nonce string, ttl time.Duration) (replay bool, err error)
}

// MemoryNonceCache is the default in-memory NonceCache.
//
// It is not crash-safe. Entries live only in this process. Creating a new
// cache, or restarting the platform, accepts nonces the previous cache had
// already used, so a captured signed call can be accepted again inside the
// freshness window (default 5 minutes). SetLimit caps memory; the default is
// DefaultNonceCacheLimit. Use drops expired entries before applying that cap.
type MemoryNonceCache struct {
	mu    sync.Mutex
	now   func() time.Time
	seen  map[string]time.Time
	limit int
}

// NewMemoryNonceCache returns an empty cache. Entries expire when Use is
// called after their ttl. The cache stops accepting new pairs once it holds
// DefaultNonceCacheLimit live entries.
func NewMemoryNonceCache() *MemoryNonceCache {
	return &MemoryNonceCache{
		now:   time.Now,
		seen:  make(map[string]time.Time),
		limit: DefaultNonceCacheLimit,
	}
}

// SetLimit caps live entries. A limit of zero or less means unlimited.
// The change applies to later Use calls.
func (c *MemoryNonceCache) SetLimit(n int) {
	c.mu.Lock()
	c.limit = n
	c.mu.Unlock()
}

// Use records (from, nonce) until ttl has elapsed.
func (c *MemoryNonceCache) Use(from, nonce string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = DefaultSignatureFreshness
	}
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}
	key := from + "\x00" + nonce

	c.mu.Lock()
	defer c.mu.Unlock()

	for k, exp := range c.seen {
		if !now.Before(exp) {
			delete(c.seen, k)
		}
	}
	if exp, ok := c.seen[key]; ok && now.Before(exp) {
		return true, nil
	}
	if c.limit > 0 && len(c.seen) >= c.limit {
		return false, fmt.Errorf("nonce cache full (%d entries)", c.limit)
	}
	c.seen[key] = now.Add(ttl)
	return false, nil
}
