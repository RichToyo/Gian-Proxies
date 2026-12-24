package claude

import (
	"slices"
	"testing"
)

func TestBuildStreamArgs_AppendsCustomArgs(t *testing.T) {
	args := BuildStreamArgs(StreamArgsSpec{
		ClaudeSessionID: "sess-1",
		Model:           "opus",
		PermissionMode:  "default",
		Effort:          "high",
		MCPConfigPath:   "/tmp/mcp.json",
		CustomArgs:      []string{"--append-system-prompt", "Answer briefly.", "--max-turns", "40"},
	})
	tail := args[len(args)-4:]
	wantTail := []string{"--append-system-prompt", "Answer briefly.", "--max-turns", "40"}
	if !slices.Equal(tail, wantTail) {
		t.Fatalf("expected custom args appended at tail %v, got %v (full=%v)", wantTail, tail, args)
	}
}

func TestParseCustomArgsEnv(t *testing.T) {
	got := ParseCustomArgsEnv(func(k string) string {
		if k == "GIAN_AGENT_CUSTOM_ARGS" {
			return `["--max-turns","40","--debug"]`
		}
		return ""
	})
	want := []string{"--max-turns", "40", "--debug"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseCustomArgsEnv=%v want=%v", got, want)
	}
	if empty := ParseCustomArgsEnv(func(string) string { return "not-json" }); len(empty) != 0 {
		t.Fatalf("expected nil on invalid json, got %v", empty)
	}
}
