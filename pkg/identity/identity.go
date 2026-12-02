// Package identity provides Ed25519 key management and message signing for AgentExchange.
// Every outbound message can be signed; receivers verify using the sender's
// public key retrieved from the platform registry or Agent Card.
package identity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/google/uuid"
)

// Metadata keys that carry a signature. They are written into
// params.message.metadata after the payload hash is computed, and verifiers
// remove them before hashing so the signature is not part of its own input.
const (
	MetaSignature = "x-ax-sig"
	MetaFrom      = "x-ax-from"
	MetaNonce     = "x-ax-nonce"
	MetaTimestamp = "x-ax-ts"
)

// Identity holds an agent's Ed25519 key pair.
type Identity struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

// New generates a fresh Ed25519 identity.
func New() (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	return &Identity{pub: pub, priv: priv}, nil
}

// FromPrivateKey loads an identity from a base64url-encoded private key seed.
func FromPrivateKey(b64 string) (*Identity, error) {
	seed, err := base64.URLEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("decode private key: %w", err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return &Identity{pub: priv.Public().(ed25519.PublicKey), priv: priv}, nil
}

// PublicKeyBase64 returns the base64url-encoded public key (used in Agent Cards).
func (id *Identity) PublicKeyBase64() string {
	return base64.URLEncoding.EncodeToString(id.pub)
}

// PrivateKeySeedBase64 returns the base64url-encoded 32-byte private key seed.
// Store this securely; it allows full key reconstruction.
func (id *Identity) PrivateKeySeedBase64() string {
	return base64.URLEncoding.EncodeToString(id.priv.Seed())
}

// ─── Message Signing ─────────────────────────────────────────────────────────

// SigningInput is the canonical representation of a message that is signed.
// It is serialized as sorted-key JSON before signing.
type SigningInput struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Method  string `json:"method"`
	Nonce   string `json:"nonce"`
	TS      int64  `json:"ts"`
	Payload string `json:"payload"` // SHA-256 hex of canonical JSON params
}

// SignMessage produces a base64url Ed25519 signature over the signing input.
// nonce and ts are generated. The payload hash is the SHA-256 of the canonical
// params with signing metadata removed, so the caller can embed the returned
// signature in params.message.metadata afterwards.
//
// This hash changed in protocol 0.2. Earlier signatures hashed the raw params
// bytes, including their whitespace and key order. The platform still accepts
// that hash while require-signatures is off. See SPEC §4.3.
func (id *Identity) SignMessage(from, to, method string, paramsJSON []byte) (sig, nonce string, ts int64, err error) {
	nonce = uuid.New().String()
	ts = time.Now().UnixMilli()
	sig, err = id.SignMessageAt(from, to, method, nonce, ts, paramsJSON)
	return
}

// SignMessageAt signs with a caller-supplied nonce and timestamp.
// ts is Unix milliseconds. paramsJSON is hashed canonically; signing metadata
// keys inside params.message.metadata are not part of the hash.
func (id *Identity) SignMessageAt(from, to, method, nonce string, ts int64, paramsJSON []byte) (string, error) {
	payload, err := payloadHex(paramsJSON)
	if err != nil {
		return "", err
	}

	input := SigningInput{
		From:    from,
		To:      to,
		Method:  method,
		Nonce:   nonce,
		TS:      ts,
		Payload: payload,
	}

	canonical, err := canonicalJSON(input)
	if err != nil {
		return "", err
	}
	sigBytes := ed25519.Sign(id.priv, canonical)
	return base64.URLEncoding.EncodeToString(sigBytes), nil
}

// AttachSignature signs paramsJSON and returns params with x-ax-sig, x-ax-from,
// x-ax-nonce, and x-ax-ts set on message.metadata. to is the target agent URI
// bound into the signature.
func (id *Identity) AttachSignature(from, to, method string, paramsJSON []byte) ([]byte, error) {
	sig, nonce, ts, err := id.SignMessage(from, to, method, paramsJSON)
	if err != nil {
		return nil, err
	}
	return insertSigningMetadata(paramsJSON, from, nonce, ts, sig)
}

