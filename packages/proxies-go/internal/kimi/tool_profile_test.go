package kimi

import (
	"os"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
)

func TestToolProfile(t *testing.T) {
	profiletest.Setup(t)
	p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), BinaryPath: makeFakeKimiWrapper(t), Env: append(os.Environ(), "HOME="+t.TempDir(), "KIMI_CODE_HOME="+t.TempDir()), Emit: func(string, any) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	call := profiletest.Direct(func(m string, v any) (any, error) { return dispatchKimi(t, p, m, v, nil) })
	s := profiletest.Create(t, call, "best_effort", func(_ map[string]any) any { return profiletest.Read(t, "new") })
	if len(profiletest.Read(t, "new")["mcpServers"].([]any)) != 1 {
		t.Fatal("missing Host MCP")
	}

	profiletest.Turn(t, call, s, "profile-test", map[string]any{"approval_mode": "yolo"})
	for id, want := range map[string]string{"gian": "selected", "other": "cancelled", "execute": "cancelled"} {
		outcome := profiletest.Object(profiletest.Read(t, "profile-"+id)["outcome"])
		if outcome["outcome"] != want {
			t.Fatal(id, outcome)
		}
	}
	if profiletest.Read(t, "mode")["modeId"] != "default" {
		t.Fatal("not manual")
	}
}
