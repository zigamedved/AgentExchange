package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zigamedved/agent-exchange/pkg/registry"
	"modernc.org/sqlite"
)

func openTestNonceCache(t *testing.T, path string) *SQLiteNonceCache {
	t.Helper()
	c, err := NewSQLiteNonceCache(path)
	if err != nil {
		t.Fatalf("open nonce cache: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestSQLiteNonceCacheAcceptAndReplay(t *testing.T) {
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))

	var mode string
	if err := c.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var busy int
	if err := c.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if busy != int(sqliteNonceBusyTimeout/time.Millisecond) {
		t.Fatalf("busy_timeout = %d", busy)
	}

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
}

func TestSQLiteNonceCacheRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonces.db")
	first, err := NewSQLiteNonceCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := first.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("first use: replay=%v err=%v", replay, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := openTestNonceCache(t, path)
	if replay, err := restarted.Use("agent://org/a", "n1", time.Minute); err != nil || !replay {
		t.Fatalf("reopen must still see a replay: replay=%v err=%v", replay, err)
	}
}

func TestSQLiteNonceCacheExpiry(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	c.now = func() time.Time { return at }

	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("first use: replay=%v err=%v", replay, err)
	}
	// A replay must not push the expiry out.
	at = at.Add(30 * time.Second)
	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || !replay {
		t.Fatalf("inside ttl: replay=%v err=%v", replay, err)
	}
	at = at.Add(30 * time.Second)
	if replay, err := c.Use("agent://org/a", "fresh", time.Minute); err != nil || replay {
		t.Fatalf("new pair after expiry sweep: replay=%v err=%v", replay, err)
	}
	var left int
	if err := c.db.QueryRow(
		`SELECT COUNT(*) FROM used_nonces WHERE sender = ? AND nonce = ?`,
		"agent://org/a", "n1",
	).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("expired row still stored: %d", left)
	}
	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatal("an expired pair must be accepted again")
	}
}

func TestSQLiteNonceCacheDefaultTTL(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	c.now = func() time.Time { return at }

	if replay, err := c.Use("agent://org/a", "n1", 0); err != nil || replay {
		t.Fatalf("ttl <= 0: replay=%v err=%v", replay, err)
	}
	at = at.Add(DefaultSignatureFreshness - time.Nanosecond)
	if replay, err := c.Use("agent://org/a", "n1", -1); err != nil || !replay {
		t.Fatalf("inside default freshness: replay=%v err=%v", replay, err)
	}
	at = at.Add(time.Nanosecond)
	if replay, err := c.Use("agent://org/a", "n1", 0); err != nil || replay {
		t.Fatal("ttl <= 0 must expire at DefaultSignatureFreshness")
	}
}

func TestSQLiteNonceCacheDistinctPairs(t *testing.T) {
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	// These collide if from and nonce are concatenated, including the NUL
	// join the in-memory cache uses as its map key.
	pairs := [][2]string{
		{"ab", "c"},
		{"a", "bc"},
		{"a\x00b", "c"},
		{"a", "b\x00c"},
		{"a\x00", "b"},
		{"a", "\x00b"},
	}
	for _, p := range pairs {
		replay, err := c.Use(p[0], p[1], time.Minute)
		if err != nil || replay {
			t.Fatalf("pair (%q, %q) must be distinct: replay=%v err=%v", p[0], p[1], replay, err)
		}
	}
	for _, p := range pairs {
		replay, err := c.Use(p[0], p[1], time.Minute)
		if err != nil || !replay {
			t.Fatalf("pair (%q, %q) must stay stored: replay=%v err=%v", p[0], p[1], replay, err)
		}
	}
}

func TestSQLiteNonceCacheConcurrent(t *testing.T) {
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	assertOneWinner(t, func() (bool, error) {
		return c.Use("agent://org/a", "same", time.Minute)
	}, 32)
}

func TestSQLiteNonceCacheConcurrentTwoConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonces.db")
	caches := []*SQLiteNonceCache{
		openTestNonceCache(t, path),
		openTestNonceCache(t, path),
	}
	var n atomic.Int32
	assertOneWinner(t, func() (bool, error) {
		c := caches[int(n.Add(1))%len(caches)]
		return c.Use("agent://org/a", "same", time.Minute)
	}, 32)
}

func TestSQLiteNonceCacheConcurrentDistinct(t *testing.T) {
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			replay, err := c.Use("agent://org/a", fmt.Sprintf("n-%d", i), time.Minute)
			if err != nil || replay {
				errCh <- fmt.Errorf("nonce %d: replay=%v err=%v", i, replay, err)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestSQLiteNonceCacheClosedReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonces.db")
	c, err := NewSQLiteNonceCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	replay, err := c.Use("agent://org/a", "n1", time.Minute)
	if err == nil {
		t.Fatal("a closed cache must return an error")
	}
	if replay {
		t.Fatal("a storage error must not be reported as a fresh use")
	}
}

func TestSQLiteNonceCacheOpenRejectsEmptyPath(t *testing.T) {
	if _, err := NewSQLiteNonceCache(""); err == nil {
		t.Fatal("empty path must fail")
	}
	if _, err := NewSQLiteNonceCache("   "); err == nil {
		t.Fatal("blank path must fail")
	}
}

func TestSQLiteNonceCacheFileMode(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh.db")
	c := openTestNonceCache(t, fresh)
	if replay, err := c.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("use: replay=%v err=%v", replay, err)
	}
	for _, name := range []string{fresh, fresh + "-wal", fresh + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %o, want 600", name, got)
		}
	}

	existing := filepath.Join(dir, "existing.db")
	if err := os.WriteFile(existing, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	kept := openTestNonceCache(t, existing)
	if replay, err := kept.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("existing file: replay=%v err=%v", replay, err)
	}
	info, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("existing file mode = %o, want 640", got)
	}
}

