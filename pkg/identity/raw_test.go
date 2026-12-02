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

func TestLegacyRawParamsDropsRunOfSigningKeys(t *testing.T) {
	// json.Marshal of a metadata map writes a kept field first, then the
	// signing keys. Each per-key span overlaps the next, and the last key
	// used to survive.
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "kept field then four signing keys",
			src:  `{"message":{"metadata":{"purpose":"keep  me","x-ax-from":"f","x-ax-nonce":"n","x-ax-sig":"s","x-ax-ts":1}}}`,
			want: `{"message":{"metadata":{"purpose":"keep  me"}}}`,
		},
		{
			name: "space before the comma of a trailing run",
			src:  `{"message":{"metadata":{"purpose":"keep" , "x-ax-sig":"s","x-ax-ts":1}}}`,
			want: `{"message":{"metadata":{"purpose":"keep"}}}`,
		},
		{
			name: "signing keys then a kept field",
			src:  `{"message":{"metadata":{"x-ax-from":"f","x-ax-sig":"s","purpose":"keep"}}}`,
			want: `{"message":{"metadata":{"purpose":"keep"}}}`,
		},
		{
			name: "signing keys between kept fields",
			src:  `{"message":{"metadata":{"a":1,"x-ax-from":"f","x-ax-nonce":"n","b":2}}}`,
			want: `{"message":{"metadata":{"a":1,"b":2}}}`,
		},
		{
			name: "pretty kept field then several signing keys",
			src:  "{\n  \"message\": {\n    \"metadata\": {\n      \"purpose\": \"keep\",\n      \"x-ax-from\": \"f\",\n      \"x-ax-sig\": \"s\",\n      \"x-ax-ts\": 1\n    }\n  }\n}",
			want: "{\n  \"message\": {\n    \"metadata\": {\n      \"purpose\": \"keep\"\n    }\n  }\n}",
		},
		{
			name: "all signing keys removed",
			src:  `{"message":{"role":"user","metadata":{"x-ax-from":"f","x-ax-sig":"s","x-ax-ts":1}}}`,
			want: `{"message":{"role":"user"}}`,
		},
		{
			name: "space before the comma of a removed metadata object",
			src:  `{"message":{"role":"user" ,"metadata":{"x-ax-sig":"s","x-ax-ts":1}}}`,
			want: `{"message":{"role":"user"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := legacyRawParams([]byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, []byte(tc.want)) {
				t.Fatalf("got %s\nwant %s", got, tc.want)
			}
			if bytes.Contains(got, []byte("x-ax-")) {
				t.Fatalf("signing key still present: %s", got)
			}
		})
	}
}

func TestApplyCutsMergesOverlappingRanges(t *testing.T) {
	src := []byte("abcdef")
	cases := []struct {
		name string
		cuts []byteCut
		want string
	}{
		{name: "overlap", cuts: []byteCut{{1, 4}, {3, 5}}, want: "af"},
		{name: "adjacent", cuts: []byteCut{{1, 3}, {3, 5}}, want: "af"},
		{name: "unsorted overlap", cuts: []byteCut{{3, 5}, {1, 4}}, want: "af"},
		{name: "gap", cuts: []byteCut{{1, 2}, {4, 5}}, want: "acdf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := applyCuts(src, tc.cuts)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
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
