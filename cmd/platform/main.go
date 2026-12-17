package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/zigamedved/agent-exchange/pkg/platform"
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

	// Create platform with demo configuration. AX_NONCE_DB is optional.
	// Unset, the server keeps the in-memory nonce cache. When it is set, the
	// path should be a file of its own, not the auth or registry database.
	noncePath := os.Getenv("AX_NONCE_DB")
	p, nonceCache, err := preparePlatform(noncePath)
	if err != nil {
		slog.Error("open nonce cache", "path", noncePath, "err", err)
		os.Exit(1)
	}

	// Seed demo organizations
	if auth, ok := p.Auth().(*platform.MemoryAuth); ok {
		auth.Seed("org-a", "Company A (Researcher)", "ax_companya_demo", platform.OrgPrivate, 1000)
		auth.Seed("org-b", "Company B (Writer)", "ax_companyb_demo", platform.OrgPublic, 1000)
		auth.Seed("org-c", "Company C (Analyst)", "ax_companyc_demo", platform.OrgPublic, 1000)
		auth.Seed("org-admin", "Platform Admin", "ax_admin_demo", platform.OrgPublic, 10000)
		auth.Seed("cli-client", "CLI Client", "api-key", platform.OrgPrivate, 1000)
	}

	slog.Info("AgentExchange platform starting",
		"addr", addr,
		"dashboard", "http://localhost"+addr,
	)
	fmt.Printf("\n  AX  AgentExchange\n")
	fmt.Printf("  Dashboard  >  http://localhost%s\n", addr)
	fmt.Printf("  Registry   >  http://localhost%s/platform/v1/agents\n", addr)
	fmt.Printf("  Register   >  POST http://localhost%s/platform/v1/orgs\n", addr)
	if nonceCache != nil {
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
		if nonceCache != nil {
			_ = nonceCache.Close()
		}
		slog.Error("platform server error", "err", err)
		os.Exit(1)
	}
}

// preparePlatform builds the demo platform. An empty noncePath keeps the
// in-memory nonce cache. Any other path opens SQLiteNonceCache on that file
// and installs it with WithNonceCache. The path should not be an auth or
// registry database: those stores do not set a busy timeout.
func preparePlatform(noncePath string) (*platform.Platform, *platform.SQLiteNonceCache, error) {
	opts := []platform.Option{
		platform.WithRegistration(platform.RegistrationOpen),
		platform.WithDefaultCredits(1000),
	}
	var nonceCache *platform.SQLiteNonceCache
	if noncePath != "" {
		cache, err := platform.NewSQLiteNonceCache(noncePath)
		if err != nil {
			return nil, nil, err
		}
		nonceCache = cache
		opts = append(opts, platform.WithNonceCache(cache))
	}
	return platform.New(opts...), nonceCache, nil
}
