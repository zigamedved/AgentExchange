package platform_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zigamedved/agent-exchange/pkg/platform"
	"github.com/zigamedved/agent-exchange/pkg/protocol"
)

// WithSignatureVerification used to be stored and ignored. Turning it on must
// require a signature, and a signature bound to the routed agent must still pass.
func TestWithSignatureVerificationFlagIsHonored(t *testing.T) {
	t.Run("rejects unsigned", func(t *testing.T) {
		e := setupSigEnv(t, platform.WithSignatureVerification(true))
		body := unsignedBody(t, protocol.MethodSendMessage, textParams("hi"))
		status, respBody, hits := e.route(t, e.targetID, body, false)
		if status != http.StatusForbidden || hits != 0 || e.credits(t) != 100 {
			t.Fatalf("status %d hits %d credits %v body %s", status, hits, e.credits(t), respBody)
		}
		if !strings.Contains(respBody, "signature required") {
			t.Fatalf("body %s", respBody)
		}
	})

	t.Run("accepts a signature bound to the target", func(t *testing.T) {
		e := setupSigEnv(t, platform.WithSignatureVerification(true))
		body := signedBody(t, e.sender, e.fromURI, e.toURI, protocol.MethodSendMessage, textParams("hi"))
		status, respBody, hits := e.route(t, e.targetID, body, false)
		if status != http.StatusOK || hits != 1 || e.credits(t) != 90 {
			t.Fatalf("status %d hits %d credits %v body %s", status, hits, e.credits(t), respBody)
		}
	})
}
