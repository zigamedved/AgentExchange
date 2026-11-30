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

	if c.Use("agent://org/a", "n1", time.Minute) {
		t.Fatal("first use must not be a replay")
	}
	if !c.Use("agent://org/a", "n1", time.Minute) {
		t.Fatal("second use of the same pair must be a replay")
	}
	if c.Use("agent://org/a", "n2", time.Minute) {
		t.Fatal("a different nonce is not a replay")
	}
	if c.Use("agent://org/b", "n1", time.Minute) {
		t.Fatal("the same nonce from a different sender is not a replay")
	}

	at = at.Add(time.Minute)
	if c.Use("agent://org/a", "n1", time.Minute) {
		t.Fatal("an expired pair must be accepted again")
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
			if !c.Use("agent://org/a", "same", time.Minute) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected one winner, got %d", wins.Load())
	}
}