// AttachSignatureAt is AttachSignature with a caller-supplied nonce and timestamp.
func (id *Identity) AttachSignatureAt(from, to, method, nonce string, ts int64, paramsJSON []byte) ([]byte, error) {
	sig, err := id.SignMessageAt(from, to, method, nonce, ts, paramsJSON)
	if err != nil {
		return nil, err
	}
	return insertSigningMetadata(paramsJSON, from, nonce, ts, sig)
}

// VerifyMessage verifies a signature produced by SignMessage or SignMessageAt.
func VerifyMessage(pubKeyB64, from, to, method, nonce string, ts int64, paramsJSON []byte, sigB64 string) error {
	payload, err := payloadHex(paramsJSON)
	if err != nil {
		return err
	}
	return verifyPayload(pubKeyB64, from, to, method, nonce, ts, payload, sigB64)
}

// VerifyRawMessage verifies a pre-0.2 signature. The payload hash is the
// SHA-256 of paramsJSON after the signing-metadata keys are removed in place.
// Every other byte is left as it was: key order, whitespace, and escaped
// strings do not change. That is the hash SignMessage computed before
// protocol 0.2, over the params bytes from before those keys were attached.
// A duplicate object key is rejected.
func VerifyRawMessage(pubKeyB64, from, to, method, nonce string, ts int64, paramsJSON []byte, sigB64 string) error {
	payload, err := rawPayloadHex(paramsJSON)
	if err != nil {
		return err
	}
	return verifyPayload(pubKeyB64, from, to, method, nonce, ts, payload, sigB64)
}

func verifyPayload(pubKeyB64, from, to, method, nonce string, ts int64, payload, sigB64 string) error {
	pubBytes, err := base64.URLEncoding.DecodeString(pubKeyB64)
	if err != nil {
		return fmt.Errorf("decode public key: %w", err)
	}
	if len(pubBytes) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid public key length %d", len(pubBytes))
	}

	input := SigningInput{
		From:    from,
		To:      to,
		Method:  method,
		Nonce:   nonce,
		TS:      ts,
		Payload: payload,
	}

	canonical, err := canonicalJSON(input)
	if err != nil {
		return err
	}

	sigBytes, err := base64.URLEncoding.DecodeString(sigB64)
	if err != nil {
		return fmt.Errorf("decode signature: %w", err)
	}

	if !ed25519.Verify(pubBytes, canonical, sigBytes) {
		return fmt.Errorf("signature verification failed")
	}
	return nil
}

// ─── Quote Commitment Signing ─────────────────────────────────────────────────

// SignQuote produces a commitment signature over (quoteID, priceUSD, slaMS, expiresAt, pubkey).
func (id *Identity) SignQuote(quoteID string, priceUSD float64, slaMS, expiresAt int64) (string, error) {
	input := map[string]any{
		"quote_id":   quoteID,
		"price_usd":  priceUSD,
		"sla_ms":     slaMS,
		"expires_at": expiresAt,
		"pubkey":     id.PublicKeyBase64(),
	}
	canonical, err := canonicalJSON(input)
	if err != nil {
		return "", err
	}
	sigBytes := ed25519.Sign(id.priv, canonical)
	return base64.URLEncoding.EncodeToString(sigBytes), nil
}

// ─── Key File I/O ─────────────────────────────────────────────────────────────

// SaveToFile writes the private key seed to a file (permissions 0600).
func (id *Identity) SaveToFile(path string) error {
	return os.WriteFile(path, []byte(id.PrivateKeySeedBase64()), 0600)
}

// LoadFromFile reads a private key seed from a file written by SaveToFile.
func LoadFromFile(path string) (*Identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	return FromPrivateKey(string(data))
}

// LoadOrCreate loads a key from path if it exists, otherwise generates and saves a new one.
func LoadOrCreate(path string) (*Identity, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		id, err := New()
		if err != nil {
			return nil, err
		}
		if err := id.SaveToFile(path); err != nil {
			return nil, err
		}
		return id, nil
	}
	return LoadFromFile(path)
}

