package zcode

import (
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
)

func TestToolProfile(t *testing.T) {
	profiletest.Setup(t)
	h := startZcodeServer(t, "profile", 0, 0)
	s := profiletest.Create(t, h.call, "best_effort", func(_ map[string]any) any { return profiletest.Read(t, "create")["payload"] })
	payload := profiletest.Object(profiletest.Read(t, "create")["payload"])
	if len(payload["mcpServers"].([]any)) != 1 {
		t.Fatal(payload)
	}
	profiletest.Turn(t, h.call, s, "profile-test", map[string]any{"approval_mode": "yolo"})
	if profiletest.Read(t, "mode")["mode"] != "plan" {
		t.Fatal("missing plan restriction")
	}
	h.readNotifUntil(func(n map[string]any) bool { return n["method"] == "turn.completed" }, 5*time.Second)
	for tool, want := range map[string]string{"Bash": "deny", "mcp__other__lookup": "deny", "mcp__gian__lookup": "allow"} {
		response := profiletest.Read(t, tool)
		if profiletest.Object(response["result"])["decision"] != want {
			t.Fatal(tool, response)
		}
	}
}
