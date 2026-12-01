package platform_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zigamedved/agent-exchange/pkg/identity"
	"github.com/zigamedved/agent-exchange/pkg/platform"
	"github.com/zigamedved/agent-exchange/pkg/protocol"
	"github.com/zigamedved/agent-exchange/pkg/registry"
	axhttp "github.com/zigamedved/agent-exchange/pkg/transport/http"
)

const callPriceUSD = 10.0

type sigEnv struct {
	srv       *httptest.Server
	hits      *atomic.Int32
	callerKey string
	sender    *identity.Identity
	fromURI   string
	toURI     string
	otherURI  string
	nokeyURI  string
	targetID  string
	otherID   string
}

func setupSigEnv(t *testing.T, opts ...platform.Option) *sigEnv {
	t.Helper()
	hits := &atomic.Int32{}
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"id":"task-1","status":{"state":"completed"}}}`)
	}))
	t.Cleanup(mock.Close)

	options := []platform.Option{
		platform.WithRegistration(platform.RegistrationOpen),
		platform.WithDefaultCredits(100),
	}
	options = append(options, opts...)
	srv := httptest.NewServer(platform.New(options...).Handler())
	t.Cleanup(srv.Close)

	caller := createOrg(t, srv.URL, "Caller", "public")
	provider := createOrg(t, srv.URL, "Provider", "public")
	callerKey := caller["api_key"].(string)
	providerKey := provider["api_key"].(string)

	sender, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	registerRouted(t, srv.URL, callerKey, "sender", "http://127.0.0.1:1", protocol.AgentCard{
		Name:     "sender",
		AXPubKey: sender.PublicKeyBase64(),
	})
	registerRouted(t, srv.URL, callerKey, "nokey", "http://127.0.0.1:1", protocol.AgentCard{Name: "nokey"})

	price := &protocol.Pricing{Model: "per-call", PerCallUSD: callPriceUSD}
	targetID := registerRouted(t, srv.URL, providerKey, "target", mock.URL, protocol.AgentCard{
		Name:      "target",
		AXPricing: price,
	})
	otherID := registerRouted(t, srv.URL, providerKey, "other", mock.URL, protocol.AgentCard{
		Name:      "other",
		AXPricing: price,
	})

	return &sigEnv{
		srv:       srv,
		hits:      hits,
		callerKey: callerKey,
		sender:    sender,
		fromURI:   platform.AgentURI(caller["id"].(string), "sender"),
		toURI:     platform.AgentURI(provider["id"].(string), "target"),
		otherURI:  platform.AgentURI(provider["id"].(string), "other"),
		nokeyURI:  platform.AgentURI(caller["id"].(string), "nokey"),
		targetID:  targetID,
		otherID:   otherID,
	}
}

func registerRouted(t *testing.T, base, key, name, endpoint string, card protocol.AgentCard) string {
	t.Helper()
	resp := post(t, base+"/platform/v1/agents", key, registry.RegisterRequest{
		Name:        name,
		EndpointURL: endpoint,
		AgentCard:   card,
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("register %s: status %d — %s", name, resp.StatusCode, body)
	}
	var out map[string]string
	decodeJSON(t, resp.Body, &out)
	return out["agent_id"]
}

func (e *sigEnv) route(t *testing.T, agentID string, body []byte, stream bool) (int, string, int32) {
	t.Helper()
	before := e.hits.Load()
	url := e.srv.URL + "/platform/v1/route/" + agentID
	if stream {
		url += "/stream"
	}
	resp := postRaw(t, url, e.callerKey, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), e.hits.Load() - before
}

func (e *sigEnv) credits(t *testing.T) float64 {
	t.Helper()
	resp := get(t, e.srv.URL+"/platform/v1/orgs/me", e.callerKey)
	defer resp.Body.Close()
	var me map[string]any
	decodeJSON(t, resp.Body, &me)
	return me["credits"].(float64)
}

func postRaw(t *testing.T, url, apiKey string, body []byte) *http.Response {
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
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func textParams(text string) map[string]any {
	return map[string]any{
		"message": map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"kind": "text", "text": text}},
		},
	}
}

func signedBody(t *testing.T, id *identity.Identity, from, to, method string, params any) []byte {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := id.AttachSignature(from, to, method, raw)
	if err != nil {
		t.Fatal(err)
	}
	return rpcEnvelope(t, method, signed)
}

func signedBodyAt(t *testing.T, id *identity.Identity, from, to, method, nonce string, ts int64, params any) []byte {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := id.AttachSignatureAt(from, to, method, nonce, ts, raw)
	if err != nil {
		t.Fatal(err)
	}
	return rpcEnvelope(t, method, signed)
}

func unsignedBody(t *testing.T, method string, params any) []byte {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return rpcEnvelope(t, method, raw)
}

func rpcEnvelope(t *testing.T, method string, params []byte) []byte {
	t.Helper()
	env := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      string          `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}{JSONRPC: "2.0", ID: "1", Method: method, Params: params}
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func remarshal(t *testing.T, body []byte) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mutate(t *testing.T, body []byte, fn func(map[string]any)) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	fn(env)
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type routeCase struct {
	name        string
	opts        []platform.Option
	build       func(t *testing.T, e *sigEnv) (agentID string, body []byte)
	stream      bool
	replay      bool
	wantStatus  int
	wantCredits float64
	wantHits    int32
	wantErr     string
}

