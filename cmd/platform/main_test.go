package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zigamedved/agent-exchange/pkg/identity"
	"github.com/zigamedved/agent-exchange/pkg/platform"
	"github.com/zigamedved/agent-exchange/pkg/protocol"
	"github.com/zigamedved/agent-exchange/pkg/registry"
)

func TestPreparePlatformNonceDBUnset(t *testing.T) {
	t.Setenv("AX_NONCE_DB", "")
	p, cache, err := preparePlatform(os.Getenv("AX_NONCE_DB"))
	if err != nil {
		t.Fatal(err)
	}
	if p == nil {
		t.Fatal("platform is nil")
	}
	if cache != nil {
		cache.Close()
		t.Fatal("unset AX_NONCE_DB must keep the in-memory cache")
	}
}

func TestPreparePlatformNonceDBOpenError(t *testing.T) {
	t.Setenv("AX_NONCE_DB", t.TempDir())
	p, cache, err := preparePlatform(os.Getenv("AX_NONCE_DB"))
	if err == nil {
		if cache != nil {
			cache.Close()
		}
		t.Fatal("a directory path must fail")
	}
	if p != nil || cache != nil {
		t.Fatal("a failed open must not return a platform")
	}

	missing := filepath.Join(t.TempDir(), "no-such-dir", "nonces.db")
	if _, _, err := preparePlatform(missing); err == nil {
		t.Fatal("a missing parent directory must fail")
	}
	if _, _, err := preparePlatform("   "); err == nil {
		t.Fatal("a blank path must fail")
	}
}

func TestPreparePlatformNonceDBIsUsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonces.db")
	t.Setenv("AX_NONCE_DB", path)
	p, cache, err := preparePlatform(os.Getenv("AX_NONCE_DB"))
	if err != nil {
		t.Fatal(err)
	}
	if cache == nil {
		t.Fatal("AX_NONCE_DB must open SQLiteNonceCache")
	}
	t.Cleanup(func() { cache.Close() })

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
	if replay, err := cache.Use(from, nonce, time.Minute); err != nil || replay {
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
