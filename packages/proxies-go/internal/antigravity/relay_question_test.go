package antigravity

import (
	"context"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// The questions as the real agy asks them: 1.6.4 about a tool of Gian (recorded), and the
// older form that names the tool itself.
func TestGianToolsAskOnlyWhereTheUserDecides(t *testing.T) {
	relayPolicy := func(context.Context, string, string, any) bool { return false }
	const tool, server = "mcp_gian_gian_call", "gian_c992596356bf328c"
	question := func(server, tool string) map[string]any {
		return map[string]any{"name": agyCallMCPTool, "title": "MCP Tool " + tool, "kind": "execute", "status": "running",
			"rawInput": map[string]any{"ServerName": server, "ToolName": tool, "Arguments": map[string]any{"tool": "session.list"}}}
	}
	older := map[string]any{"name": tool, "title": "Run " + tool, "kind": "other"}
	with := func(call map[string]any, key string, value any) map[string]any {
		out := map[string]any{}
		for k, v := range call {
			out[k] = v
		}
		out[key] = value
		return out
	}
	for _, tc := range []struct {
		name     string
		call     map[string]any
		sideChat bool
		policy   RelayToolPolicy
		profile  proxysdk.ToolProfile
		shown    bool
		allowed  bool
	}{
		{name: "one of Gian's tools", call: question(server, tool), policy: relayPolicy, allowed: true},
		{name: "one of Gian's tools, older agy", call: older, allowed: true},
		{name: "a quick first reply", call: question(server, tool), policy: relayPolicy, profile: proxysdk.HostOnly, allowed: true},
		// An outside server may call its tool anything; only the server's name counts.
		{name: "an outside tool with the name of Gian's", call: question("notes", tool), policy: relayPolicy, shown: true},
		{name: "an outside tool", call: question("notes", "read_board"), policy: relayPolicy, shown: true},
		{name: "a tool that Gian doesn't list", call: question(server, "mcp_gian_other"), policy: relayPolicy, shown: true},
		{name: "no server named", call: question("", tool), policy: relayPolicy, shown: true},
		{name: "another title than the input", call: with(question(server, tool), "title", "MCP Tool other"), policy: relayPolicy, shown: true},
		{name: "another kind", call: with(question(server, tool), "kind", "edit"), policy: relayPolicy, shown: true},
		{name: "a command", call: map[string]any{"name": "run_command", "title": "touch asked.txt", "kind": "execute", "rawInput": map[string]any{"CommandLine": "touch asked.txt"}}, policy: relayPolicy, shown: true},
		// A Side Chat's relay asks about each Gian tool itself, so a second card for the same
		// call would only confuse. A relay that can't ask leaves it to agy's question.
		{name: "side chat", call: question(server, tool), sideChat: true, policy: relayPolicy, allowed: true},
		{name: "side chat, older agy", call: older, sideChat: true, shown: true},
		{name: "side chat, a command", call: map[string]any{"name": "run_command", "title": "ls", "kind": "execute"}, sideChat: true, policy: relayPolicy, shown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := &agyActiveTurn{turnID: "t1", perms: map[string]*agyPendingPerm{}, done: make(chan struct{}), terminatingCh: make(chan struct{})}
			s := &agySession{id: "s1", isSidechat: tc.sideChat, toolProfile: tc.profile, gianTools: true, activeTurn: at,
				relay: &StdioMCPRelay{policy: tc.policy, serverName: "gian", cacheName: server, listedTools: map[string]bool{tool: true}}}
			shown := false
			p := &Proxy{byNative: map[nativeLaneKey]*agySession{{nativeID: "n1"}: s}}
			p.notifier = proxysdk.NewNotifier(func(method string, _ any) {
				if method == proxysdk.NotifyInteractionRequested {
					shown = true
					close(at.done)
				}
			}, nil)
			call := with(tc.call, "_meta", map[string]any{agyToolNameMetaKey: tc.call["name"]})
			got := p.onPermissionRequest("", ACPPermissionRequest{SessionID: "n1", ToolCall: call,
				Options: []ACPPermissionOption{{Kind: "allow_once", OptionID: "allow"}, {Kind: "reject_once", OptionID: "deny"}}})
			if allowed := got.Outcome["optionId"] == "allow"; shown != tc.shown || allowed != tc.allowed {
				t.Fatalf("shown = %v, want %v; allowed = %v, want %v", shown, tc.shown, allowed, tc.allowed)
			}
		})
	}
}
