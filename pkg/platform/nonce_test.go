package platform

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryNonceCache(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	c := NewMemoryNonceCache()
	c.now = func() time.Time { return at }

	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("first use must not be a replay: replay=%v err=%v", replay, err)
	}
	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || !replay {
		t.Fatalf("second use of the same pair must be a replay: replay=%v err=%v", replay, err)
	}
	if replay, err := c.Use("agent://org/a", "n2", time.Minute); err != nil || replay {
		t.Fatal("a different nonce is not a replay")
	}
	if replay, err := c.Use("agent://org/b", "n1", time.Minute); err != nil || replay {
		t.Fatal("the same nonce from a different sender is not a replay")
	}

	at = at.Add(time.Minute)
	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatal("an expired pair must be accepted again")
	}
}

func TestMemoryNonceCacheResetLosesNonces(t *testing.T) {
	first := NewMemoryNonceCache()
	if replay, err := first.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("first cache: replay=%v err=%v", replay, err)
	}
	// A new cache stands in for a process restart. The nonce is accepted again.
	restarted := NewMemoryNonceCache()
	if replay, err := restarted.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatal("a restarted cache must not remember nonces from the previous process")
	}
}

func TestMemoryNonceCacheLimitRejectsNewPairs(t *testing.T) {
	c := NewMemoryNonceCache()
	c.SetLimit(1)
	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("first insert: replay=%v err=%v", replay, err)
	}
	replay, err := c.Use("agent://org/a", "n2", time.Minute)
	if err == nil || replay {
		t.Fatalf("full cache should reject a new pair: replay=%v err=%v", replay, err)
	}
	// The stored nonce is still a replay, not a capacity error.
	replay, err = c.Use("agent://org/a", "n1", time.Minute)
	if err != nil || !replay {
		t.Fatalf("stored nonce: replay=%v err=%v", replay, err)
	}
}

func TestMemoryNonceCacheLimitDropsExpiredFirst(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	c := NewMemoryNonceCache()
	c.now = func() time.Time { return at }
	c.SetLimit(1)

	if replay, err := c.Use("agent://org/a", "stale", time.Minute); err != nil || replay {
		t.Fatalf("stale: replay=%v err=%v", replay, err)
	}
	at = at.Add(time.Minute)
	if replay, err := c.Use("agent://org/a", "fresh", time.Minute); err != nil || replay {
		t.Fatalf("an expired entry must free a slot: replay=%v err=%v", replay, err)
	}
	if replay, err := c.Use("agent://org/a", "fresh", time.Minute); err != nil || !replay {
		t.Fatalf("fresh nonce: replay=%v err=%v", replay, err)
	}
}

func TestMemoryNonceCacheConcurrent(t *testing.T) {
	c := NewMemoryNonceCache()
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replay, err := c.Use("agent://org/a", "same", time.Minute)
			if err != nil {
				t.Errorf("use: %v", err)
				return
			}
			if !replay {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected one winner, got %d", wins.Load())
	}
}
