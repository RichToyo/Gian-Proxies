package proxysdk_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/claude"
	"github.com/RichToyo/gian-proxies-go/internal/codex"
	"github.com/RichToyo/gian-proxies-go/internal/dsh"
	"github.com/RichToyo/gian-proxies-go/internal/grok"
	"github.com/RichToyo/gian-proxies-go/internal/kimi"
	"github.com/RichToyo/gian-proxies-go/internal/zcode"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestVersionProbeCredentials(t *testing.T) {
	const script = `#!/bin/sh
[ "$1" = "--version" ] || exit 2
echo "$GIAN_HOST_BINDING_KEY $OPENAI_API_KEY $ANTHROPIC_AUTH_TOKEN $GH_TOKEN" >&2
exit 1
`
	bin := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{proxysdk.HostBindingKeyEnv, "OPENAI_API_KEY", "ANTHROPIC_AUTH_TOKEN", "GH_TOKEN"} {
		t.Setenv(key, "probe-test-secret")
	}
	for name, probe := range map[string]func(context.Context, string, func(string) string) (proxysdk.RuntimeProbeResult, error){
		"claude": claude.Probe, "codex": codex.Probe, "dsh": dsh.Probe, "grok": grok.Probe, "kimi": kimi.Probe, "zcode": zcode.Probe,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := probe(t.Context(), bin, os.Getenv)
			var failed *proxysdk.BoundedCommandError
			if !errors.As(err, &failed) || failed.ExitCode != 1 {
				t.Fatalf("unexpected probe failure: %v", err)
			}
			if strings.Contains(failed.Stderr, "probe-test-secret") {
				t.Fatal("probe echoed inherited credentials into error stderr")
			}
		})
	}
}
