package codex

import (
	"slices"
	"testing"
)

func TestBuildAppServerArgs_PrependsCustomArgs(t *testing.T) {
	got := BuildAppServerArgs([]string{"--config", "profile=work"})
	want := []string{"--config", "profile=work", "-c", "check_for_update_on_startup=false", "app-server", "--listen", "stdio://"}
	if !slices.Equal(got, want) {
		t.Fatalf("BuildAppServerArgs=%v want=%v", got, want)
	}
}

func TestParseCustomArgsEnv(t *testing.T) {
	got := ParseCustomArgsEnv(func(k string) string {
		if k == "GIAN_AGENT_CUSTOM_ARGS" {
			return `["--config","profile=work","--search"]`
		}
		return ""
	})
	want := []string{"--config", "profile=work", "--search"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseCustomArgsEnv=%v want=%v", got, want)
	}
	if empty := ParseCustomArgsEnv(func(string) string { return "" }); len(empty) != 0 {
		t.Fatalf("expected nil on empty env, got %v", empty)
	}
}
