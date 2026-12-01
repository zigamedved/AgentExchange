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
// bytes. The platform still accepts that hash while require-signatures is off.
// See SPEC §4.3.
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
// SHA-256 of paramsJSON after the signing-metadata keys are removed, with
// every other key left in its original order. That is the hash SignMessage
// computed before protocol 0.2, over the params bytes from before those
// keys were attached.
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
	canonical, err := canonicalPayload(paramsJSON)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return fmt.Sprintf("%x", sum), nil
}

// rawPayloadHex is the pre-0.2 payload hash: SHA-256 of the params with
// signing metadata removed and the remaining keys in their original order.
func rawPayloadHex(paramsJSON []byte) (string, error) {
	raw, err := legacyRawParams(paramsJSON)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum), nil
}

// legacyRawParams drops signing metadata without sorting keys, so the result
// matches json.Marshal of a typed value from before those keys were attached.
func legacyRawParams(paramsJSON []byte) ([]byte, error) {
	if len(bytes.TrimSpace(paramsJSON)) == 0 {
		return append([]byte(nil), paramsJSON...), nil
	}
	dec := json.NewDecoder(bytes.NewReader(paramsJSON))
	dec.UseNumber()
	v, err := parseOrdered(dec)
	if err != nil {
		return nil, fmt.Errorf("params json: %w", err)
	}
	stripOrderedSigningMetadata(v)
	return encodeOrdered(v)
}

type orderedObject struct {
	keys []string
	vals []any
}

func parseOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := &orderedObject{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("object key")
				}
				val, err := parseOrdered(dec)
				if err != nil {
					return nil, err
				}
				obj.keys = append(obj.keys, key)
				obj.vals = append(obj.vals, val)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return obj, nil
		case '[':
			var arr []any
			for dec.More() {
				el, err := parseOrdered(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, el)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return arr, nil
		default:
			return nil, fmt.Errorf("unexpected delimiter")
		}
	default:
		return tok, nil
	}
}

func stripOrderedSigningMetadata(v any) {
	root, ok := v.(*orderedObject)
	if !ok {
		return
	}
	msgIdx := root.index("message")
	if msgIdx < 0 {
		return
	}
	msg, ok := root.vals[msgIdx].(*orderedObject)
	if !ok {
		return
	}
	metaIdx := msg.index("metadata")
	if metaIdx >= 0 {
		if meta, ok := msg.vals[metaIdx].(*orderedObject); ok {
			meta.deleteKeys(MetaSignature, MetaFrom, MetaNonce, MetaTimestamp)
			if len(meta.keys) == 0 {
				msg.deleteAt(metaIdx)
			}
		}
	}
	if len(msg.keys) == 0 {
		root.deleteAt(msgIdx)
	}
}

func (o *orderedObject) index(key string) int {
	for i, k := range o.keys {
		if k == key {
			return i
		}
	}
	return -1
}

func (o *orderedObject) deleteKeys(drop ...string) {
	skip := make(map[string]struct{}, len(drop))
	for _, k := range drop {
		skip[k] = struct{}{}
	}
	keys := make([]string, 0, len(o.keys))
	vals := make([]any, 0, len(o.vals))
	for i, k := range o.keys {
		if _, ok := skip[k]; ok {
			continue
		}
		keys = append(keys, k)
		vals = append(vals, o.vals[i])
	}
	o.keys = keys
	o.vals = vals
}

func (o *orderedObject) deleteAt(i int) {
	o.keys = append(o.keys[:i], o.keys[i+1:]...)
	o.vals = append(o.vals[:i], o.vals[i+1:]...)
}

func encodeOrdered(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeOrdered(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeOrdered(buf *bytes.Buffer, v any) error {
	switch n := v.(type) {
	case *orderedObject:
		buf.WriteByte('{')
		for i, k := range n.keys {
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeOrdered(buf, n.vals[i]); err != nil {
				return err
			}
			if i < len(n.keys)-1 {
				buf.WriteByte(',')
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, el := range n {
			if err := writeOrdered(buf, el); err != nil {
				return err
			}
			if i < len(n)-1 {
				buf.WriteByte(',')
			}
		}
		buf.WriteByte(']')
		return nil
	default:
		b, err := json.Marshal(n)
		if err != nil {
			return err
		}
		buf.Write(b)
		return nil
	}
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