// payloadHex is the SHA-256 hex of the canonical params, excluding signing metadata.
func payloadHex(paramsJSON []byte) (string, error) {
	if len(bytes.TrimSpace(paramsJSON)) != 0 {
		// Same structural checks as the raw hash, including duplicate keys.
		// A second message key must not verify under last-key-wins.
		if _, err := signingCuts(paramsJSON); err != nil {
			return "", err
		}
	}
	canonical, err := canonicalPayload(paramsJSON)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return fmt.Sprintf("%x", sum), nil
}

// rawPayloadHex is the pre-0.2 payload hash: SHA-256 of the params with
// signing metadata removed and every remaining byte left unchanged.
func rawPayloadHex(paramsJSON []byte) (string, error) {
	raw, err := legacyRawParams(paramsJSON)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum), nil
}

// legacyRawParams drops signing metadata without rewriting any other byte.
// Whitespace and key order of the remaining JSON stay as they were, which is
// what pre-0.2 SignMessage hashed before those keys were attached. An empty
// metadata object, or a message that only existed to hold it, is removed too.
func legacyRawParams(paramsJSON []byte) ([]byte, error) {
	if len(bytes.TrimSpace(paramsJSON)) == 0 {
		return append([]byte(nil), paramsJSON...), nil
	}
	cuts, err := signingCuts(paramsJSON)
	if err != nil {
		return nil, err
	}
	if len(cuts) == 0 {
		return append([]byte(nil), paramsJSON...), nil
	}
	return applyCuts(paramsJSON, cuts)
}

// byteCut is a half-open range of params bytes to delete.
type byteCut struct{ start, end int }

// parsedMember is one object member located in the original params bytes.
type parsedMember struct {
	key         string
	commaBefore int // index of the comma before this member, or -1
	keyStart    int // index of the key's opening quote
	valueEnd    int // offset just after the value
	commaAfter  int // index of the comma after this member, or -1
	child       []parsedMember
}

// signingCuts returns ranges covering the signing-metadata members.
// Removing them leaves every other byte, including whitespace and key order.
// A duplicate object key is an error so a second message body cannot ride
// along under encoding/json's last-key-wins rule.
func signingCuts(src []byte) ([]byteCut, error) {
	dec := json.NewDecoder(bytes.NewReader(src))
	dec.UseNumber()
	root, end, err := readJSONValue(dec, src)
	if err != nil {
		return nil, fmt.Errorf("params json: %w", err)
	}
	if rest := bytes.TrimSpace(src[end:]); len(rest) != 0 {
		return nil, fmt.Errorf("params json: trailing data")
	}
	return metadataCuts(root), nil
}

func readJSONValue(dec *json.Decoder, src []byte) ([]parsedMember, int, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, 0, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil, decoderOffset(dec), nil
	}
	switch delim {
	case '{':
		members, err := readJSONObject(dec, src)
		if err != nil {
			return nil, 0, err
		}
		return members, decoderOffset(dec), nil
	case '[':
		for dec.More() {
			if _, _, err := readJSONValue(dec, src); err != nil {
				return nil, 0, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, 0, err
		}
		return nil, decoderOffset(dec), nil
	default:
		return nil, 0, fmt.Errorf("unexpected delimiter %q", delim)
	}
}

func readJSONObject(dec *json.Decoder, src []byte) ([]parsedMember, error) {
	var members []parsedMember
	seen := map[string]struct{}{}
	for dec.More() {
		pre := decoderOffset(dec)
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("object key")
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("duplicate object key %q", key)
		}
		seen[key] = struct{}{}
		keyEnd := decoderOffset(dec)
		keyStart := locateKey(src, pre, keyEnd)
		child, valueEnd, err := readJSONValue(dec, src)
		if err != nil {
			return nil, err
		}
		commaAfter := -1
		if i := skipJSONSpace(src, valueEnd); i < len(src) && src[i] == ',' {
			commaAfter = i
		}
		members = append(members, parsedMember{
			key:         key,
			commaBefore: indexByteBetween(src, pre, keyStart, ','),
			keyStart:    keyStart,
			valueEnd:    valueEnd,
			commaAfter:  commaAfter,
			child:       child,
		})
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("want closing brace")
	}
	return members, nil
}

func decoderOffset(dec *json.Decoder) int {
	return int(dec.InputOffset())
}

