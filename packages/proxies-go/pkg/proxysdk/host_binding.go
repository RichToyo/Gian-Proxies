package proxysdk

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
)

const hostBindingDomainTag = "gian.proxy/2.1/session.create/host-binding/v1"

// NativeSessionHostBinding captures the 4-tuple bound to the Host process.
type NativeSessionHostBinding struct {
	PluginID        string
	SessionID       string
	NativeSessionID string
	CWD             string
}

func hostBindingPayload(binding NativeSessionHostBinding) []byte {
	payload, _ := MarshalJSJSON([]string{
		hostBindingDomainTag,
		binding.PluginID,
		binding.SessionID,
		binding.NativeSessionID,
		binding.CWD,
	})
	return payload
}

// SignHostBinding computes the 43-char unpadded base64url HMAC-SHA256 proof
// using the UTF-8 bytes of key, matching packages/proxy-protocol/src/host-binding.ts
// byte-for-byte including literal U+2028/U+2029 and unescaped HTML characters.
func SignHostBinding(key string, binding NativeSessionHostBinding) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(hostBindingPayload(binding))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyHostBinding verifies proof against key and binding in constant time.
func VerifyHostBinding(key string, binding NativeSessionHostBinding, proof string) bool {
	if key == "" || len(proof) != 43 {
		return false
	}
	expected := SignHostBinding(key, binding)
	return hmac.Equal([]byte(expected), []byte(proof))
}

// QuotaIdentity computes HMAC-SHA256(hexDecode(identityNonce), JSON.stringify(parts))
// as lowercase 64-char hex, matching packages/proxy-protocol/src/official-quota-control.ts.
func QuotaIdentity(parts []any, identityNonce string) (string, error) {
	key, err := hex.DecodeString(identityNonce)
	if err != nil || len(key) != 32 {
		return "", ErrConfigValueInvalid("identityNonce must be 64 lowercase hex characters.")
	}
	payload, err := MarshalJSJSON(parts)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// HasBoundQuotaHome mirrors hasBoundQuotaHome(env, providerHome) from proxy-protocol.
func HasBoundQuotaHome(getenv func(string) string, providerHomeEnv string) bool {
	agentHome := getenv(AgentHomeEnv)
	providerHome := getenv(providerHomeEnv)
	runtimeBin := getenv(RuntimeBinEnv)
	if agentHome == "" || providerHome == "" || runtimeBin == "" {
		return false
	}
	if !filepath.IsAbs(agentHome) || !filepath.IsAbs(providerHome) || !filepath.IsAbs(runtimeBin) {
		return false
	}
	return filepath.Clean(providerHome) == filepath.Clean(agentHome)
}
