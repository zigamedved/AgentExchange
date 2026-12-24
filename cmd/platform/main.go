package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zigamedved/agent-exchange/pkg/platform"
	"github.com/zigamedved/agent-exchange/pkg/registry"
	"modernc.org/sqlite"
)

const (
	defaultCredits   = 1000
	axDBBusyTimeout  = 5 * time.Second
	axDBOpenRetryGap = 5 * time.Millisecond
)

func main() {
	addr := os.Getenv("AX_PLATFORM_ADDR")
	if addr == "" {
		addr = ":8080"
	}

	// Configure log level via LOG_LEVEL env var (debug, info, warn, error).
	logLevel := slog.LevelInfo
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn", "warning":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})))

	// AX_DB and AX_NONCE_DB are optional and independent. Unset AX_DB keeps
	// in-memory auth and registry. When AX_DB is set, both stores share that
	// file on one connection. AX_NONCE_DB must stay a separate file.
	noncePath := os.Getenv("AX_NONCE_DB")
	dbPath := os.Getenv("AX_DB")
	p, rt, err := preparePlatform(noncePath, dbPath)
	if err != nil {
		slog.Error("platform startup failed", "ax_db", dbPath, "ax_nonce_db", noncePath, "err", err)
		os.Exit(1)
	}

	slog.Info("AgentExchange platform starting",
		"addr", addr,
		"dashboard", "http://localhost"+addr,
	)
	fmt.Printf("\n  AX  AgentExchange\n")
	fmt.Printf("  Dashboard  >  http://localhost%s\n", addr)
	fmt.Printf("  Registry   >  http://localhost%s/platform/v1/agents\n", addr)
	fmt.Printf("  Register   >  POST http://localhost%s/platform/v1/orgs\n", addr)
	if rt.auth != nil {
		slog.Info("persistent auth and registry", "path", dbPath)
		fmt.Printf("  Database   >  %s\n", dbPath)
	}
	if rt.nonceCache != nil {
		slog.Info("durable nonce cache", "path", noncePath)
		fmt.Printf("  Nonce DB   >  %s\n", noncePath)
	}
	fmt.Printf("\n  Demo API keys (1000 credits each):\n")
	fmt.Printf("    Company A (private) >  ax_companya_demo\n")
	fmt.Printf("    Company B (public)  >  ax_companyb_demo\n")
	fmt.Printf("    Company C (public)  >  ax_companyc_demo\n\n")

	srv := &http.Server{
		Addr:    addr,
		Handler: p.Handler(),
	}

	if err := srv.ListenAndServe(); err != nil {
		_ = rt.Close()
		slog.Error("platform server error", "err", err)
		os.Exit(1)
	}
}

// platformRuntime holds optional SQLite handles opened by preparePlatform.
// The caller owns them and must Close when the process is done with the platform.
type platformRuntime struct {
	nonceCache *platform.SQLiteNonceCache
	store      *registry.SQLiteStore
	auth       *platform.SQLiteAuth
	db         *sql.DB
	closed     bool
}