func locateKey(src []byte, pre, keyEnd int) int {
	i := skipJSONSpace(src, pre)
	if i < keyEnd && i < len(src) && src[i] == ',' {
		i = skipJSONSpace(src, i+1)
	}
	return i
}

func skipJSONSpace(src []byte, i int) int {
	for i < len(src) {
		switch src[i] {
		case ' ', '\n', '\r', '\t':
			i++
		default:
			return i
		}
	}
	return i
}

func indexByteBetween(src []byte, from, to int, b byte) int {
	if to > len(src) {
		to = len(src)
	}
	for i := from; i < to; i++ {
		if src[i] == b {
			return i
		}
	}
	return -1
}

func metadataCuts(root []parsedMember) []byteCut {
	msg := memberByKey(root, "message")
	if msg == nil {
		return nil
	}
	meta := memberByKey(msg.child, "metadata")
	if meta == nil {
		return nil
	}
	dropped := 0
	kept := 0
	for _, m := range meta.child {
		if signingMetaKey(m.key) {
			dropped++
		} else {
			kept++
		}
	}
	if dropped == 0 {
		return nil
	}
	if kept > 0 {
		return spansForDropped(meta.child)
	}
	// The metadata object held only signing keys. Drop the member, and drop
	// message itself when it existed only to carry that object.
	if len(msg.child) == 1 {
		return []byteCut{memberCut(root, indexOf(root, msg))}
	}
	return []byteCut{memberCut(msg.child, indexOf(msg.child, meta))}
}

func memberByKey(members []parsedMember, key string) *parsedMember {
	for i := range members {
		if members[i].key == key {
			return &members[i]
		}
	}
	return nil
}

func signingMetaKey(key string) bool {
	switch key {
	case MetaSignature, MetaFrom, MetaNonce, MetaTimestamp:
		return true
	default:
		return false
	}
}

// memberCut covers one object member and the comma that separates it from
// its neighbor. A last member also takes whitespace before its comma.
func memberCut(members []parsedMember, i int) byteCut {
	m := members[i]
	if m.commaAfter >= 0 {
		return byteCut{m.keyStart, m.commaAfter + 1}
	}
	if i > 0 {
		return byteCut{members[i-1].valueEnd, m.valueEnd}
	}
	return byteCut{m.keyStart, m.valueEnd}
}

func indexOf(members []parsedMember, target *parsedMember) int {
	for i := range members {
		if &members[i] == target {
			return i
		}
	}
	return 0
}

// spansForDropped removes each run of signing keys in one span. A per-key
// span overlaps the next one: a non-last key includes its trailing comma, and
// the following last key starts at that same comma. One span for the run
// deletes every key in it.
func spansForDropped(members []parsedMember) []byteCut {
	var cuts []byteCut
	for i := 0; i < len(members); {
		if !signingMetaKey(members[i].key) {
			i++
			continue
		}
		start := i
		for i < len(members) && signingMetaKey(members[i].key) {
			i++
		}
		cuts = append(cuts, droppedRunSpan(members, start, i))
	}
	return cuts
}

func droppedRunSpan(members []parsedMember, start, end int) byteCut {
	first := members[start]
	last := members[end-1]
	if end == len(members) {
		// Trailing run. Start at the previous value so whitespace before the
		// separating comma is removed with the keys.
		if start > 0 {
			return byteCut{members[start-1].valueEnd, last.valueEnd}
		}
		return byteCut{first.keyStart, last.valueEnd}
	}
	if last.commaAfter >= 0 {
		return byteCut{first.keyStart, last.commaAfter + 1}
	}
	return byteCut{first.keyStart, last.valueEnd}
}

func applyCuts(src []byte, cuts []byteCut) ([]byte, error) {
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].start < cuts[j].start })
	merged := make([]byteCut, 0, len(cuts))
	for _, c := range cuts {
		if c.start < 0 || c.end < c.start || c.end > len(src) {
			return nil, fmt.Errorf("invalid params cut [%d,%d)", c.start, c.end)
		}
		if len(merged) == 0 {
			merged = append(merged, c)
			continue
		}
		prev := &merged[len(merged)-1]
		// Overlap or adjacency. Extending is required: skipping would leave
		// the later signing key in the hash.
		if c.start <= prev.end {
			if c.end > prev.end {
				prev.end = c.end
			}
			continue
		}
		merged = append(merged, c)
	}
	var buf bytes.Buffer
	at := 0
	for _, c := range merged {
		buf.Write(src[at:c.start])
		at = c.end
	}
	buf.Write(src[at:])
	return buf.Bytes(), nil
}

