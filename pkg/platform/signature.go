package platform

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/zigamedved/agent-exchange/pkg/identity"
)

// AgentURI is the agent:// URI bound into a routed message signature.
// organization is the platform org id; name is the registered agent name.
func AgentURI(organization, name string) string {
	return "agent://" + organization + "/" + name
}

func (p *Platform) signaturesRequired() bool {
	return p.config.RequireSignatures || p.config.VerifySignatures
}

func (p *Platform) freshnessWindow() time.Duration {
	if p.config.SignatureFreshness <= 0 {
		return DefaultSignatureFreshness
	}
	return p.config.SignatureFreshness
}

func (p *Platform) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// verifyMessageSignature checks x-ax-sig on a routed call.
// toURI is the agent the call was routed to. A signature bound to a different
// agent does not verify.
//
// The payload hash for new signatures is canonical JSON. While
// require-signatures is off, a pre-0.2 raw SHA-256 of the params bytes is
// also accepted (identity.VerifyRawMessage). That fallback still checks to
// (the routed agent, or empty) and still consumes the nonce. Require-signatures
// mode does not use it.
//
// Unsigned calls are allowed unless require-signatures is on. A present
// signature is always checked for freshness, and a signature that verifies
// consumes its (from, nonce) pair so it cannot be replayed and billed again
// by this process.
func (p *Platform) verifyMessageSignature(body []byte, toURI string) error {
	var rpc struct {
		Method string `json:"method"`
		Params struct {
			Message struct {
				Metadata map[string]any `json:"metadata"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &rpc); err != nil {
		if p.signaturesRequired() {
			return fmt.Errorf("message signature required")
		}
		return nil
	}

	meta := rpc.Params.Message.Metadata
	sigB64, _ := meta[identity.MetaSignature].(string)
	if sigB64 == "" {
		if p.signaturesRequired() {
			return fmt.Errorf("message signature required")
		}
		return nil
	}

	fromURI, _ := meta[identity.MetaFrom].(string)
	nonce, _ := meta[identity.MetaNonce].(string)
	ts, tsOK := unixMilli(meta[identity.MetaTimestamp])
	if fromURI == "" || nonce == "" || !tsOK {
		return fmt.Errorf("incomplete signing metadata: need x-ax-from, x-ax-nonce, x-ax-ts")
	}
	if err := p.checkFreshness(ts); err != nil {
		return err
	}

	orgName, agentName, ok := splitAgentURI(fromURI)
	if !ok {
		return fmt.Errorf("invalid agent URI: %s", fromURI)
	}
	entry, found := p.registry.GetByName(orgName, agentName)
	if !found {
		if p.signaturesRequired() {
			return fmt.Errorf("sender not in registry")
		}
		p.logger.Warn("signature present but sender not in registry", "from", fromURI)
		return nil
	}
	pubKey := entry.AgentCard.AXPubKey
	if pubKey == "" {
		if p.signaturesRequired() {
			return fmt.Errorf("sender has no public key")
		}
		p.logger.Warn("signature present but agent has no public key", "from", fromURI)
		return nil
	}

	var fullRPC struct {
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &fullRPC); err != nil {
		return fmt.Errorf("signature verification failed for %s: %w", fromURI, err)
	}

	legacyTo := false
	legacyPayload := false
	err := identity.VerifyMessage(pubKey, fromURI, toURI, rpc.Method, nonce, ts, fullRPC.Params, sigB64)
	if err != nil && !p.signaturesRequired() && toURI != "" {
		if legacyErr := identity.VerifyMessage(pubKey, fromURI, "", rpc.Method, nonce, ts, fullRPC.Params, sigB64); legacyErr == nil {
			err = nil
			legacyTo = true
		}
	}
	// Pre-0.2 raw SHA-256, only while signatures are not required.
	// Signing keys are removed in place, so whitespace and key order survive.
	// to is still checked: the routed agent first, then an empty to.
	// The nonce is consumed below either way, so this cannot be replayed.
	if err != nil && !p.signaturesRequired() {
		if rawErr := identity.VerifyRawMessage(pubKey, fromURI, toURI, rpc.Method, nonce, ts, fullRPC.Params, sigB64); rawErr == nil {
			err = nil
			legacyPayload = true
		} else if toURI != "" {
			if rawErr := identity.VerifyRawMessage(pubKey, fromURI, "", rpc.Method, nonce, ts, fullRPC.Params, sigB64); rawErr == nil {
				err = nil
				legacyTo = true
				legacyPayload = true
			}
		}
	}
	if err != nil {
		return fmt.Errorf("signature verification failed for %s: %w", fromURI, err)
	}

	if p.config.NonceCache != nil {
		replay, err := p.config.NonceCache.Use(fromURI, nonce, p.freshnessWindow())
		if err != nil {
			return fmt.Errorf("nonce cache: %w", err)
		}
		if replay {
			return fmt.Errorf("nonce already used")
		}
	}

	p.logger.Info("signature verified", "from", fromURI, "to", toURI, "legacy_to", legacyTo, "legacy_payload", legacyPayload)
	return nil
}

func (p *Platform) checkFreshness(ts int64) error {
	delta := p.clock().UnixMilli() - ts
	if delta < 0 {
		delta = -delta
	}
	if delta > p.freshnessWindow().Milliseconds() {
		return fmt.Errorf("signature timestamp outside freshness window")
	}
	return nil
}

func splitAgentURI(uri string) (org, name string, ok bool) {
	rest, found := strings.CutPrefix(uri, "agent://")
	if !found || rest == "" {
		return "", "", false
	}
	org, name, found = strings.Cut(rest, "/")
	if !found || org == "" || name == "" {
		return "", "", false
	}
	return org, name, true
}

func unixMilli(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}
