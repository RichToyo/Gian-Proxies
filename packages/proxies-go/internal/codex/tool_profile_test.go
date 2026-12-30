package codex

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
)

func TestToolProfile(t *testing.T) {
	dir := profiletest.Setup(t)
	h := startCodexHarness(t, map[string]string{"FAKE_CODEX_RECORD_START": filepath.Join(dir, "start.json"), profiletest.RecordEnv: dir})
	call := func(method string, p any) (map[string]any, map[string]any) {
		r := h.callRaw(method, p)
		res, _ := r["result"].(map[string]any)
		err, _ := r["error"].(map[string]any)
		return res, err
	}
	s := profiletest.Create(t, call, "best_effort", func(_ map[string]any) any {
		start := profiletest.Read(t, "start")
		if start["sandbox"] != nil || start["ephemeral"] != nil {
			t.Fatal(start)
		}
		return start
	})
	start := profiletest.Read(t, "start")
	cfg := profiletest.Object(start["config"])
	servers := profiletest.Object(cfg["mcp_servers"])
	if start["sandbox"] != "read-only" || start["approvalPolicy"] != "never" || start["ephemeral"] != true || len(cfg["notify"].([]any)) != 0 || profiletest.Object(cfg["features"])["shell_tool"] != false || profiletest.Object(servers["gian"])["url"] != "http://127.0.0.1:8888/mcp" || profiletest.Object(servers["inherited_mcp"])["enabled"] != false {
		t.Fatal(start)
	}
	profiletest.Turn(t, call, s, "profile-test", map[string]any{})
	turn := profiletest.Read(t, "turn")
	if turn["approvalPolicy"] != "never" || profiletest.Object(turn["sandboxPolicy"])["type"] != "readOnly" {
		t.Fatal(turn)
	}
	for i, want := range []string{"cancel", "cancel", "", "denied", "denied"} {
		result := profiletest.Read(t, fmt.Sprintf("profile-%d", i))
		if want == "" {
			if len(result["permissions"].(map[string]any)) != 0 {
				t.Fatal(result)
			}
		} else if result["decision"] != want {
			t.Fatal(result)
		}
	}
}