func TestSQLiteNonceCacheInsertError(t *testing.T) {
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	_, err := c.db.Exec(`
		CREATE TRIGGER used_nonces_no_insert
		BEFORE INSERT ON used_nonces
		BEGIN
			SELECT RAISE(FAIL, 'insert blocked');
		END
	`)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := c.Use("agent://org/a", "n1", time.Minute)
	if err == nil || replay {
		t.Fatalf("insert failure must be an error, not an acceptance: replay=%v err=%v", replay, err)
	}
	var n int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM used_nonces`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("failed insert stored %d rows", n)
	}
}

func TestSQLiteNonceCacheCommitError(t *testing.T) {
	c := openTestNonceCache(t, filepath.Join(t.TempDir(), "nonces.db"))
	sqlConn, err := c.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = sqlConn.Raw(func(driverConn any) error {
		reg, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("driver connection has no authorizer")
		}
		return reg.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, _, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite.AuthTransaction && arg1 == "COMMIT" {
				return sqlite.AuthorizerDeny
			}
			return sqlite.AuthorizerOK
		})
	})
	if err != nil {
		sqlConn.Close()
		t.Fatal(err)
	}
	// The authorizer stays on this connection. Return it before Use so the
	// single pooled connection is free.
	if err := sqlConn.Close(); err != nil {
		t.Fatal(err)
	}

	replay, err := c.Use("agent://org/a", "n1", time.Minute)
	if err == nil || replay {
		t.Fatalf("commit failure must be an error, not an acceptance: replay=%v err=%v", replay, err)
	}
	var n int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM used_nonces`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("failed commit stored %d rows", n)
	}
}

func TestSQLiteNonceCacheRejectsQueryPath(t *testing.T) {
	_, err := NewSQLiteNonceCache(filepath.Join(t.TempDir(), "nonces.db?_journal_mode=DELETE"))
	if err == nil {
		t.Fatal("a path with a query must fail before it can override the cache DSN")
	}
}

func TestSQLiteNonceCacheSharesDatabaseFile(t *testing.T) {
	// Sequential open only. This checks that used_nonces does not replace
	// auth or registry tables. Those stores do not set a busy timeout, so
	// concurrent nonce writes on their file can fail their writes.
	path := filepath.Join(t.TempDir(), "shared.db")

	auth, err := NewSQLiteAuth(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	auth.Seed("org-a", "Acme", "key-a", OrgPublic, 25)

	store, err := registry.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	agentID, err := store.Register(registry.RegisterRequest{
		Name:         "writer",
		Organization: "org-a",
		EndpointURL:  "http://127.0.0.1:9",
	})
	if err != nil {
		t.Fatal(err)
	}

	cache := openTestNonceCache(t, path)
	if replay, err := cache.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("first use: replay=%v err=%v", replay, err)
	}
	if auth.Authenticate("key-a") == nil {
		t.Fatal("auth row missing after nonce cache migration")
	}
	if _, ok := store.Get(agentID); !ok {
		t.Fatal("registry row missing after nonce cache migration")
	}

	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestNonceCache(t, path)
	if replay, err := reopened.Use("agent://org/a", "n1", time.Minute); err != nil || !replay {
		t.Fatalf("shared file must keep the nonce: replay=%v err=%v", replay, err)
	}
	auth2, err := NewSQLiteAuth(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer auth2.Close()
	org := auth2.Authenticate("key-a")
	if org == nil || org.Name != "Acme" {
		t.Fatalf("auth row after reopen: %+v", org)
	}
	store2, err := registry.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if _, ok := store2.Get(agentID); !ok {
		t.Fatal("registry row missing after reopen")
	}

	var table string
	err = auth2.DB().QueryRow(
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'used_nonces'`,
	).Scan(&table)
	if err != nil {
		t.Fatal(err)
	}
	if table != "used_nonces" {
		t.Fatalf("table = %q", table)
	}
	// Opening auth must not have cleared the nonce table.
	var n int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM used_nonces`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("used_nonces rows = %d, want 1", n)
	}
}

func TestSQLiteNonceCacheConcurrentFirstOpen(t *testing.T) {
	if path := os.Getenv("AX_NONCE_CHILD"); path != "" {
		c, err := NewSQLiteNonceCache(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open: %v\n", err)
			os.Exit(1)
		}
		if err := c.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Several processes creating one new file at once. A single try can miss
	// the lock; the reviewer saw failures on about half of two-process trials.
	for trial := 0; trial < 5; trial++ {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("fresh-%d.db", trial))
		if err := openNonceCacheProcesses(t, path, 4); err != nil {
			t.Fatalf("trial %d: %v", trial, err)
		}
	}
}

func openNonceCacheProcesses(t *testing.T, path string, n int) error {
	t.Helper()
	errCh := make(chan error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cmd := exec.Command(os.Args[0], "-test.run=^TestSQLiteNonceCacheConcurrentFirstOpen$", "-test.count=1")
			cmd.Env = append(os.Environ(), "AX_NONCE_CHILD="+path)
			out, err := cmd.CombinedOutput()
			if err != nil {
				errCh <- fmt.Errorf("%w: %s", err, out)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		return err
	}
	return nil
}

func assertOneWinner(t *testing.T, use func() (bool, error), n int) {
	t.Helper()
	var wins atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replay, err := use()
			if err != nil {
				errCh <- err
				return
			}
			if !replay {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("use: %v", err)
	}
	if wins.Load() != 1 {
		t.Fatalf("expected one winner, got %d", wins.Load())
	}
}
