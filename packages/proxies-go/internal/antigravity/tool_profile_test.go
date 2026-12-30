package antigravity

import (
	"slices"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestToolProfile(t *testing.T) {
	dir := profiletest.Setup(t)
	bin := makeFakeAgyScript(t)
	tc, exit := newTestHarnessWithOpts(t, bin, harnessOpts{maxNative: 32, qual: makeQualificationForBinary(t, bin, true, false), extraEnv: map[string]string{profiletest.RecordEnv: dir}})
	defer func() { tc.inW.Close(); <-exit }()
	call := func(m string, params any) (map[string]any, map[string]any) {
		if m == "session.create" {
			tr := params.(map[string]any)["hostServices"].([]map[string]any)[0]["transport"].(map[string]any)
			tr["url"] = "http://127.0.0.1:8888/internal/mcp"
			tr["headers"] = map[string]string{"Authorization": testValidMCPBearer}
		}
		r := tc.callRaw(proxysdk.NewUUID(), m, params)
		result, _ := r["result"].(map[string]any)
		err, _ := r["error"].(map[string]any)
		return result, err
	}
	snap := profiletest.Create(t, call, "best_effort", func(_ map[string]any) any {
		r := profiletest.Read(t, "new")
		if !slices.Contains(r["args"].([]any), any(agyNeverAskArg)) {
			t.Fatal("legacy bot launch changed")
		}
		srv := r["params"].(map[string]any)["mcpServers"].([]any)[0].(map[string]any)
		delete(srv, "env")
		delete(srv, "name")
		return r
	})
	record := profiletest.Read(t, "new")
	args := record["args"].([]any)
	params := profiletest.Object(record["params"])
	if slices.Contains(args, any(agyNeverAskArg)) || !slices.Contains(args, any("--cli_dir_name")) || params["disableBuiltInTools"] != true || len(params["mcpServers"].([]any)) != 1 {
		t.Fatal(record)
	}
	profiletest.Turn(t, call, snap, "profile-test", map[string]any{})
	if outcome := profiletest.Object(profiletest.Read(t, "edit")["outcome"]); outcome["outcome"] != "cancelled" {
		t.Fatal(outcome)
	}
	s := &agySession{toolProfile: proxysdk.HostOnly, gianTools: true, activeTurn: &agyActiveTurn{}, relay: &StdioMCPRelay{listedTools: map[string]bool{"lookup": true}}}
	p := &Proxy{byNative: map[nativeLaneKey]*agySession{{nativeID: "sid"}: s}}
	for name, want := range map[string]string{"lookup": "selected", "shell": "cancelled", "write_file": "cancelled"} {
		req := ACPPermissionRequest{SessionID: "sid", ToolCall: map[string]any{"title": "Run " + name, "kind": "other", "_meta": map[string]any{agyToolNameMetaKey: name}}, Options: []ACPPermissionOption{{Kind: "allow_once", OptionID: "once"}}}
		if got := p.onPermissionRequest("", req); got.Outcome["outcome"] != want {
			t.Fatal(got)
		}
	}
}
