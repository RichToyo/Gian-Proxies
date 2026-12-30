package dsh

import (
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func fakeProfileTitle(turn int) string {
	if turn == 1 {
		return "Approve mcp__gian__lookup"
	}
	return "Approve bash"
}

func TestToolProfile(t *testing.T) {
	profiletest.Setup(t)
	h := startProxyServer(t, "approval", "", t.TempDir())
	s := profiletest.Create(t, h.call, "best_effort", func(_ map[string]any) any {
		create := profiletest.Read(t, "create")
		if _, exists := create["toolProfile"]; exists {
			t.Fatal("legacy bridge profile leaked")
		}
		delete(create, "sessionId")
		return create
	})
	create := profiletest.Read(t, "create")
	if create["toolProfile"] != "host_only" || len(create["hostServices"].([]any)) != 1 {
		t.Fatal(create)
	}
	for _, want := range []string{"reject", "allow-once"} {
		profiletest.Turn(t, h.call, s, want, map[string]any{"provider": "deepseek-official", "model": "deepseek-flash", "permission_preset": "full-access", "effort": "off"})
		h.readNotifUntil(func(n map[string]any) bool {
			return n["method"] == proxysdk.NotifyTurnCompleted && profiletest.Object(n["params"])["turnId"] == want
		}, 5*time.Second)
		cfg := profiletest.Object(profiletest.Read(t, "turn")["config"])
		if cfg["permission_preset"] != "read-only" || cfg["effort"] != "off" {
			t.Fatal(cfg)
		}
		if got := profiletest.Read(t, "answer"); got["actionId"] != want {
			t.Fatal(got)
		}
	}
}
