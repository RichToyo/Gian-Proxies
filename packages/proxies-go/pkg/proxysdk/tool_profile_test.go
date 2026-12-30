package proxysdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

func TestToolProfileDecoding(t *testing.T) {
	var legacy SessionCreateParams
	var full SessionCreateParams
	if err := DecodeSessionCreate([]byte(`{"sessionId":"s"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if err := DecodeSessionCreate([]byte(`{"sessionId":"s","toolProfile":"full"}`), &full); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(legacy)
	b, _ := json.Marshal(full)
	if !bytes.Equal(a, b) || bytes.Contains(a, []byte("toolProfile")) {
		t.Fatalf("legacy fingerprint changed: %s %s", a, b)
	}
	for _, raw := range []string{`{"toolProfile":null}`, `{"toolProfile":false}`, `{"toolProfile":""}`, `{"toolProfile":"HOST_ONLY"}`, `{"toolProfile":"host_only","nativeSession":{"id":"old"}}`} {
		var e *WireRequestError
		err := DecodeSessionCreate([]byte(raw), &SessionCreateParams{})
		if !errors.As(err, &e) || e.Code != CodeInvalidParams {
			t.Fatalf("invalid profile did not return INVALID_PARAMS: %s: %v", raw, err)
		}
	}
}

func TestHostMCPName(t *testing.T) {
	for _, name := range []string{"Bash", "mcp__gian__", "mcp__gian__lookup sudo", "mcp__gian__nested__tool", "mcp__gian_other__lookup", "mcp__gian__lookup\n"} {
		if HostMCPName(name, "gian") {
			t.Errorf("untrusted tool: %q", name)
		}
	}
	if !HostMCPName("mcp__gian__lookup", "gian") {
		t.Fatal("expected scoped tool")
	}
}
