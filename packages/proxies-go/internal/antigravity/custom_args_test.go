package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestBuildACPArgs_AppendsCustomArgs(t *testing.T) {
	managed := []string{"acp", "--include-default-customizations=false"}
	custom := []string{"--sandbox", "--add-dir", "/tmp/extra workspace"}
	got := BuildACPArgs(managed, custom)
	want := []string{"acp", "--include-default-customizations=false", "--sandbox", "--add-dir", "/tmp/extra workspace"}
	if !slices.Equal(got, want) {
		t.Fatalf("BuildACPArgs=%v want=%v", got, want)
	}
	// Mutating returned slice must not mutate inputs.
	got[0] = "mutated"
	if managed[0] != "acp" {
		t.Fatalf("BuildACPArgs aliased managed slice")
	}
}

func TestParseCustomArgsEnv(t *testing.T) {
	got := ParseCustomArgsEnv(func(k string) string {
		if k == "GIAN_AGENT_CUSTOM_ARGS" {
			return `["--sandbox","--add-dir","/tmp/my repo; $(echo nope)"]`
		}
		return ""
	})
	want := []string{"--sandbox", "--add-dir", "/tmp/my repo; $(echo nope)"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseCustomArgsEnv=%v want=%v", got, want)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"invalid_json", "not-json"},
		{"empty_array", `[]`},
		{"whitespace_only_arg", `["--sandbox","   "]`},
		{"nul_byte_arg", `["--sandbox","bad\u0000arg"]`},
		{"oversized_arg", func() string {
			b, _ := json.Marshal([]string{strings.Repeat("a", maxCustomArgBytes+1)})
			return string(b)
		}()},
		{"too_many_args", func() string {
			many := make([]string, maxCustomArgs+1)
			for i := range many {
				many[i] = "--x"
			}
			b, _ := json.Marshal(many)
			return string(b)
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if out := ParseCustomArgsEnv(func(string) string { return tc.raw }); len(out) != 0 {
				t.Fatalf("ParseCustomArgsEnv(%s) = %v, want nil", tc.name, out)
			}
		})
	}
}

func TestProxy_CustomArgsReachChildArgvWithoutShell(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	launchRecord := filepath.Join(t.TempDir(), "launch.jsonl")

	// Include spaces, semicolons, command substitution, and env syntax to prove
	// argv is passed directly without shell interpretation.
	customArgs := []string{
		"--sandbox",
		"--add-dir", "/tmp/workspace with spaces; $(echo pwned)",
		"--agent", "worker-$HOME",
	}
	encodedCustom, err := json.Marshal(customArgs)
	if err != nil {
		t.Fatalf("marshal custom args: %v", err)
	}

	envCheckFile := filepath.Join(t.TempDir(), "child-env.txt")
	// Wrap fakeBin with a tiny POSIX sh launcher that preserves exact "$@" argv
	// and records whether GIAN_AGENT_CUSTOM_ARGS leaked into the child process env.
	probeBin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\n" +
		"if [ -n \"${GIAN_AGENT_CUSTOM_ARGS+x}\" ]; then printf 'LEAKED' > " + envCheckFile + "; else printf 'CLEAN' > " + envCheckFile + "; fi\n" +
		"exec \"" + fakeBin + "\" \"$@\"\n"
	if err := os.WriteFile(probeBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write probe agy wrapper: %v", err)
	}

	tc, exitCh := newTestHarnessWithOpts(t, probeBin, harnessOpts{
		maxNative: 32,
		extraEnv: map[string]string{
			"GIAN_AGENT_CUSTOM_ARGS": string(encodedCustom),
			"FAKE_AGY_RECORD_LAUNCH": launchRecord,
		},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.4"},
	})
	tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-custom-args",
		"workspace": map[string]any{"cwd": t.TempDir()},
	})
	tc.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	select {
	case <-exitCh:
	case <-time.After(10 * time.Second):
		t.Fatal("proxy did not exit after shutdown")
	}

	raw, err := os.ReadFile(launchRecord)
	if err != nil {
		t.Fatalf("read launch record: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("expected at least one recorded launch, got %q", string(raw))
	}
	var rec struct {
		Args []string `json:"args"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("decode launch record: %v", err)
	}
	wantArgs := append([]string{"acp"}, customArgs...)
	if !slices.Equal(rec.Args, wantArgs) {
		t.Fatalf("launched argv = %q, want %q", rec.Args, wantArgs)
	}

	envCheck, err := os.ReadFile(envCheckFile)
	if err != nil {
		t.Fatalf("read env check: %v", err)
	}
	if string(envCheck) != "CLEAN" {
		t.Fatalf("expected GIAN_AGENT_CUSTOM_ARGS stripped from child agy env, got %q", string(envCheck))
	}
}

func TestACPClient_SubscriptionOnlyRejectsExtraArgs(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	homeDir := t.TempDir()
	client := NewACPClient(ACPClientOptions{
		BinaryPath:    fakeBin,
		CWD:           t.TempDir(),
		Qualification: makeQualificationForBinary(t, fakeBin, false, true),
		Env: []string{
			"HOME=" + homeDir,
			"GIAN_AGY_SUBSCRIPTION_ONLY=1",
		},
		ExtraArgs: []string{"--sandbox"},
	})
	_, err := client.EnsureStarted(context.Background())
	if err == nil || !strings.Contains(err.Error(), "subscription-only") {
		t.Fatalf("expected subscription-only error for ExtraArgs, got %v", err)
	}
}
