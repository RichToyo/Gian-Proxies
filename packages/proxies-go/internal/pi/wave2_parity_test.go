package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave2_PiUsageAndDiffsAndRedaction(t *testing.T) {
	t.Setenv("PI_FAKE_CONTEXT_WINDOW", "1")
	t.Setenv("PI_FAKE_STATS", "1")
	f := setup(t)

	f.call("turn.start", f.turn("usage_and_diffs"))

	var (
		turnUsages    []sdk.UsageUpdatedData
		sessionUsages []sdk.UsageUpdatedData
		diffs         []sdk.DiffUpdatedData
		completed     bool
	)
	deadline := time.After(5 * time.Second)
	for !(completed && len(sessionUsages) > 0) {
		select {
		case ev := <-f.events:
			switch ev.method {
			case sdk.NotifyUsageUpdated:
				u := ev.data.Data.(sdk.UsageUpdatedData)
				if ev.data.TurnID != "" {
					turnUsages = append(turnUsages, u)
				} else {
					sessionUsages = append(sessionUsages, u)
				}
			case sdk.NotifyDiffUpdated:
				diffs = append(diffs, ev.data.Data.(sdk.DiffUpdatedData))
			case sdk.NotifyTurnCompleted:
				completed = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for events: completed=%v turnUsages=%d sessionUsages=%d diffs=%d", completed, len(turnUsages), len(sessionUsages), len(diffs))
		}
	}

	// Verify incremental message_update deltas do NOT double-count and carry cacheWrite + contextWindow.
	if len(turnUsages) != 2 {
		t.Fatalf("expected 2 incremental turn usage updates (no duplicate on identical message_end), got %d: %+v", len(turnUsages), turnUsages)
	}
	var sumIn, sumOut, sumCacheRead, sumCacheWrite, sumTotal int64
	for _, u := range turnUsages {
		if u.Conversation == nil || u.Conversation.Mode != "delta" {
			t.Fatalf("expected delta conversation usage, got %+v", u)
		}
		sumIn += nonNegValue(u.Conversation.InputTokens)
		sumOut += nonNegValue(u.Conversation.OutputTokens)
		sumCacheRead += nonNegValue(u.Conversation.CachedInputTokens)
		sumCacheWrite += nonNegValue(u.Conversation.CacheWriteTokens)
		sumTotal += nonNegValue(u.Conversation.TotalTokens)
	}
	if sumIn != 160 || sumOut != 25 || sumCacheRead != 40 || sumCacheWrite != 20 || sumTotal != 185 {
		t.Fatalf("unexpected summed turn usage: in=%d out=%d cacheRead=%d cacheWrite=%d total=%d", sumIn, sumOut, sumCacheRead, sumCacheWrite, sumTotal)
	}
	if turnUsages[0].Context == nil || turnUsages[0].Context.Used != 160 || turnUsages[0].Context.Window == nil || *turnUsages[0].Context.Window != 200000 {
		t.Fatalf("unexpected turn context usage: %+v", turnUsages[0].Context)
	}

	// Verify post-turn get_session_stats emitted absolute session usage and contextUsage.
	su := sessionUsages[0]
	if su.Conversation == nil || su.Conversation.Mode != "absolute" || nonNegValue(su.Conversation.TotalTokens) != 870 || nonNegValue(su.Conversation.InputTokens) != 750 || nonNegValue(su.Conversation.CacheWriteTokens) != 50 {
		t.Fatalf("unexpected session stats conversation usage: %+v", su.Conversation)
	}
	if su.Context == nil || su.Context.Used != 750 || su.Context.Window == nil || *su.Context.Window != 200000 {
		t.Fatalf("unexpected session stats context usage: %+v", su.Context)
	}

	// Verify edit and write diffs emitted with redaction, and failed edit suppressed.
	if len(diffs) != 2 {
		t.Fatalf("expected 2 diff.updated events (failed edit suppressed), got %d: %+v", len(diffs), diffs)
	}
	rawDiffs, _ := sdk.MarshalCompactJSON(diffs)
	blob := string(rawDiffs)
	if strings.Contains(blob, "pi_diff_secret_12345678") || strings.Contains(blob, "sk-pisecret1234567890abcdef") {
		t.Fatalf("secret leaked in Pi diff.updated: %s", blob)
	}
	if !strings.Contains(blob, sdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in Pi diff.updated: %s", blob)
	}
	if diffs[0].DiffID != "tc-edit" || len(diffs[0].Files) != 1 || diffs[0].Files[0].Path != "config.go" || diffs[0].Files[0].Status != "modified" {
		t.Fatalf("unexpected edit diff: %+v", diffs[0])
	}
	if diffs[1].DiffID != "tc-write" || len(diffs[1].Files) != 1 || diffs[1].Files[0].Path != "env.txt" || diffs[1].Files[0].Status != "added" || !strings.Contains(diffs[1].Diff, "--- /dev/null") {
		t.Fatalf("unexpected write diff: %+v", diffs[1])
	}
}

func TestWave2_PiSessionStatsNullContextAfterCompaction(t *testing.T) {
	stats := piSessionStats{
		SessionID: "s1",
		Tokens: &struct {
			Input      *int64 `json:"input"`
			Output     *int64 `json:"output"`
			CacheRead  *int64 `json:"cacheRead"`
			CacheWrite *int64 `json:"cacheWrite"`
			Total      *int64 `json:"total"`
		}{
			Input:  sdk.Int64Ptr(100),
			Output: sdk.Int64Ptr(20),
			Total:  sdk.Int64Ptr(120),
		},
		ContextUsage: &struct {
			Tokens        *int64 `json:"tokens"`
			ContextWindow *int64 `json:"contextWindow"`
		}{
			Tokens:        nil,
			ContextWindow: sdk.Int64Ptr(200000),
		},
	}
	data, ok := buildPiSessionStatsUsage(stats)
	if !ok || !data.HasContext || data.Context != nil {
		t.Fatalf("expected explicit context=null when contextUsage.tokens is null, got %+v ok=%v", data, ok)
	}
	raw, err := json.Marshal(data)
	if err != nil || !strings.Contains(string(raw), `"context":null`) {
		t.Fatalf("expected serialized context:null, got %s err=%v", string(raw), err)
	}
}

func TestWave2_PiSessionRename(t *testing.T) {
	renameDump := filepath.Join(t.TempDir(), "renamed.txt")
	t.Setenv("PI_FAKE_RENAME_DUMP", renameDump)
	f := setup(t)

	res := f.call(sdk.MethodSessionRename, sdk.SessionRenameParams{
		SessionID: "s",
		StreamID:  f.info.StreamID,
		Name:      "  Wave 2 Session\nName  ",
	}).(sdk.OKResult)
	if !res.OK {
		t.Fatalf("expected ok=true, got %+v", res)
	}
	got, err := os.ReadFile(renameDump)
	if err != nil {
		t.Fatalf("read rename dump: %v", err)
	}
	if string(got) != "Wave 2 Session Name" {
		t.Fatalf("expected sanitized rename %q, got %q", "Wave 2 Session Name", string(got))
	}

	// Reject empty/whitespace name.
	if _, err := f.request(sdk.MethodSessionRename, sdk.SessionRenameParams{
		SessionID: "s",
		StreamID:  f.info.StreamID,
		Name:      "   \t\n  ",
	}); err == nil {
		t.Fatal("expected empty name to fail")
	}

	// Reject stale stream.
	if _, err := f.request(sdk.MethodSessionRename, sdk.SessionRenameParams{
		SessionID: "s",
		StreamID:  "wrong-stream",
		Name:      "Valid Name",
	}); err == nil {
		t.Fatal("expected stale stream rename to fail")
	}
}

func TestWave2_PiHostServicesMCPLaunchHygieneAndCleanup(t *testing.T) {
	const bearerSecret = "Bearer pi_mcp_super_secret_987654321"

	// 1. Validation rejects bad names, collisions (- vs _), invalid protocol/transport/URL.
	badCases := [][]sdk.HostServiceDescriptor{
		{{ID: "bad name!", Protocol: "mcp", Transport: sdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"}}},
		{
			{ID: "my-srv", Protocol: "mcp", Transport: sdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"}},
			{ID: "my_srv", Protocol: "mcp", Transport: sdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9998/mcp"}},
		},
		{{ID: "gian", Protocol: "mcp", Transport: sdk.HostServiceTransport{Type: "sse", URL: "http://127.0.0.1:9999/sse"}}},
		{{ID: "gian", Protocol: "http", Transport: sdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"}}},
		{{ID: "gian", Protocol: "mcp", Transport: sdk.HostServiceTransport{Type: "streamable-http", URL: "file:///etc/passwd"}}},
	}
	for i, tc := range badCases {
		if err := validatePiHostServices(tc); err == nil {
			t.Fatalf("case %d: expected invalid hostServices to be rejected", i)
		}
	}

	// 2. Launch arg construction: standard empty, standard with MCP, host_only empty, host_only with MCP.
	if got := buildPiLaunchArgs("", nil, ""); !slices.Equal(got, []string{"--mode", "rpc"}) {
		t.Fatalf("standard empty launch args mismatch: %v", got)
	}
	svc := []sdk.HostServiceDescriptor{{
		ID:       "gian-host",
		Protocol: "mcp",
		Transport: sdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     "http://127.0.0.1:8990/internal/mcp",
			Headers: map[string]string{"Authorization": bearerSecret},
		},
	}}
	if got := buildPiLaunchArgs("", svc, "/tmp/ext.js"); !slices.Equal(got, []string{"--mode", "rpc", "-e", "/tmp/ext.js"}) {
		t.Fatalf("standard MCP launch args mismatch: %v", got)
	}
	hoEmpty := buildPiLaunchArgs(sdk.HostOnly, nil, "")
	if !slices.Contains(hoEmpty, "--no-tools") || !slices.Contains(hoEmpty, "--no-mcp") || !slices.Contains(hoEmpty, "--no-extensions") {
		t.Fatalf("host_only empty args must disable tools and MCP: %v", hoEmpty)
	}
	hoMCP := buildPiLaunchArgs(sdk.HostOnly, svc, "/tmp/ext.js")
	if !slices.Contains(hoMCP, "--no-builtin-tools") || !slices.Contains(hoMCP, "--no-extensions") ||
		!slices.Contains(hoMCP, "builtin:mcp") || !slices.Contains(hoMCP, "/tmp/ext.js") ||
		!slices.Contains(hoMCP, "mcp__gian_host__*") {
		t.Fatalf("host_only MCP args mismatch: %v", hoMCP)
	}

	// 3. End-to-end session.create with HostServices: verify 0700/0600 permissions, no secret on argv, and automatic cleanup on close.
	argsDump := filepath.Join(t.TempDir(), "pi-args.json")
	t.Setenv("PI_FAKE_ARGS_DUMP", argsDump)
	f := setup(t)

	sessRes := f.call(sdk.MethodSessionCreate, sdk.SessionCreateParams{
		SessionID:    "s-mcp",
		Workspace:    sdk.WorkspaceDescriptor{CWD: f.cwd},
		HostServices: svc,
	}).(sdk.SessionResult).Session

	rawArgs, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatalf("read args dump: %v", err)
	}
	if strings.Contains(string(rawArgs), bearerSecret) || strings.Contains(string(rawArgs), "pi_mcp_super_secret") {
		t.Fatalf("bearer secret leaked into Pi CLI argv: %s", string(rawArgs))
	}
	var argv []string
	if err := json.Unmarshal(rawArgs, &argv); err != nil {
		t.Fatalf("parse argv: %v", err)
	}
	extIdx := slices.Index(argv, "-e")
	if extIdx < 0 || extIdx+1 >= len(argv) {
		t.Fatalf("expected -e <extPath> in Pi argv, got %v", argv)
	}
	extPath := argv[extIdx+1]
	extDir := filepath.Dir(extPath)

	dirInfo, err := os.Stat(extDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 temp MCP dir, got err=%v mode=%v", err, dirInfo)
	}
	fileInfo, err := os.Stat(extPath)
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 temp MCP extension file, got err=%v mode=%v", err, fileInfo)
	}
	extContent, err := os.ReadFile(extPath)
	if err != nil {
		t.Fatalf("read temp extension: %v", err)
	}
	if !strings.Contains(string(extContent), `pi.registerMcpServer("gian-host"`) || !strings.Contains(string(extContent), `"exposure":"direct"`) {
		t.Fatalf("unexpected extension script: %s", string(extContent))
	}

	// Close session and verify automatic temp dir cleanup.
	f.call(sdk.MethodSessionClose, sdk.SessionCloseParams{SessionID: sessRes.ID, StreamID: sessRes.StreamID})
	if _, err := os.Stat(extDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp MCP dir %s to be cleaned up on session.close, stat err=%v", extDir, err)
	}

	// 4. Verify host_only session creation honors isolation flags cleanly and cleans up too.
	hoRes := f.call(sdk.MethodSessionCreate, sdk.SessionCreateParams{
		SessionID:    "s-ho-mcp",
		ToolProfile:  sdk.HostOnly,
		Workspace:    sdk.WorkspaceDescriptor{CWD: f.cwd},
		HostServices: svc,
	}).(sdk.SessionResult).Session
	rawHOArgs, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatalf("read ho args dump: %v", err)
	}
	var hoArgv []string
	if err := json.Unmarshal(rawHOArgs, &hoArgv); err != nil {
		t.Fatalf("parse ho argv: %v", err)
	}
	if !slices.Contains(hoArgv, "--no-builtin-tools") || !slices.Contains(hoArgv, "builtin:mcp") {
		t.Fatalf("expected host_only isolation flags in argv: %v", hoArgv)
	}
	var hoExtDir string
	for i := 0; i < len(hoArgv)-1; i++ {
		if hoArgv[i] == "-e" && hoArgv[i+1] != "builtin:mcp" {
			hoExtDir = filepath.Dir(hoArgv[i+1])
		}
	}
	f.call(sdk.MethodSessionClose, sdk.SessionCloseParams{SessionID: hoRes.ID, StreamID: hoRes.StreamID})
	if hoExtDir == "" {
		t.Fatalf("missing host_only ext dir in argv: %v", hoArgv)
	}
	if _, err := os.Stat(hoExtDir); !os.IsNotExist(err) {
		t.Fatalf("expected host_only temp MCP dir %s to be removed on close", hoExtDir)
	}
}
