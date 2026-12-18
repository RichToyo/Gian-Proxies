package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyHarnessAndHome(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := filepath.Join(dir, "agy_acp_server.par")
	harness := filepath.Join(dir, "localharness")
	script := `#!/bin/sh
test "$ANTIGRAVITY_HARNESS_PATH" = "$HOME/localharness" || exit 2
test "$GEMINI_HOME" = "$HOME/agent" || exit 3
read -r request
echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"antigravity-acp","version":"1.0.0"}}}'
cat >/dev/null
`
	if err := os.WriteFile(server, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", harness+"_external"); err != nil {
		t.Fatal(err)
	}
	if _, err := pairedHarness(server); err == nil {
		t.Fatal("accepted harness outside server directory")
	}
	if err := os.WriteFile(harness, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIAN_AGENT_HOME", "~/agent")
	t.Setenv("HOME", dir)
	t.Setenv("GEMINI_HOME", "/wrong")
	t.Setenv("ANTIGRAVITY_HARNESS_PATH", "/wrong")
	got, err := Probe(context.Background(), server, os.Getenv)
	if err != nil || len(got.ContentRoots) != 2 || got.ContentRoots[1].Path != harness ||
		got.ConfigHome == nil || *got.ConfigHome != filepath.Join(dir, "agent") {
		t.Fatalf("legacy probe: %+v %v", got, err)
	}
}

func TestQAR1_Case3_AntigravityResolveBinaryMinimalPath(t *testing.T) {
	tmpHome := t.TempDir()
	localBinDir := filepath.Join(tmpHome, ".local", "bin")
	if err := os.MkdirAll(localBinDir, 0o755); err != nil {
		t.Fatalf("mkdir .local/bin: %v", err)
	}
	agyBin := filepath.Join(localBinDir, "agy")
	if err := os.WriteFile(agyBin, []byte("#!/bin/sh\necho 1.5.30\n"), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return tmpHome
		case "PATH":
			return "/usr/bin:/bin"
		default:
			return ""
		}
	}
	got := ResolveBinary(map[string]string{}, getenv)
	if got != agyBin {
		t.Fatalf("expected auto-resolved %q under minimal PATH, got %q", agyBin, got)
	}
}