func (rt *platformRuntime) Close() error {
	if rt == nil || rt.closed {
		return nil
	}
	rt.closed = true
	var first error
	if rt.nonceCache != nil {
		if err := rt.nonceCache.Close(); err != nil && first == nil {
			first = err
		}
	}
	if rt.auth != nil {
		if err := rt.auth.Close(); err != nil && first == nil {
			first = err
		}
	}
	if rt.store != nil {
		if err := rt.store.Close(); err != nil && first == nil {
			first = err
		}
	}
	if rt.db != nil {
		if err := rt.db.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// preparePlatform builds the demo platform. An empty noncePath keeps the
// in-memory nonce cache. Any other nonce path opens SQLiteNonceCache on that
// file and installs it with WithNonceCache. The nonce path must not be the
// auth or registry database.
//
// An empty dbPath keeps in-memory auth and registry. Any other dbPath opens
// one SQLite connection and installs SQLiteStore and SQLiteAuth on it with
// WithStore and WithAuth. A set dbPath that cannot be opened is an error; the
// server does not fall back to memory.
func preparePlatform(noncePath, dbPath string) (*platform.Platform, *platformRuntime, error) {
	if err := rejectSharedDBPaths(noncePath, dbPath); err != nil {
		return nil, nil, err
	}
	opts := []platform.Option{
		platform.WithRegistration(platform.RegistrationOpen),
		platform.WithDefaultCredits(defaultCredits),
	}
	rt := &platformRuntime{}
	if noncePath != "" {
		cache, err := platform.NewSQLiteNonceCache(noncePath)
		if err != nil {
			return nil, nil, err
		}
		rt.nonceCache = cache
		opts = append(opts, platform.WithNonceCache(cache))
	}
	if dbPath != "" {
		db, store, auth, err := openPersistentStores(dbPath)
		if err != nil {
			_ = rt.Close()
			return nil, nil, err
		}
		rt.db = db
		rt.store = store
		rt.auth = auth
		opts = append(opts, platform.WithStore(store), platform.WithAuth(auth))
	}
	p := platform.New(opts...)
	if err := seedDemoOrgs(p.Auth()); err != nil {
		_ = rt.Close()
		return nil, nil, err
	}
	return p, rt, nil
}

func openPersistentStores(dbPath string) (*sql.DB, *registry.SQLiteStore, *platform.SQLiteAuth, error) {
	deadline := time.Now().Add(axDBBusyTimeout)
	var last error
	for {
		db, store, auth, err := openPersistentStoresOnce(dbPath)
		if err == nil {
			return db, store, auth, nil
		}
		last = err
		if !time.Now().Before(deadline) || !sqliteLocked(err) {
			return nil, nil, nil, last
		}
		time.Sleep(axDBOpenRetryGap)
	}
}

func openPersistentStoresOnce(dbPath string) (*sql.DB, *registry.SQLiteStore, *platform.SQLiteAuth, error) {
	db, err := openAXDB(dbPath)
	if err != nil {
		return nil, nil, nil, err
	}
	store, err := registry.NewSQLiteStoreFromDB(db)
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	auth, err := platform.NewSQLiteAuthFromDB(db, defaultCredits)
	if err != nil {
		_ = store.Close()
		_ = db.Close()
		return nil, nil, nil, err
	}
	return db, store, auth, nil
}

func openAXDB(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("database path is blank")
	}
	if strings.Contains(dbPath, "?") {
		return nil, fmt.Errorf("database path must not contain a query")
	}
	created := false
	if info, err := os.Stat(dbPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		created = true
	} else if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", dbPath)
	}

	deadline := time.Now().Add(axDBBusyTimeout)
	var last error
	for {
		db, err := openAXDBOnce(dbPath)
		if err == nil {
			if created {
				if err := chmodAXDBFiles(dbPath); err != nil {
					_ = db.Close()
					return nil, err
				}
			}
			return db, nil
		}
		last = err
		if !time.Now().Before(deadline) || !sqliteLocked(err) {
			return nil, last
		}
		time.Sleep(axDBOpenRetryGap)
	}
}

func openAXDBOnce(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", axDBDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// One connection serializes auth and registry writes in this process.
	// busy_timeout makes a second process wait instead of failing SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := migrateAXDB(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func chmodAXDBFiles(path string) error {
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("database permissions: %w", err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Chmod(name, 0o600); err != nil {
			return fmt.Errorf("database permissions: %w", err)
		}
	}
	return nil
}

func axDBDSN(path string) string {
	ms := axDBBusyTimeout / time.Millisecond
	return fmt.Sprintf("%s?_busy_timeout=%d&_journal_mode=WAL&_txlock=immediate", path, ms)
}

