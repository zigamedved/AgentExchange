package platform

import (
	"sync"
	"time"
)

// DefaultSignatureFreshness is how far x-ax-ts may drift from now, and how
// long a used (from, nonce) pair is remembered. Five minutes is long enough
// for clock skew and short enough that a captured signed call cannot be
// billed again for long.
const DefaultSignatureFreshness = 5 * time.Minute

// NonceCache remembers recent (from, nonce) pairs so a verified signature
// cannot be accepted twice. Implementations must expire entries.
type NonceCache interface {
	// Use records (from, nonce) for ttl. It returns true when that pair is
	// already recorded and has not expired.
	Use(from, nonce string, ttl time.Duration) (replay bool)
}

// MemoryNonceCache is the default in-memory NonceCache.
type MemoryNonceCache struct {
	mu   sync.Mutex
	now  func() time.Time
	seen map[string]time.Time
}

// NewMemoryNonceCache returns an empty cache. Entries expire when Use is
// called after their ttl.
func NewMemoryNonceCache() *MemoryNonceCache {
	return &MemoryNonceCache{
		now:  time.Now,
		seen: make(map[string]time.Time),
	}
}

// Use records (from, nonce) until ttl has elapsed.
func (c *MemoryNonceCache) Use(from, nonce string, ttl time.Duration) bool {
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
		return true
	}
	c.seen[key] = now.Add(ttl)
	return false
}
