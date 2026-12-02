package axhttp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zigamedved/agent-exchange/pkg/identity"
	"github.com/zigamedved/agent-exchange/pkg/protocol"
)

func TestClientSignerBindsTarget(t *testing.T) {
	id, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	const (
		from = "agent://org-a/sender"
		to   = "agent://org-b/target"
	)

	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "application/json")
		var req protocol.Request
		_ = json.Unmarshal(b, &req)
		if req.Method == protocol.MethodQuoteRequest {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"quote_id":"q","agent_uri":"`+to+`","price_usd":0.1,"sla_ms":1000,"expires_at":1,"commitment":"c"}}`)
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"final\":true}\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"1","result":{"id":"task-1","status":{"state":"completed"}}}`)
	}))
	defer srv.Close()

	plain := NewClient(srv.URL, "test-key")
	signed := plain.WithSigner(id, from, to)

	if _, _, err := plain.SendMessage(context.Background(), &protocol.SendMessageParams{
		Message: protocol.NewTextMessage("unsigned"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := signed.SendMessage(context.Background(), &protocol.SendMessageParams{
		Message: protocol.NewTextMessage("signed"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := signed.StreamMessage(context.Background(), &protocol.SendMessageParams{
		Message: protocol.NewTextMessage("stream"),
	}, func(event map[string]any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	quote, err := signed.RequestQuote(context.Background(), &protocol.QuoteRequestParams{
		SkillID:         "writing",
		TaskDescription: "a note",
		Nonce:           "n",
		Timestamp:       1,
		FromAgent:       from,
	})
	if err != nil {
		t.Fatal(err)
	}
	if quote.QuoteID != "q" {
		t.Fatalf("quote id %q", quote.QuoteID)
	}

	if len(bodies) != 4 {
		t.Fatalf("got %d requests", len(bodies))
	}
	assertUnsigned(t, bodies[0])
	assertSigned(t, id, from, to, protocol.MethodSendMessage, bodies[1])
	assertSigned(t, id, from, to, protocol.MethodSendStreamingMessage, bodies[2])
	assertSigned(t, id, from, to, protocol.MethodQuoteRequest, bodies[3])
}

func assertUnsigned(t *testing.T, body []byte) {
	t.Helper()
	meta := messageMeta(t, body)
	if _, ok := meta[identity.MetaSignature]; ok {
		t.Fatalf("unsigned client attached a signature: %s", body)
	}
}

func assertSigned(t *testing.T, id *identity.Identity, from, to, method string, body []byte) {
	t.Helper()
	var env struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	if env.Method != method {
		t.Fatalf("method %s, want %s", env.Method, method)
	}
	meta := messageMeta(t, body)
	sig, _ := meta[identity.MetaSignature].(string)
	nonce, _ := meta[identity.MetaNonce].(string)
	ts, _ := meta[identity.MetaTimestamp].(float64)
	gotFrom, _ := meta[identity.MetaFrom].(string)
	if sig == "" || nonce == "" || gotFrom != from || ts == 0 {
		t.Fatalf("incomplete signing metadata: %#v", meta)
	}
	if err := identity.VerifyMessage(id.PublicKeyBase64(), from, to, method, nonce, int64(ts), env.Params, sig); err != nil {
		t.Fatalf("client signature did not verify for %s: %v\nbody: %s", to, err, body)
	}
	if err := identity.VerifyMessage(id.PublicKeyBase64(), from, "agent://org-b/other", method, nonce, int64(ts), env.Params, sig); err == nil {
		t.Fatal("signature also verified for a different target")
	}
}

func messageMeta(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var env struct {
		Params struct {
			Message struct {
				Metadata map[string]any `json:"metadata"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	if env.Params.Message.Metadata == nil {
		return map[string]any{}
	}
	return env.Params.Message.Metadata
}