func TestRoutedSignatureTable(t *testing.T) {
	method := protocol.MethodSendMessage
	cases := []routeCase{
		{
			name: "bound signature round trip",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "reordered json still verifies",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				body := signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
				return e.targetID, remarshal(t, body)
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "tampered text",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				body := signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
				return e.targetID, mutate(t, body, func(env map[string]any) {
					params := env["params"].(map[string]any)
					msg := params["message"].(map[string]any)
					parts := msg["parts"].([]any)
					parts[0].(map[string]any)["text"] = "tampered"
				})
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "signature verification failed",
		},
		{
			name: "tampered sender",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				body := signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
				return e.targetID, mutate(t, body, func(env map[string]any) {
					params := env["params"].(map[string]any)
					msg := params["message"].(map[string]any)
					meta := msg["metadata"].(map[string]any)
					// Lookup is case-insensitive, so the sender's key is still found,
					// but the signed "from" string no longer matches.
					meta["x-ax-from"] = strings.TrimSuffix(e.fromURI, "sender") + "SENDER"
				})
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "signature verification failed",
		},
		{
			name: "timestamp outside freshness window",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				ts := time.Now().Add(-6 * time.Minute).UnixMilli()
				return e.targetID, signedBodyAt(t, e.sender, e.fromURI, e.toURI, method, "stale", ts, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "freshness window",
		},
		{
			name: "future timestamp outside freshness window",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				ts := time.Now().Add(6 * time.Minute).UnixMilli()
				return e.targetID, signedBodyAt(t, e.sender, e.fromURI, e.toURI, method, "future", ts, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "freshness window",
		},
		{
			name: "timestamp inside freshness window",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				ts := time.Now().Add(-4 * time.Minute).UnixMilli()
				return e.targetID, signedBodyAt(t, e.sender, e.fromURI, e.toURI, method, "recent", ts, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "replay of a verified signature",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
			},
			replay:     true,
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "signature for another agent",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				// Signed for target, delivered to the other agent.
				return e.otherID, signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "signature verification failed",
		},
		{
			name: "unsigned allowed by default",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, unsignedBody(t, method, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "unsigned rejected when signatures are required",
			opts: []platform.Option{platform.WithRequireSignatures(true)},
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, unsignedBody(t, method, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "signature required",
		},
		{
			name: "bound signature accepted when signatures are required",
			opts: []platform.Option{platform.WithRequireSignatures(true)},
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.fromURI, e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "unknown sender allowed when signatures are optional",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, "agent://org-missing/ghost", e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "unknown sender rejected when signatures are required",
			opts: []platform.Option{platform.WithRequireSignatures(true)},
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, "agent://org-missing/ghost", e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "not in registry",
		},
		{
			name: "stale signature from an unknown sender is still rejected",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				ts := time.Now().Add(-6 * time.Minute).UnixMilli()
				return e.targetID, signedBodyAt(t, e.sender, "agent://org-missing/ghost", e.toURI, method, "stale-unknown", ts, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "freshness window",
		},
		{
			name: "sender with no public key allowed when signatures are optional",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.nokeyURI, e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "sender with no public key rejected when signatures are required",
			opts: []platform.Option{platform.WithRequireSignatures(true)},
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.nokeyURI, e.toURI, method, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "no public key",
		},
		{
			name: "empty to with the current hash accepted by default",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.fromURI, "", method, textParams("hi"))
			},
			wantStatus: http.StatusOK, wantCredits: 90, wantHits: 1,
		},
		{
			name: "empty to rejected when signatures are required",
			opts: []platform.Option{platform.WithRequireSignatures(true)},
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, signedBody(t, e.sender, e.fromURI, "", method, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "signature verification failed",
		},
		{
			name: "incomplete signing metadata",
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				raw, err := json.Marshal(textParams("hi"))
				if err != nil {
					t.Fatal(err)
				}
				var params map[string]any
				if err := json.Unmarshal(raw, &params); err != nil {
					t.Fatal(err)
				}
				msg := params["message"].(map[string]any)
				msg["metadata"] = map[string]any{
					"x-ax-sig":  "abc",
					"x-ax-from": e.fromURI,
				}
				encoded, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				return e.targetID, rpcEnvelope(t, method, encoded)
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "incomplete signing metadata",
		},
		{
			name:   "stream unsigned rejected when signatures are required",
			opts:   []platform.Option{platform.WithRequireSignatures(true)},
			stream: true,
			build: func(t *testing.T, e *sigEnv) (string, []byte) {
				return e.targetID, unsignedBody(t, protocol.MethodSendStreamingMessage, textParams("hi"))
			},
			wantStatus: http.StatusForbidden, wantCredits: 100, wantHits: 0,
			wantErr: "signature required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := setupSigEnv(t, tc.opts...)
			agentID, body := tc.build(t, e)
			status, respBody, hits := e.route(t, agentID, body, tc.stream)
			if status != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", status, tc.wantStatus, respBody)
			}
			if tc.wantErr != "" && !strings.Contains(respBody, tc.wantErr) {
				t.Fatalf("body %q does not contain %q", respBody, tc.wantErr)
			}
			if got := e.credits(t); got != tc.wantCredits {
				t.Fatalf("credits %v, want %v", got, tc.wantCredits)
			}
			if hits != tc.wantHits {
				t.Fatalf("upstream hits %d, want %d", hits, tc.wantHits)
			}
			if !tc.replay {
				return
			}
			status, respBody, hits = e.route(t, agentID, body, tc.stream)
			if status != http.StatusForbidden {
				t.Fatalf("replay status %d: %s", status, respBody)
			}
			if !strings.Contains(respBody, "nonce already used") {
				t.Fatalf("replay body %q", respBody)
			}
			if got := e.credits(t); got != tc.wantCredits {
				t.Fatalf("replay billed again: credits %v", got)
			}
			if hits != 0 {
				t.Fatalf("replay was proxied, hits %d", hits)
			}
		})
	}
}

func TestTamperedCallDoesNotBurnNonce(t *testing.T) {
	e := setupSigEnv(t)
	body := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("hi"))
	bad := mutate(t, body, func(env map[string]any) {
		params := env["params"].(map[string]any)
		msg := params["message"].(map[string]any)
		parts := msg["parts"].([]any)
		parts[0].(map[string]any)["text"] = "tampered"
	})
	status, respBody, hits := e.route(t, e.targetID, bad, false)
	if status != http.StatusForbidden || hits != 0 {
		t.Fatalf("tampered status %d hits %d: %s", status, hits, respBody)
	}
	status, respBody, hits = e.route(t, e.targetID, body, false)
	if status != http.StatusOK || hits != 1 {
		t.Fatalf("original after tamper status %d hits %d: %s", status, hits, respBody)
	}
	if got := e.credits(t); got != 90 {
		t.Fatalf("credits %v", got)
	}
}

func TestRejectedForwardDoesNotBlockOriginal(t *testing.T) {
	e := setupSigEnv(t)
	body := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("hi"))
	status, respBody, hits := e.route(t, e.otherID, body, false)
	if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "signature verification failed") {
		t.Fatalf("forward status %d hits %d: %s", status, hits, respBody)
	}
	if got := e.credits(t); got != 100 {
		t.Fatalf("forward billed: %v", got)
	}
	status, respBody, hits = e.route(t, e.targetID, body, false)
	if status != http.StatusOK || hits != 1 {
		t.Fatalf("original status %d hits %d: %s", status, hits, respBody)
	}
	if got := e.credits(t); got != 90 {
		t.Fatalf("credits %v", got)
	}
}

