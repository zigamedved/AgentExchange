package identity

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zigamedved/agent-exchange/pkg/protocol"
)

func TestLegacyRawParamsPreservesWhitespace(t *testing.T) {
	pretty := []byte("{\n  \"message\": {\n    \"role\": \"user\",\n    \"parts\": [{\"kind\": \"text\", \"text\": \"hi\"}]\n  }\n}")
	meta, err := json.Marshal(map[string]any{
		MetaFrom:      "agent://org/sender",
		MetaNonce:     "n",
		MetaSignature: "abc",
		MetaTimestamp: int64(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	needle := []byte("\n  }\n}")
	insert := append([]byte(",\n    \"metadata\": "), meta...)
	insert = append(insert, needle...)
	spliced := bytes.Replace(pretty, needle, insert, 1)
	if bytes.Equal(spliced, pretty) {
		t.Fatal("metadata was not spliced")
	}

	got, err := legacyRawParams(spliced)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, pretty) {
		t.Fatalf("pretty bytes changed\n got %s\nwant %s", got, pretty)
	}
}

func TestLegacyRawParamsPreservesStructOrder(t *testing.T) {
	params := protocol.SendMessageParams{Message: protocol.NewTextMessage("hi")}
	original, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	params.Message.Metadata = protocol.Metadata{
		MetaFrom:      "agent://org/sender",
		MetaNonce:     "n",
		MetaSignature: "abc",
		MetaTimestamp: int64(1),
	}
	withMeta, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	got, err := legacyRawParams(withMeta)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("struct bytes changed\n got %s\nwant %s", got, original)
	}
}

func TestLegacyRawParamsKeepsOtherMetadata(t *testing.T) {
	src := []byte("{\n  \"message\": {\n    \"metadata\": {\n      \"purpose\": \"keep  me\",\n      \"x-ax-sig\": \"abc\"\n    }\n  }\n}")
	got, err := legacyRawParams(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte(`"purpose": "keep  me"`)) {
		t.Fatalf("kept metadata was rewritten: %s", got)
	}
	if bytes.Contains(got, []byte("x-ax-sig")) {
		t.Fatalf("signing key still present: %s", got)
	}
}

func TestLegacyRawParamsDropsEmptyMessage(t *testing.T) {
	src := []byte(`{"product":"widget","message":{"metadata":{"x-ax-nonce":"n"}}}`)
	got, err := legacyRawParams(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(`{"product":"widget"}`)) {
		t.Fatalf("got %s", got)
	}
}

func TestSigningCutsRejectsDuplicateKeys(t *testing.T) {
	_, err := signingCuts([]byte(`{"message":{"role":"user"},"message":{"role":"agent"}}`))
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("err = %v", err)
	}
}