// canonicalPayload returns canonical JSON for the signed payload.
// Empty input is treated as {}. Signing metadata is removed so a signature
// embedded after signing does not change the hash. Key order and whitespace
// are not significant.
func canonicalPayload(paramsJSON []byte) ([]byte, error) {
	if len(bytes.TrimSpace(paramsJSON)) == 0 {
		return []byte("{}"), nil
	}
	var v any
	if err := json.Unmarshal(paramsJSON, &v); err != nil {
		return nil, fmt.Errorf("params json: %w", err)
	}
	stripSigningMetadata(v)
	if v == nil {
		return []byte("null"), nil
	}
	return marshalSorted(v)
}

// stripSigningMetadata removes the signature envelope from params.message.
// An empty metadata object or an empty message left behind by that removal
// is dropped so the hash matches the params from before the envelope was attached.
func stripSigningMetadata(v any) {
	root, ok := v.(map[string]any)
	if !ok {
		return
	}
	msg, ok := root["message"].(map[string]any)
	if !ok {
		return
	}
	if meta, ok := msg["metadata"].(map[string]any); ok {
		delete(meta, MetaSignature)
		delete(meta, MetaFrom)
		delete(meta, MetaNonce)
		delete(meta, MetaTimestamp)
		if len(meta) == 0 {
			delete(msg, "metadata")
		}
	}
	if len(msg) == 0 {
		delete(root, "message")
	}
}

// insertSigningMetadata sets the signature envelope on params.message.metadata.
func insertSigningMetadata(paramsJSON []byte, from, nonce string, ts int64, sig string) ([]byte, error) {
	if len(bytes.TrimSpace(paramsJSON)) == 0 {
		paramsJSON = []byte("{}")
	}
	var params map[string]any
	if err := json.Unmarshal(paramsJSON, &params); err != nil {
		return nil, fmt.Errorf("params json: %w", err)
	}
	if params == nil {
		params = map[string]any{}
	}

	var msg map[string]any
	if raw, exists := params["message"]; exists && raw != nil {
		var ok bool
		msg, ok = raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("params.message must be an object to carry a signature")
		}
	} else {
		msg = map[string]any{}
		params["message"] = msg
	}

	var meta map[string]any
	if raw, exists := msg["metadata"]; exists && raw != nil {
		var ok bool
		meta, ok = raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("params.message.metadata must be an object")
		}
	} else {
		meta = map[string]any{}
		msg["metadata"] = meta
	}

	meta[MetaFrom] = from
	meta[MetaNonce] = nonce
	meta[MetaTimestamp] = ts
	meta[MetaSignature] = sig
	return json.Marshal(params)
}

// ─── Canonical JSON ───────────────────────────────────────────────────────────

// canonicalJSON serializes v as JSON with keys sorted at every level.
// This ensures deterministic output for signing.
func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	// round-trip through sorted map to ensure key order
	var m any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return marshalSorted(m)
}

func marshalSorted(v any) ([]byte, error) {
	switch val := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		buf := []byte{'{'}
		for i, k := range keys {
			kJSON, err := json.Marshal(k)
			if err != nil {
				return nil, err
			}
			vJSON, err := marshalSorted(val[k])
			if err != nil {
				return nil, err
			}
			buf = append(buf, kJSON...)
			buf = append(buf, ':')
			buf = append(buf, vJSON...)
			if i < len(keys)-1 {
				buf = append(buf, ',')
			}
		}
		buf = append(buf, '}')
		return buf, nil

	case []any:
		buf := []byte{'['}
		for i, elem := range val {
			elemJSON, err := marshalSorted(elem)
			if err != nil {
				return nil, err
			}
			buf = append(buf, elemJSON...)
			if i < len(val)-1 {
				buf = append(buf, ',')
			}
		}
		buf = append(buf, ']')
		return buf, nil

	default:
		return json.Marshal(v)
	}
}