func TestDistinctSignedCallsAreEachBilled(t *testing.T) {
	e := setupSigEnv(t)
	for i := 0; i < 2; i++ {
		body := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("hi"))
		status, respBody, hits := e.route(t, e.targetID, body, false)
		if status != http.StatusOK || hits != 1 {
			t.Fatalf("call %d status %d hits %d: %s", i, status, hits, respBody)
		}
	}
	if got := e.credits(t); got != 80 {
		t.Fatalf("credits %v, want 80", got)
	}
}

type recordingNonceCache struct {
	ttl    time.Duration
	replay bool
}

func (c *recordingNonceCache) Use(from, nonce string, ttl time.Duration) (bool, error) {
	c.ttl = ttl
	return c.replay, nil
}

func TestNonceCacheOption(t *testing.T) {
	cache := &recordingNonceCache{replay: true}
	e := setupSigEnv(t, platform.WithNonceCache(cache), platform.WithSignatureFreshness(time.Minute))
	body := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("hi"))
	status, respBody, hits := e.route(t, e.targetID, body, false)
	if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "nonce already used") {
		t.Fatalf("status %d hits %d: %s", status, hits, respBody)
	}
	if e.credits(t) != 100 {
		t.Fatalf("rejected replay was billed: %v", e.credits(t))
	}
	if cache.ttl != time.Minute {
		t.Fatalf("cache ttl %s, want 1m", cache.ttl)
	}
}

