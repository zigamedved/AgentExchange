package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zigamedved/agent-exchange/pkg/identity"
	"github.com/zigamedved/agent-exchange/pkg/platform"
	"github.com/zigamedved/agent-exchange/pkg/protocol"
	"github.com/zigamedved/agent-exchange/pkg/registry"
)

func TestPreparePlatformNonceDBUnset(t *testing.T) {
	t.Setenv("AX_NONCE_DB", "")
	p, rt, err := preparePlatform(os.Getenv("AX_NONCE_DB"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if p == nil {
		t.Fatal("platform is nil")
	}
	if rt.nonceCache != nil {
		t.Fatal("unset AX_NONCE_DB must keep the in-memory cache")
	}
}

func TestPreparePlatformNonceDBOpenError(t *testing.T) {
	t.Setenv("AX_NONCE_DB", t.TempDir())
	p, rt, err := preparePlatform(os.Getenv("AX_NONCE_DB"), "")
	if err == nil {
		_ = rt.Close()
		t.Fatal("a directory path must fail")
	}
	if p != nil || rt != nil {
		t.Fatal("a failed open must not return a platform")
	}

	missing := filepath.Join(t.TempDir(), "no-such-dir", "nonces.db")
	if _, _, err := preparePlatform(missing, ""); err == nil {
		t.Fatal("a missing parent directory must fail")
	}
	if _, _, err := preparePlatform("   ", ""); err == nil {
		t.Fatal("a blank path must fail")
	}
}

func TestPreparePlatformNonceDBIsUsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonces.db")
	t.Setenv("AX_NONCE_DB", path)
	p, rt, err := preparePlatform(os.Getenv("AX_NONCE_DB"), "")
	if err != nil {
		t.Fatal(err)
	}
	if rt.nonceCache == nil {
		t.Fatal("AX_NONCE_DB must open SQLiteNonceCache")
	}
	t.Cleanup(func() { _ = rt.Close() })

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"id":"task-1","status":{"state":"completed"}}}`)
	}))
	t.Cleanup(mock.Close)
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)

	caller := postJSON(t, srv.URL+"/platform/v1/orgs", "", map[string]string{
		"name": "Caller", "visibility": "public",
	})
	provider := postJSON(t, srv.URL+"/platform/v1/orgs", "", map[string]string{
		"name": "Provider", "visibility": "public",
	})
	callerKey := caller["api_key"].(string)
	providerKey := provider["api_key"].(string)

	sender, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	from := platform.AgentURI(caller["id"].(string), "sender")
	to := platform.AgentURI(provider["id"].(string), "target")
	postJSON(t, srv.URL+"/platform/v1/agents", callerKey, registry.RegisterRequest{
		Name:        "sender",
		EndpointURL: "http://127.0.0.1:1",
		AgentCard:   protocol.AgentCard{Name: "sender", AXPubKey: sender.PublicKeyBase64()},
	})
	target := postJSON(t, srv.URL+"/platform/v1/agents", providerKey, registry.RegisterRequest{
		Name:        "target",
		EndpointURL: mock.URL,
		AgentCard: protocol.AgentCard{
			Name:      "target",
			AXPricing: &protocol.Pricing{Model: "per-call", PerCallUSD: 10},
		},
	})

	const nonce = "wired-nonce"
	if replay, err := rt.nonceCache.Use(from, nonce, time.Minute); err != nil || replay {
		t.Fatalf("seed nonce: replay=%v err=%v", replay, err)
	}
	raw, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"kind": "text", "text": "hi"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := sender.AttachSignatureAt(from, to, protocol.MethodSendMessage, nonce, time.Now().UnixMilli(), raw)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  protocol.MethodSendMessage,
		"params":  json.RawMessage(signed),
	})
	if err != nil {
		t.Fatal(err)
	}
	status, resp := postRaw(t, srv.URL+"/platform/v1/route/"+target["agent_id"].(string), callerKey, body)
	if status != http.StatusForbidden {
		t.Fatalf("status %d, want 403 (cache not installed on the platform): %s", status, resp)
	}
	if !bytes.Contains([]byte(resp), []byte("nonce already used")) {
		t.Fatalf("body = %s", resp)
	}
}

func TestPreparePlatformAXDBUnset(t *testing.T) {
	t.Setenv("AX_DB", "")
	p, rt, err := preparePlatform("", os.Getenv("AX_DB"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if p == nil {
		t.Fatal("platform is nil")
	}
	if rt.auth != nil || rt.store != nil {
		t.Fatal("unset AX_DB must keep in-memory auth and registry")
	}
	auth, ok := p.Auth().(*platform.MemoryAuth)
	if !ok {
		t.Fatalf("auth type %T, want *platform.MemoryAuth", p.Auth())
	}
	assertDemoOrgsSeeded(t, auth)

	org, err := auth.Register("Ephemeral", platform.OrgPublic)
	if err != nil {
		t.Fatal(err)
	}
	_ = rt.Close()

	p2, rt2, err := preparePlatform("", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt2.Close() })
	if p2.Auth().Authenticate(org.APIKey) != nil {
		t.Fatal("in-memory auth must not survive a rebuild")
	}
	assertDemoOrgsSeeded(t, p2.Auth())
}

func TestPreparePlatformAXDBPersists(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ax.db")
	noncePath := filepath.Join(t.TempDir(), "nonces.db")
	t.Setenv("AX_DB", dbPath)
	t.Setenv("AX_NONCE_DB", noncePath)

	p, rt, err := preparePlatform(noncePath, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if rt.auth == nil || rt.store == nil {
		t.Fatal("AX_DB must open SQLite auth and registry")
	}
	if rt.nonceCache == nil {
		t.Fatal("AX_NONCE_DB must still open its own cache")
	}
	if _, ok := p.Auth().(*platform.SQLiteAuth); !ok {
		t.Fatalf("auth type %T, want *platform.SQLiteAuth", p.Auth())
	}
	assertDemoOrgsSeeded(t, p.Auth())

	srv := httptest.NewServer(p.Handler())
	registered := postJSON(t, srv.URL+"/platform/v1/orgs", "", map[string]string{
		"name": "Persisted Org", "visibility": "public",
	})
	orgID := registered["id"].(string)
	apiKey := registered["api_key"].(string)
	if err := p.Auth().DeductCredits(apiKey, 250); err != nil {
		t.Fatal(err)
	}
	if err := p.Auth().DeductCredits("ax_companya_demo", 100); err != nil {
		t.Fatal(err)
	}
	agent := postJSON(t, srv.URL+"/platform/v1/agents", apiKey, registry.RegisterRequest{
		Name:        "persisted-agent",
		EndpointURL: "http://127.0.0.1:9",
		TTLSeconds:  3600,
		AgentCard:   protocol.AgentCard{Name: "persisted-agent"},
	})
	agentID := agent["agent_id"].(string)
	srv.Close()
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	p2, rt2, err := preparePlatform(noncePath, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt2.Close() })

	got := p2.Auth().GetByID(orgID)
	if got == nil {
		t.Fatal("registered org missing after restart")
	}
	if got.APIKey != apiKey {
		t.Fatalf("api key = %q, want %q", got.APIKey, apiKey)
	}
	if got.Credits != 750 {
		t.Fatalf("credits = %v, want 750", got.Credits)
	}
	if p2.Auth().Authenticate(apiKey) == nil {
		t.Fatal("registered org API key missing after restart")
	}

	demo := p2.Auth().GetByID("org-a")
	if demo == nil {
		t.Fatal("demo org missing after restart")
	}
	if demo.APIKey != "ax_companya_demo" {
		t.Fatalf("demo api key = %q, want ax_companya_demo", demo.APIKey)
	}
	if demo.Credits != 900 {
		t.Fatalf("demo credits = %v, want 900 (seed must not reset spent balance)", demo.Credits)
	}

	entry, found := rt2.store.Get(agentID)
	if !found {
		t.Fatal("registered agent missing after restart")
	}
	if entry.Name != "persisted-agent" || entry.Organization != orgID {
		t.Fatalf("agent = %+v", entry)
	}

	srv2 := httptest.NewServer(p2.Handler())
	t.Cleanup(srv2.Close)
	me := getJSON(t, srv2.URL+"/platform/v1/orgs/me", apiKey)
	if me["id"] != orgID {
		t.Fatalf("orgs/me id = %v, want %s", me["id"], orgID)
	}
	if credits, _ := me["credits"].(float64); credits != 750 {
		t.Fatalf("orgs/me credits = %v, want 750", me["credits"])
	}
	listed := getJSON(t, srv2.URL+"/platform/v1/agents/"+agentID, apiKey)
	if listed["id"] != agentID {
		t.Fatalf("agent id = %v, want %s", listed["id"], agentID)
	}
}

func TestPreparePlatformAXDBConcurrentWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ax.db")
	p, rt, err := preparePlatform("", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"id":"task-1","status":{"state":"completed"}}}`)
	}))
	t.Cleanup(mock.Close)
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)

	provider := postJSON(t, srv.URL+"/platform/v1/orgs", "", map[string]string{
		"name": "Provider", "visibility": "public",
	})
	providerKey := provider["api_key"].(string)
	target := postJSON(t, srv.URL+"/platform/v1/agents", providerKey, registry.RegisterRequest{
		Name:        "target",
		EndpointURL: mock.URL,
		TTLSeconds:  3600,
		AgentCard: protocol.AgentCard{
			Name:      "target",
			AXPricing: &protocol.Pricing{Model: "per-call", PerCallUSD: 1},
		},
	})
	agentID := target["agent_id"].(string)

	callBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  protocol.MethodSendMessage,
		"params": map[string]any{
			"message": map[string]any{
				"role":  "user",
				"parts": []any{map[string]any{"kind": "text", "text": "hi"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	const perWorker = 20
	var failed atomic.Int64
	var locked atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				org := postJSONQuiet(srv.URL+"/platform/v1/orgs", "", map[string]string{
					"name": fmt.Sprintf("org-%d-%d", worker, j), "visibility": "public",
				})
				if org.err != "" || org.status != http.StatusCreated {
					failed.Add(1)
					if isLockedBody(org.body) {
						locked.Add(1)
					}
					continue
				}
				key, _ := org.payload["api_key"].(string)
				reg := postJSONQuiet(srv.URL+"/platform/v1/agents", key, registry.RegisterRequest{
					Name:        fmt.Sprintf("agent-%d-%d", worker, j),
					EndpointURL: "http://127.0.0.1:9",
					TTLSeconds:  3600,
					AgentCard:   protocol.AgentCard{Name: "worker-agent"},
				})
				if reg.err != "" || reg.status != http.StatusCreated {
					failed.Add(1)
					if isLockedBody(reg.body) {
						locked.Add(1)
					}
				} else if id, _ := reg.payload["agent_id"].(string); id != "" {
					hbStatus, hbBody := postRawQuiet(srv.URL+"/platform/v1/agents/"+id+"/heartbeat", key, nil)
					if hbStatus != http.StatusNoContent {
						failed.Add(1)
						if isLockedBody(hbBody) {
							locked.Add(1)
						}
					}
				}
				callStatus, callResp := postRawQuiet(srv.URL+"/platform/v1/route/"+agentID, "ax_companya_demo", callBody)
				if callStatus != http.StatusOK {
					failed.Add(1)
					if isLockedBody(callResp) {
						locked.Add(1)
					}
				}
				hbStatus, hbBody := postRawQuiet(srv.URL+"/platform/v1/agents/"+agentID+"/heartbeat", providerKey, nil)
				if hbStatus != http.StatusNoContent {
					failed.Add(1)
					if isLockedBody(hbBody) {
						locked.Add(1)
					}
				}
			}
		}(i)
	}
	wg.Wait()
	if locked.Load() != 0 {
		t.Fatalf("%d requests failed with a locked database", locked.Load())
	}
	if failed.Load() != 0 {
		t.Fatalf("%d concurrent requests failed", failed.Load())
	}
}

