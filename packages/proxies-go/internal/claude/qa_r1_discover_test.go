package claude

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQAR1_Case3_ClaudeResolveBinaryMinimalPath(t *testing.T) {
	tmpHome := t.TempDir()
	localBinDir := filepath.Join(tmpHome, ".local", "bin")
	if err := os.MkdirAll(localBinDir, 0o755); err != nil {
		t.Fatalf("mkdir .local/bin: %v", err)
	}
	claudeBin := filepath.Join(localBinDir, "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\necho 2.1.334\n"), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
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
	if got != claudeBin {
		t.Fatalf("expected auto-resolved %q under minimal PATH, got %q", claudeBin, got)
	}
}
