package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/zigamedved/agent-exchange/pkg/platform"
	"github.com/zigamedved/agent-exchange/pkg/registry"
)

const defaultCredits = 1000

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
	// in-memory auth and registry. When AX_DB is set, both stores open that
	// file. AX_NONCE_DB should stay a separate file: nonce, auth, and
	// registry stores do not share a busy timeout.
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
	return first
}

// preparePlatform builds the demo platform. An empty noncePath keeps the
// in-memory nonce cache. Any other nonce path opens SQLiteNonceCache on that
// file and installs it with WithNonceCache. The nonce path should not be an
// auth or registry database: those stores do not set a busy timeout.
//
// An empty dbPath keeps in-memory auth and registry. Any other dbPath opens
// SQLiteStore and SQLiteAuth on that file and installs them with WithStore
// and WithAuth. A set dbPath that cannot be opened is an error; the server
// does not fall back to memory.
func preparePlatform(noncePath, dbPath string) (*platform.Platform, *platformRuntime, error) {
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
		store, auth, err := openPersistentStores(dbPath)
		if err != nil {
			_ = rt.Close()
			return nil, nil, err
		}
		rt.store = store
		rt.auth = auth
		opts = append(opts, platform.WithStore(store), platform.WithAuth(auth))
	}
	p := platform.New(opts...)
	seedDemoOrgs(p.Auth())
	return p, rt, nil
}

func openPersistentStores(dbPath string) (*registry.SQLiteStore, *platform.SQLiteAuth, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, nil, fmt.Errorf("database path is blank")
	}
	if info, err := os.Stat(dbPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, nil, err
		}
	} else if info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory", dbPath)
	}

	store, err := registry.NewSQLiteStore(dbPath)
	if err != nil {
		return nil, nil, err
	}
	auth, err := platform.NewSQLiteAuth(dbPath, defaultCredits)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, auth, nil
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
// existing API key. SQLiteAuth.Seed itself is left unchanged.
func seedDemoOrgs(auth platform.Auth) {
	switch a := auth.(type) {
	case *platform.MemoryAuth:
		for _, org := range demoOrgs {
			a.Seed(org.id, org.name, org.key, org.vis, org.credits)
		}
	case *platform.SQLiteAuth:
		for _, org := range demoOrgs {
			if a.GetByID(org.id) == nil {
				a.Seed(org.id, org.name, org.key, org.vis, org.credits)
			}
		}
	}
}