func TestPreparePlatformRejectsSharedNonceAndDB(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ax.db")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		db    string
		nonce string
	}{
		{name: "same string", db: dbPath, nonce: dbPath},
		{name: "dot slash", db: dbPath, nonce: filepath.Join(dir, ".", "ax.db")},
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	cases = append(cases,
		struct {
			name  string
			db    string
			nonce string
		}{name: "relative vs absolute", db: "ax.db", nonce: dbPath},
		struct {
			name  string
			db    string
			nonce string
		}{name: "plain vs dot relative", db: "ax.db", nonce: "./ax.db"},
	)

	link := filepath.Join(dir, "nonces.db")
	if err := os.Symlink(dbPath, link); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, struct {
		name  string
		db    string
		nonce string
	}{name: "symlink", db: dbPath, nonce: link})

	missingDir := t.TempDir()
	cases = append(cases, struct {
		name  string
		db    string
		nonce string
	}{name: "missing file parent plus basename", db: filepath.Join(missingDir, "fresh.db"), nonce: filepath.Join(missingDir, ".", "fresh.db")})

	hard := filepath.Join(dir, "ax-hard.db")
	if err := os.Link(dbPath, hard); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, struct {
		name  string
		db    string
		nonce string
	}{name: "hard link", db: dbPath, nonce: hard})

	danglingDir := t.TempDir()
	realMissing := filepath.Join(danglingDir, "real.db")
	dangling := filepath.Join(danglingDir, "link.db")
	if err := os.Symlink(realMissing, dangling); err != nil {
		t.Fatal(err)
	}
	cases = append(cases,
		struct {
			name  string
			db    string
			nonce string
		}{name: "dangling symlink db / real nonce", db: dangling, nonce: realMissing},
		struct {
			name  string
			db    string
			nonce string
		}{name: "dangling real db / symlink nonce", db: realMissing, nonce: dangling},
	)

	relDir := t.TempDir()
	relLink := filepath.Join(relDir, "rel-link.db")
	if err := os.Symlink("real.db", relLink); err != nil {
		t.Fatal(err)
	}
	cases = append(cases,
		struct {
			name  string
			db    string
			nonce string
		}{name: "relative dangling symlink", db: relLink, nonce: filepath.Join(relDir, "real.db")},
		struct {
			name  string
			db    string
			nonce string
		}{name: "relative dangling target", db: filepath.Join(relDir, "real.db"), nonce: relLink},
	)

	chainDir := t.TempDir()
	chainReal := filepath.Join(chainDir, "real.db")
	chainMid := filepath.Join(chainDir, "mid.db")
	chainLink := filepath.Join(chainDir, "link.db")
	if err := os.Symlink(chainReal, chainMid); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(chainMid, chainLink); err != nil {
		t.Fatal(err)
	}
	cases = append(cases,
		struct {
			name  string
			db    string
			nonce string
		}{name: "dangling chain db / real nonce", db: chainLink, nonce: chainReal},
		struct {
			name  string
			db    string
			nonce string
		}{name: "dangling chain real db / link nonce", db: chainReal, nonce: chainLink},
	)

	dotDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dotDir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/b", filepath.Join(dotDir, "sym")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sym/../c.db", filepath.Join(dotDir, "link.db")); err != nil {
		t.Fatal(err)
	}
	realAfterDot := filepath.Join(dotDir, "a", "c.db")
	linkAfterDot := filepath.Join(dotDir, "link.db")
	directAfterDot := dotDir + string(os.PathSeparator) + "sym" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "c.db"
	cases = append(cases,
		struct {
			name  string
			db    string
			nonce string
		}{name: "dotdot after symlink db / real nonce", db: linkAfterDot, nonce: realAfterDot},
		struct {
			name  string
			db    string
			nonce string
		}{name: "dotdot after symlink real db / link nonce", db: realAfterDot, nonce: linkAfterDot},
		struct {
			name  string
			db    string
			nonce string
		}{name: "direct dotdot path db / real nonce", db: directAfterDot, nonce: realAfterDot},
		struct {
			name  string
			db    string
			nonce string
		}{name: "direct dotdot path real db / path nonce", db: realAfterDot, nonce: directAfterDot},
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, rt, err := preparePlatform(tc.nonce, tc.db)
			if err == nil {
				_ = rt.Close()
				t.Fatal("AX_DB and AX_NONCE_DB sharing a file must fail")
			}
			if p != nil || rt != nil {
				t.Fatal("a shared path must not return a platform")
			}
			if !strings.Contains(err.Error(), "different files") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestPreparePlatformAXDBConcurrentColdStart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ax.db")
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	runtimes := make([]*platformRuntime, n)
	platforms := make([]*platform.Platform, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p, rt, err := preparePlatform("", dbPath)
			if err != nil {
				errs <- err
				return
			}
			platforms[i] = p
			runtimes[i] = rt
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("cold start: %v", err)
	}
	t.Cleanup(func() {
		for _, rt := range runtimes {
			_ = rt.Close()
		}
	})
	for i, p := range platforms {
		if p == nil {
			t.Fatalf("platform %d is nil", i)
		}
		assertDemoOrgsSeeded(t, p.Auth())
	}
}