func migrateAXDB(db *sql.DB) error {
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA busy_timeout=%d`, axDBBusyTimeout/time.Millisecond)); err != nil {
		return err
	}
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return fmt.Errorf("set WAL mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("set WAL mode: journal_mode is %s", mode)
	}
	return nil
}

func sqliteLocked(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "SQLITE_LOCKED") ||
		strings.Contains(msg, "journal_mode is")
}

func rejectSharedDBPaths(noncePath, dbPath string) error {
	if strings.TrimSpace(noncePath) == "" || strings.TrimSpace(dbPath) == "" {
		return nil
	}
	same, err := sameDBFile(noncePath, dbPath)
	if err != nil {
		return err
	}
	if same {
		return fmt.Errorf("AX_DB and AX_NONCE_DB must be different files")
	}
	return nil
}

func sameDBFile(a, b string) (bool, error) {
	ca, err := canonicalDBPath(a)
	if err != nil {
		return false, err
	}
	cb, err := canonicalDBPath(b)
	if err != nil {
		return false, err
	}
	if ca == cb {
		return true, nil
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(infoA, infoB), nil
	}
	return false, nil
}

const maxDBPathSymlinks = 40

func canonicalDBPath(path string) (string, error) {
	var current string
	var parts []string
	if filepath.IsAbs(path) {
		vol := filepath.VolumeName(path)
		current = vol + string(os.PathSeparator)
		parts = splitDBPath(strings.TrimPrefix(path[len(vol):], string(os.PathSeparator)))
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		resolved, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			resolved = cwd
		}
		current = resolved
		parts = splitDBPath(path)
	}
	return resolveDBComponents(current, parts, 0)
}

func splitDBPath(path string) []string {
	if path == "" {
		return nil
	}
	return strings.Split(path, string(os.PathSeparator))
}

func joinDBPath(dir, name string) string {
	if dir == string(os.PathSeparator) {
		return dir + name
	}
	if strings.HasSuffix(dir, string(os.PathSeparator)) {
		return dir + name
	}
	return dir + string(os.PathSeparator) + name
}

func parentDBPath(path string) string {
	if path == string(os.PathSeparator) || path == "" {
		return string(os.PathSeparator)
	}
	path = strings.TrimSuffix(path, string(os.PathSeparator))
	i := strings.LastIndex(path, string(os.PathSeparator))
	if i <= 0 {
		return string(os.PathSeparator)
	}
	return path[:i]
}

// resolveDBComponents walks path components without collapsing ".." across
// symlinks. A missing component is kept so a later ".." still pops it.
func resolveDBComponents(current string, parts []string, depth int) (string, error) {
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = parentDBPath(current)
			continue
		}
		next := joinDBPath(current, part)
		info, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				current = next
				continue
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			current = next
			continue
		}
		depth++
		if depth > maxDBPathSymlinks {
			return "", fmt.Errorf("too many symlinks resolving %s", next)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			vol := filepath.VolumeName(target)
			current = vol + string(os.PathSeparator)
			parts = append(splitDBPath(strings.TrimPrefix(target[len(vol):], string(os.PathSeparator))), parts...)
			continue
		}
		parts = append(splitDBPath(target), parts...)
	}
	return current, nil
}

type demoOrg struct {
	id, name, key string
	vis           platform.OrgVisibility
	credits       float64
}

var demoOrgs = []demoOrg{
	{"org-a", "Company A (Researcher)", "ax_companya_demo", platform.OrgPrivate, 1000},
	{"org-b", "Company B (Writer)", "ax_companyb_demo", platform.OrgPublic, 1000},
	{"org-c", "Company C (Analyst)", "ax_companyc_demo", platform.OrgPublic, 1000},
	{"org-admin", "Platform Admin", "ax_admin_demo", platform.OrgPublic, 10000},
	{"cli-client", "CLI Client", "api-key", platform.OrgPrivate, 1000},
}

// seedDemoOrgs inserts the demo organizations. MemoryAuth is seeded on every
// start, matching the previous in-memory behavior. SQLiteAuth inserts a demo
// org only when that id is missing, so a restart keeps spent credits and any
// existing API key. SQLiteAuth.Seed itself is left unchanged. A locked
// database is retried so concurrent cold starts can finish seeding.
func seedDemoOrgs(auth platform.Auth) error {
	switch a := auth.(type) {
	case *platform.MemoryAuth:
		for _, org := range demoOrgs {
			a.Seed(org.id, org.name, org.key, org.vis, org.credits)
		}
	case *platform.SQLiteAuth:
		deadline := time.Now().Add(axDBBusyTimeout)
		for _, org := range demoOrgs {
			for {
				if a.GetByID(org.id) != nil {
					break
				}
				a.Seed(org.id, org.name, org.key, org.vis, org.credits)
				if a.GetByID(org.id) != nil {
					break
				}
				if !time.Now().Before(deadline) {
					return fmt.Errorf("seed demo org %s: database is locked", org.id)
				}
				time.Sleep(axDBOpenRetryGap)
			}
		}
	}
	return nil
}
