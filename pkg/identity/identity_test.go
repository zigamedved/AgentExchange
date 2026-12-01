package identity_test

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/zigamedved/agent-exchange/pkg/identity"
	"github.com/zigamedved/agent-exchange/pkg/protocol"
)

const (
	testFrom   = "agent://org-a/sender"
	testTo     = "agent://org-b/target"
	testMethod = "a2a_sendMessage"
)

func mustIdentity(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Signing metadata is carried inside params.message.metadata, which is also
// the JSON historically hashed as the payload. A signature can be computed
// only before that metadata exists, so verification must still succeed after
// the sender embeds x-ax-sig, x-ax-from, x-ax-nonce, and x-ax-ts.
func TestVerifyMessage_SucceedsAfterSigningMetadataEmbedded(t *testing.T) {
	id := mustIdentity(t)
	params := []byte(`{"message":{"role":"user","parts":[{"kind":"text","text":"hi"}]}}`)
	sig, nonce, ts, err := id.SignMessage(testFrom, testTo, testMethod, params)
	if err != nil {
		t.Fatal(err)
	}
	if err := identity.VerifyMessage(id.PublicKeyBase64(), testFrom, testTo, testMethod, nonce, ts, params, sig); err != nil {
		t.Fatalf("same params bytes should verify: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(params, &doc); err != nil {
		t.Fatal(err)
	}
	msg := doc["message"].(map[string]any)
	msg["metadata"] = map[string]any{
		"x-ax-from":  testFrom,
		"x-ax-nonce": nonce,
		"x-ax-ts":    ts,
		"x-ax-sig":   sig,
	}
	wrapped, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := identity.VerifyMessage(id.PublicKeyBase64(), testFrom, testTo, testMethod, nonce, ts, wrapped, sig); err != nil {
		t.Fatalf("verification failed once signing metadata is embedded in params: %v", err)
	}
}

func TestSignVerifyTable(t *testing.T) {
	id := mustIdentity(t)
	other := mustIdentity(t)
	params := []byte(`{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"metadata":{"purpose":"demo"}}}`)
	sig, nonce, ts, err := id.SignMessage(testFrom, testTo, testMethod, params)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := id.AttachSignature(testFrom, testTo, testMethod, params)
	if err != nil {
		t.Fatal(err)
	}
	var attached struct {
		Message struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"message"`
	}
	if err := json.Unmarshal(signed, &attached); err != nil {
		t.Fatal(err)
	}
	if attached.Message.Metadata["purpose"] != "demo" {
		t.Fatalf("non-signing metadata was dropped: %#v", attached.Message.Metadata)
	}
	attachedSig, _ := attached.Message.Metadata[identity.MetaSignature].(string)
	attachedNonce, _ := attached.Message.Metadata[identity.MetaNonce].(string)
	attachedTS, _ := attached.Message.Metadata[identity.MetaTimestamp].(float64)

	reordered := []byte(`{"message":{"metadata":{"purpose":"demo"},"parts":[{"text":"hello","kind":"text"}],"role":"user"}}`)
	tamperedText := []byte(`{"message":{"role":"user","parts":[{"kind":"text","text":"goodbye"}],"metadata":{"purpose":"demo"}}}`)
	extraMeta := []byte(`{"message":{"role":"user","parts":[{"kind":"text","text":"hello"}],"metadata":{"purpose":"demo","trace":"1"}}}`)

	cases := []struct {
		name   string
		pub    string
		from   string
		to     string
		method string
		nonce  string
		ts     int64
		params []byte
		sig    string
		wantOK bool
	}{
		{
			name: "round trip", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: params, sig: sig, wantOK: true,
		},
		{
			name: "attached signing metadata", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: attachedNonce, ts: int64(attachedTS), params: signed, sig: attachedSig, wantOK: true,
		},
		{
			name: "reordered keys", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: reordered, sig: sig, wantOK: true,
		},
		{
			name: "tampered text", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: tamperedText, sig: sig, wantOK: false,
		},
		{
			name: "tampered metadata", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: extraMeta, sig: sig, wantOK: false,
		},
		{
			name: "tampered from", pub: id.PublicKeyBase64(), from: "agent://org-a/other", to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: params, sig: sig, wantOK: false,
		},
		{
			name: "tampered to", pub: id.PublicKeyBase64(), from: testFrom, to: "agent://org-b/other",
			method: testMethod, nonce: nonce, ts: ts, params: params, sig: sig, wantOK: false,
		},
		{
			name: "tampered method", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: "a2a_getTask", nonce: nonce, ts: ts, params: params, sig: sig, wantOK: false,
		},
		{
			name: "tampered nonce", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: "other-nonce", ts: ts, params: params, sig: sig, wantOK: false,
		},
		{
			name: "tampered timestamp", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts + 1, params: params, sig: sig, wantOK: false,
		},
		{
			name: "wrong key", pub: other.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: params, sig: sig, wantOK: false,
		},
		{
			name: "short public key", pub: base64.URLEncoding.EncodeToString([]byte("short")), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: params, sig: sig, wantOK: false,
		},
		{
			name: "bad signature encoding", pub: id.PublicKeyBase64(), from: testFrom, to: testTo,
			method: testMethod, nonce: nonce, ts: ts, params: params, sig: "!!!", wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := identity.VerifyMessage(tc.pub, tc.from, tc.to, tc.method, tc.nonce, tc.ts, tc.params, tc.sig)
			if tc.wantOK && err != nil {
				t.Fatal(err)
			}
			if !tc.wantOK && err == nil {
				t.Fatal("expected verification to fail")
			}
		})
	}
}

func TestSignMessage_RejectsInvalidParamsJSON(t *testing.T) {
	id := mustIdentity(t)
	if _, _, _, err := id.SignMessage(testFrom, testTo, testMethod, []byte(`{`)); err == nil {
		t.Fatal("expected invalid JSON to fail")
	}
}

func TestVerifyMessage_RejectsDuplicateObjectKeys(t *testing.T) {
	id := mustIdentity(t)
	params := []byte(`{"message":{"role":"user","parts":[{"kind":"text","text":"hi"}]},"message":{"role":"agent","parts":[{"kind":"text","text":"other"}]}}`)
	if _, _, _, err := id.SignMessage(testFrom, testTo, testMethod, params); err == nil {
		t.Fatal("expected duplicate keys to fail signing")
	}
	sig, nonce, ts, err := id.SignMessage(testFrom, testTo, testMethod, []byte(`{"message":{"role":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	pub := id.PublicKeyBase64()
	if err := identity.VerifyMessage(pub, testFrom, testTo, testMethod, nonce, ts, params, sig); err == nil {
		t.Fatal("canonical hash accepted duplicate keys")
	}
	if err := identity.VerifyRawMessage(pub, testFrom, testTo, testMethod, nonce, ts, params, sig); err == nil {
		t.Fatal("raw hash accepted duplicate keys")
	}
}

func TestSignMessage_EmptyParamsMatchEmptyObject(t *testing.T) {
	id := mustIdentity(t)
	sig, nonce, ts, err := id.SignMessage(testFrom, testTo, testMethod, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub := id.PublicKeyBase64()
	for _, params := range [][]byte{nil, {}, []byte("  "), []byte("{}")} {
		if err := identity.VerifyMessage(pub, testFrom, testTo, testMethod, nonce, ts, params, sig); err != nil {
			t.Fatalf("params %q: %v", params, err)
		}
	}
	if err := identity.VerifyMessage(pub, testFrom, testTo, testMethod, nonce, ts, []byte("null"), sig); err == nil {
		t.Fatal("null params should not verify as an empty object")
	}
}

func TestAttachSignature_QuoteParamsStayIntact(t *testing.T) {
	id := mustIdentity(t)
	params := protocol.QuoteRequestParams{
		SkillID:         "writing",
		TaskDescription: "Write a note",
		Nonce:           "quote-nonce",
		Timestamp:       1_743_100_000_000,
		FromAgent:       testFrom,
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := id.AttachSignature(testFrom, testTo, protocol.MethodQuoteRequest, raw)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SkillID string `json:"skill_id"`
		Message struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"message"`
	}
	if err := json.Unmarshal(signed, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SkillID != "writing" {
		t.Fatalf("quote field changed: %#v", doc)
	}
	sig, _ := doc.Message.Metadata[identity.MetaSignature].(string)
	nonce, _ := doc.Message.Metadata[identity.MetaNonce].(string)
	ts, _ := doc.Message.Metadata[identity.MetaTimestamp].(float64)
	if err := identity.VerifyMessage(id.PublicKeyBase64(), testFrom, testTo, protocol.MethodQuoteRequest, nonce, int64(ts), signed, sig); err != nil {
		t.Fatal(err)
	}
}