func TestPreparePlatformAXDBNewFileModeAndQueryPath(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ax.db")
	p, rt, err := preparePlatform("", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if p == nil {
		t.Fatal("platform is nil")
	}
	for _, name := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			if os.IsNotExist(err) && name != dbPath {
				continue
			}
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", name, info.Mode().Perm())
		}
	}

	queryPath := filepath.Join(dir, "q.db") + "?mode=memory"
	p, rt, err = preparePlatform("", queryPath)
	if err == nil {
		_ = rt.Close()
		t.Fatal("a path containing ? must fail")
	}
	if p != nil || rt != nil {
		t.Fatal("a query path must not return a platform")
	}
}

func TestPreparePlatformAXDBCloseClosesStores(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ax.db")
	_, rt, err := preparePlatform("", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.auth.Register("Before Close", platform.OrgPublic); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.store.Register(registry.RegisterRequest{
		Name:         "before-close",
		Organization: "org-a",
		EndpointURL:  "http://127.0.0.1:9",
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.auth.Register("After Close", platform.OrgPublic); err == nil || !strings.Contains(err.Error(), "sqlite auth is closed") {
		t.Fatalf("auth close: %v", err)
	}
	if _, err := rt.store.Register(registry.RegisterRequest{
		Name:         "after-close",
		Organization: "org-a",
		EndpointURL:  "http://127.0.0.1:9",
	}); err == nil || !strings.Contains(err.Error(), "sqlite store is closed") {
		t.Fatalf("store close: %v", err)
	}
}

func TestPreparePlatformAXDBCloseClosesSharedDBAndNonceCache(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ax.db")
	noncePath := filepath.Join(t.TempDir(), "nonces.db")
	_, rt, err := preparePlatform(noncePath, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.db.Ping(); err != nil {
		t.Fatal(err)
	}
	if replay, err := rt.nonceCache.Use("agent://org/a", "n1", time.Minute); err != nil || replay {
		t.Fatalf("nonce before close: replay=%v err=%v", replay, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.db.Ping(); err == nil {
		t.Fatal("shared AX_DB connection must be closed")
	}
	if _, err := rt.nonceCache.Use("agent://org/a", "n2", time.Minute); err == nil {
		t.Fatal("AX_NONCE_DB cache must be closed")
	}
}

func TestPreparePlatformAXDBOpenError(t *testing.T) {
	t.Setenv("AX_DB", t.TempDir())
	p, rt, err := preparePlatform("", os.Getenv("AX_DB"))
	if err == nil {
		_ = rt.Close()
		t.Fatal("a directory path must fail")
	}
	if p != nil || rt != nil {
		t.Fatal("a failed AX_DB open must not return a platform")
	}

	missing := filepath.Join(t.TempDir(), "no-such-dir", "ax.db")
	p, rt, err = preparePlatform("", missing)
	if err == nil {
		_ = rt.Close()
		t.Fatal("a missing parent directory must fail")
	}
	if p != nil || rt != nil {
		t.Fatal("a failed AX_DB open must not return a platform")
	}

	p, rt, err = preparePlatform("", "   ")
	if err == nil {
		_ = rt.Close()
		t.Fatal("a blank path must fail")
	}
	if p != nil || rt != nil {
		t.Fatal("a failed AX_DB open must not return a platform")
	}

	query := filepath.Join(t.TempDir(), "ax.db") + "?_journal_mode=DELETE"
	p, rt, err = preparePlatform("", query)
	if err == nil {
		_ = rt.Close()
		t.Fatal("a path containing ? must fail")
	}
	if p != nil || rt != nil {
		t.Fatal("a failed AX_DB open must not return a platform")
	}
}

type jsonResult struct {
	status  int
	body    string
	payload map[string]any
	err     string
}

func postJSONQuiet(url, apiKey string, body any) jsonResult {
	raw, err := json.Marshal(body)
	if err != nil {
		return jsonResult{err: err.Error()}
	}
	status, respBody := postRawQuiet(url, apiKey, raw)
	out := jsonResult{status: status, body: respBody}
	if respBody == "" {
		return out
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(respBody), &payload); err != nil {
		out.err = err.Error()
		return out
	}
	out.payload = payload
	return out
}

func postRawQuiet(url, apiKey string, body []byte) (int, string) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func isLockedBody(body string) bool {
	return strings.Contains(body, "database is locked") ||
		strings.Contains(body, "SQLITE_BUSY") ||
		strings.Contains(body, "SQLITE_LOCKED")
}

func assertDemoOrgsSeeded(t *testing.T, auth platform.Auth) {
	t.Helper()
	for _, org := range demoOrgs {
		got := auth.Authenticate(org.key)
		if got == nil {
			t.Fatalf("demo org %s not seeded", org.id)
		}
		if got.ID != org.id || got.Credits != org.credits {
			t.Fatalf("demo org %s = %+v", org.id, got)
		}
	}
}

func postJSON(t *testing.T, url, apiKey string, body any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	status, respBody := postRaw(t, url, apiKey, raw)
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("POST %s: status %d — %s", url, status, respBody)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(respBody), &out); err != nil {
		t.Fatalf("POST %s: %v — %s", url, err, respBody)
	}
	return out
}

func getJSON(t *testing.T, url, apiKey string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d — %s", url, resp.StatusCode, b)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("GET %s: %v — %s", url, err, b)
	}
	return out
}

func postRaw(t *testing.T, url, apiKey string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