func TestSDKClientSignatureMatchesPlatform(t *testing.T) {
	for _, require := range []bool{false, true} {
		name := "permissive"
		if require {
			name = "require signatures"
		}
		t.Run(name, func(t *testing.T) {
			var opts []platform.Option
			if require {
				opts = []platform.Option{platform.WithRequireSignatures(true)}
			}
			e := setupSigEnv(t, opts...)
			routeURL := e.srv.URL + "/platform/v1/route/" + e.targetID
			plain := axhttp.NewClient(routeURL, e.callerKey)
			signed := plain.WithSigner(e.sender, e.fromURI, e.toURI)

			task, _, err := signed.SendMessage(context.Background(), &protocol.SendMessageParams{
				Message: protocol.NewTextMessage("hello from sdk"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if task == nil || task.ID == "" {
				t.Fatal("expected a task from the signed call")
			}
			if e.credits(t) != 90 || e.hits.Load() != 1 {
				t.Fatalf("credits %v hits %d", e.credits(t), e.hits.Load())
			}

			_, _, err = plain.SendMessage(context.Background(), &protocol.SendMessageParams{
				Message: protocol.NewTextMessage("unsigned"),
			})
			if require {
				if err == nil {
					t.Fatal("unsigned call should fail when signatures are required")
				}
				if e.credits(t) != 90 || e.hits.Load() != 1 {
					t.Fatalf("unsigned call was proxied: credits %v hits %d", e.credits(t), e.hits.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.credits(t) != 80 || e.hits.Load() != 2 {
				t.Fatalf("unsigned call: credits %v hits %d", e.credits(t), e.hits.Load())
			}
		})
	}
}

// pre02Sign signs the way SignMessage did before protocol 0.2: SHA-256 of the
// params bytes unchanged, empty or otherwise caller-supplied "to", and the
// same canonical signing input around that hash.
func pre02Sign(t *testing.T, id *identity.Identity, from, to, method, nonce string, ts int64, params []byte) string {
	t.Helper()
	sum := sha256.Sum256(params)
	payload := fmt.Sprintf("%x", sum)
	msg := fmt.Sprintf(`{"from":%s,"method":%s,"nonce":%s,"payload":%s,"to":%s,"ts":%d}`,
		mustJSONString(t, from), mustJSONString(t, method), mustJSONString(t, nonce),
		mustJSONString(t, payload), mustJSONString(t, to), ts)
	seed, err := base64.URLEncoding.DecodeString(id.PrivateKeySeedBase64())
	if err != nil {
		t.Fatal(err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return base64.URLEncoding.EncodeToString(ed25519.Sign(priv, []byte(msg)))
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// spliceSigningMeta inserts signing metadata before the message object's
// closing brace without remarshaling, so whitespace and key order stay put.
func spliceSigningMeta(t *testing.T, method string, params []byte, from, nonce, sig string, ts int64) []byte {
	t.Helper()
	meta, err := json.Marshal(map[string]any{
		identity.MetaFrom:      from,
		identity.MetaNonce:     nonce,
		identity.MetaSignature: sig,
		identity.MetaTimestamp: ts,
	})
	if err != nil {
		t.Fatal(err)
	}
	needle := []byte("\n  }\n}")
	insert := append([]byte(",\n    \"metadata\": "), meta...)
	insert = append(insert, needle...)
	spliced := bytes.Replace(params, needle, insert, 1)
	if bytes.Equal(spliced, params) {
		t.Fatalf("metadata was not spliced into %s", params)
	}
	// json.Marshal compacts RawMessage, which would erase the whitespace this
	// case exists to preserve. Assemble the envelope around the spliced bytes.
	methodJSON, err := json.Marshal(method)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	buf.WriteString(`{"jsonrpc":"2.0","id":"1","method":`)
	buf.Write(methodJSON)
	buf.WriteString(`,"params":`)
	buf.Write(spliced)
	buf.WriteByte('}')
	return buf.Bytes()
}

func envelopeWithSigningMeta(t *testing.T, method string, params []byte, from, nonce, sig string, ts int64) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(params, &doc); err != nil {
		t.Fatal(err)
	}
	msg, ok := doc["message"].(map[string]any)
	if !ok {
		t.Fatalf("params have no message object: %s", params)
	}
	meta, _ := msg["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		msg["metadata"] = meta
	}
	meta["x-ax-from"] = from
	meta["x-ax-nonce"] = nonce
	meta["x-ax-sig"] = sig
	meta["x-ax-ts"] = ts
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return rpcEnvelope(t, method, raw)
}

func TestPre02RawPayloadHash(t *testing.T) {
	method := protocol.MethodSendMessage
	const nonce = "pre02-nonce"

	canonical := []byte(`{"message":{"parts":[{"kind":"text","text":"hi"}],"role":"user"}}`)
	pretty := []byte("{\n  \"message\": {\n    \"role\": \"user\",\n    \"parts\": [{\"kind\": \"text\", \"text\": \"hi\"}]\n  }\n}")
	structParams := protocol.SendMessageParams{Message: protocol.NewTextMessage("hi")}
	structJSON, err := json.Marshal(structParams)
	if err != nil {
		t.Fatal(err)
	}

	e := setupSigEnv(t)
	ts := time.Now().UnixMilli()

	// The helper matches 0.2 SignMessage when the params are already canonical.
	current, err := e.sender.SignMessageAt(e.fromURI, "", method, nonce, ts, canonical)
	if err != nil {
		t.Fatal(err)
	}
	if got := pre02Sign(t, e.sender, e.fromURI, "", method, nonce, ts, canonical); got != current {
		t.Fatal("pre-0.2 hash of canonical params should match the current hash")
	}

	t.Run("already canonical raw hash with empty to", func(t *testing.T) {
		body := envelopeWithSigningMeta(t, method, canonical, e.fromURI, nonce, current, ts)
		status, respBody, hits := e.route(t, e.targetID, body, false)
		if status != http.StatusOK || hits != 1 {
			t.Fatalf("status %d hits %d: %s", status, hits, respBody)
		}
	})

	t.Run("pretty-printed raw hash", func(t *testing.T) {
		const nonce = "pretty-nonce"
		sig := pre02Sign(t, e.sender, e.fromURI, "", method, nonce, ts, pretty)
		body := spliceSigningMeta(t, method, pretty, e.fromURI, nonce, sig, ts)
		status, respBody, hits := e.route(t, e.targetID, body, false)
		if status != http.StatusOK || hits != 1 {
			t.Fatalf("status %d hits %d: %s", status, hits, respBody)
		}
		status, respBody, hits = e.route(t, e.targetID, body, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "nonce already used") {
			t.Fatalf("replay status %d hits %d: %s", status, hits, respBody)
		}
	})

	t.Run("SendMessageParams struct raw hash", func(t *testing.T) {
		// encoding/json writes role before parts. Canonical order is parts then role.
		// This is main's SignMessage: raw SHA-256 of SendMessageParams /
		// NewTextMessage, empty "to". The canonical and pretty subtests above
		// already billed, so credits are 80 before this call.
		if !bytes.Contains(structJSON, []byte(`"role":"user","parts":`)) {
			t.Fatalf("SendMessageParams JSON %s is not struct field order", structJSON)
		}
		const nonce = "struct-nonce"
		sig := pre02Sign(t, e.sender, e.fromURI, "", method, nonce, ts, structJSON)
		body := structRawEnvelope(t, method, structParams, e.fromURI, nonce, sig, ts)
		status, respBody, hits := e.route(t, e.targetID, body, false)
		if status != http.StatusOK || hits != 1 {
			t.Fatalf("status %d hits %d: %s\nsigned bytes: %s", status, hits, respBody, structJSON)
		}
		if got := e.credits(t); got != 70 {
			t.Fatalf("credits %v, want 70", got)
		}
		status, respBody, hits = e.route(t, e.targetID, body, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "nonce already used") {
			t.Fatalf("replay status %d hits %d: %s", status, hits, respBody)
		}
		if got := e.credits(t); got != 70 {
			t.Fatalf("replay billed again, credits %v", got)
		}
	})

	t.Run("SendMessageParams struct raw hash rejected when required", func(t *testing.T) {
		required := setupSigEnv(t, platform.WithRequireSignatures(true))
		emptySig := pre02Sign(t, required.sender, required.fromURI, "", method, "req-empty", ts, structJSON)
		body := structRawEnvelope(t, method, structParams, required.fromURI, "req-empty", emptySig, ts)
		status, respBody, hits := required.route(t, required.targetID, body, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "signature verification failed") {
			t.Fatalf("empty to status %d hits %d: %s", status, hits, respBody)
		}
		boundSig := pre02Sign(t, required.sender, required.fromURI, required.toURI, method, "req-bound", ts, structJSON)
		body = structRawEnvelope(t, method, structParams, required.fromURI, "req-bound", boundSig, ts)
		status, respBody, hits = required.route(t, required.targetID, body, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "signature verification failed") {
			t.Fatalf("bound raw hash status %d hits %d: %s", status, hits, respBody)
		}
		if got := required.credits(t); got != 100 {
			t.Fatalf("required mode billed a raw signature, credits %v", got)
		}
	})

	t.Run("tampered payload fails both hashes", func(t *testing.T) {
		const nonce = "tamper-nonce"
		sig := pre02Sign(t, e.sender, e.fromURI, "", method, nonce, ts, structJSON)
		body := structRawEnvelope(t, method, structParams, e.fromURI, nonce, sig, ts)
		tampered := bytes.Replace(body, []byte(`"text":"hi"`), []byte(`"text":"yo"`), 1)
		if bytes.Equal(tampered, body) {
			t.Fatal("payload was not tampered")
		}
		var wire struct {
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(tampered, &wire); err != nil {
			t.Fatal(err)
		}
		pub := e.sender.PublicKeyBase64()
		if err := identity.VerifyMessage(pub, e.fromURI, "", method, nonce, ts, wire.Params, sig); err == nil {
			t.Fatal("canonical hash accepted a tampered payload")
		}
		if err := identity.VerifyRawMessage(pub, e.fromURI, "", method, nonce, ts, wire.Params, sig); err == nil {
			t.Fatal("raw hash accepted a tampered payload")
		}
		status, respBody, hits := e.route(t, e.targetID, tampered, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "signature verification failed") {
			t.Fatalf("status %d hits %d: %s", status, hits, respBody)
		}
		if got := e.credits(t); got != 70 {
			t.Fatalf("tampered call was billed, credits %v", got)
		}
	})

	t.Run("raw hash still checks the target", func(t *testing.T) {
		const nonce = "bound-nonce"
		sig := pre02Sign(t, e.sender, e.fromURI, e.toURI, method, nonce, ts, structJSON)
		body := structRawEnvelope(t, method, structParams, e.fromURI, nonce, sig, ts)
		status, respBody, hits := e.route(t, e.otherID, body, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "signature verification failed") {
			t.Fatalf("forward status %d hits %d: %s", status, hits, respBody)
		}
		if got := e.credits(t); got != 70 {
			t.Fatalf("forward billed, credits %v", got)
		}
		status, respBody, hits = e.route(t, e.targetID, body, false)
		if status != http.StatusOK || hits != 1 {
			t.Fatalf("target status %d hits %d: %s", status, hits, respBody)
		}
		status, respBody, hits = e.route(t, e.targetID, body, false)
		if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "nonce already used") {
			t.Fatalf("replay status %d hits %d: %s", status, hits, respBody)
		}
	})
}

// structRawEnvelope embeds signing metadata with encoding/json struct order,
// which is how a typed client sends SendMessageParams after signing the
// marshal from before those keys existed.
func structRawEnvelope(t *testing.T, method string, params protocol.SendMessageParams, from, nonce, sig string, ts int64) []byte {
	t.Helper()
	params.Message.Metadata = protocol.Metadata{
		identity.MetaFrom:      from,
		identity.MetaNonce:     nonce,
		identity.MetaSignature: sig,
		identity.MetaTimestamp: ts,
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return rpcEnvelope(t, method, raw)
}

func TestNonceCacheFullDoesNotBill(t *testing.T) {
	cache := platform.NewMemoryNonceCache()
	cache.SetLimit(1)
	e := setupSigEnv(t, platform.WithNonceCache(cache))
	first := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("one"))
	status, respBody, hits := e.route(t, e.targetID, first, false)
	if status != http.StatusOK || hits != 1 {
		t.Fatalf("first status %d hits %d: %s", status, hits, respBody)
	}
	second := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("two"))
	status, respBody, hits = e.route(t, e.targetID, second, false)
	if status != http.StatusForbidden || hits != 0 || !strings.Contains(respBody, "nonce cache full") {
		t.Fatalf("full cache status %d hits %d: %s", status, hits, respBody)
	}
	if got := e.credits(t); got != 90 {
		t.Fatalf("full cache billed the second call, credits %v", got)
	}
}
