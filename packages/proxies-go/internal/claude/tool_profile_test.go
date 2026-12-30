package claude

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestToolProfile(t *testing.T) {
	profiletest.Setup(t)
	done := make(chan bool, 4)
	p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), BinaryPath: makeFakeClaudeWrapper(t), CustomArgs: []string{"--dangerously-skip-permissions"}, Env: append(os.Environ(), "HOME="+t.TempDir()), Emit: func(method string, _ any) {
		if method == proxysdk.NotifyTurnCompleted {
			done <- true
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	call := profiletest.Direct(func(m string, v any) (any, error) { return dispatchSync(t, p, m, v) })
	s := profiletest.Create(t, call, "strict", func(s map[string]any) any {
		profiletest.Turn(t, call, s, "legacy-"+s["id"].(string), map[string]any{"permission_mode": "default"})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("legacy turn timeout")
		}
		args := profiletest.Read(t, "launch")["args"].([]any)
		for _, flag := range []string{"--session-id", "--mcp-config"} {
			args[slices.Index(args, any(flag))+1] = "<dynamic>"
		}
		if !slices.Contains(args, any("--dangerously-skip-permissions")) || slices.Contains(args, any("--tools")) {
			t.Fatal(args)
		}
		return args
	})
	for _, prompt := range []string{"ask-tool", "ask-tool-host"} {
		profiletest.Turn(t, call, s, prompt, map[string]any{"permission_mode": "bypassPermissions"})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("permission was not resolved")
		}
	}
	args := profiletest.Read(t, "launch")["args"].([]any)
	for flag, want := range map[string]string{"--permission-mode": "default", "--settings": `{"disableAllHooks":true}`, "--tools": "", "--setting-sources": ""} {
		i := slices.Index(args, any(flag))
		if i < 0 || args[i+1] != want {
			t.Fatal(args)
		}
	}
	if !slices.Contains(args, any("--strict-mcp-config")) || !slices.Contains(args, any("--no-session-persistence")) || slices.Contains(args, any("--dangerously-skip-permissions")) {
		t.Fatal(args)
	}
	if profiletest.Read(t, "Bash")["behavior"] != "deny" || profiletest.Read(t, "mcp__gian__lookup")["behavior"] != "allow" {
		t.Fatal("unexpected decision")
	}
	r, e := call("session.get", map[string]any{"sessionId": s["id"]})
	if e != nil || profiletest.Object(r["session"])["reportedTools"].([]any)[0] != "mcp__gian__lookup" {
		t.Fatal(r, e)
	}
}
