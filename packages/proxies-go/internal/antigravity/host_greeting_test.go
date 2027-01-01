package antigravity

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// What the Hosts of v0.8.6, v0.8.7 and later say; the Host's own test
// TestGreetingTellsSessionKinds keeps these words.
const (
	greetingSchedules = " When creating a recurring or one-shot automation via schedule.create, provide an explicit IANA timezone; the schedule is created immediately."
	greetingWorker    = "Gian Tool MCP Server. Use canonical Gian tools or gian_call to interact with Gian Host."
	greetingOrdinary  = greetingWorker + greetingSchedules
	greetingBot       = "Prefer the session's typed PA tools. Pass fields directly, without method or params." + greetingSchedules
)

// gianToolServer answers like the Host's tool server, with one tool. The first `down`
// requests fail.
func gianToolServer(t *testing.T, greeting string, down int32) (url string, asked *atomic.Int32) {
	t.Helper()
	asked = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) <= down || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer gian_mcp_v1.") {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		result := map[string]any{}
		switch req.Method {
		case "initialize":
			result["instructions"] = greeting
		case "tools/list":
			result["tools"] = []any{map[string]any{"name": "gian_send"}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/internal/mcp", asked
}

func gianToolService(url string) map[string]any {
	return map[string]any{"id": "gian", "protocol": "mcp", "transport": map[string]any{
		"type": "streamable-http", "url": url, "headers": map[string]any{"Authorization": testValidMCPBearer}}}
}

type recordedLaunch struct {
	Args []string `json:"args"`
}

// sessionLaunch returns the arguments of the agy that the newest session runs in and the
// settings.json it was given ("" for the user's own).
func sessionLaunch(t *testing.T, record, dataDir string) (args []string, settings map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	var launch recordedLaunch
	if err := json.Unmarshal(lines[len(lines)-1], &launch); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dataDir, "agy-lanes", "lane-*", "settings.json"))
	if len(files) > 1 {
		t.Fatalf("more than one lane: %v", files)
	}
	if len(files) == 1 {
		b, err := os.ReadFile(files[0])
		if err != nil || json.Unmarshal(b, &settings) != nil {
			t.Fatalf("lane settings: %v", err)
		}
	}
	return launch.Args, settings
}

func TestPermissionChoiceReachesAgyUnlessNobodyCouldAnswer(t *testing.T) {
	outside := map[string]any{"id": "notes", "protocol": "mcp", "transport": map[string]any{
		"type": "streamable-http", "url": "http://127.0.0.1:9/mcp"}}
	ask := map[string]any{"agy_terminal_sandbox": "on", "agy_tool_permission": "request-review", "agy_outside_files": "ask"}
	askSettings := map[string]any{"enableTerminalSandbox": true, "toolPermission": "request-review", "allowNonWorkspaceAccess": false}
	for _, tc := range []struct {
		name     string
		greeting string // "": the session has no Gian tools
		outside  bool
		config   map[string]any
		want     map[string]any
		neverAsk bool
	}{
		{name: "ordinary, ask", greeting: greetingOrdinary, config: ask, want: askSettings},
		{name: "ordinary, never ask", greeting: greetingOrdinary, config: map[string]any{"agy_tool_permission": "always-proceed"}, want: map[string]any{"toolPermission": "always-proceed"}},
		{name: "ordinary, sandboxed", greeting: greetingOrdinary, config: map[string]any{"agy_tool_permission": "proceed-in-sandbox", "agy_outside_files": "allow"}, want: map[string]any{"toolPermission": "proceed-in-sandbox", "allowNonWorkspaceAccess": true}},
		{name: "ordinary, the user's agy settings", greeting: greetingOrdinary, config: map[string]any{}},
		{name: "ordinary with an outside server", greeting: greetingOrdinary, outside: true, config: ask, want: askSettings},
		{name: "only an outside server", outside: true, config: ask, want: askSettings},
		{name: "bot", greeting: greetingBot, config: ask, neverAsk: true},
		{name: "bot with an outside server", greeting: greetingBot, outside: true, config: ask, neverAsk: true},
		{name: "a bot's Worker", greeting: greetingWorker, config: ask, neverAsk: true},
		{name: "a greeting of a later Gian", greeting: "Welcome to Gian. schedule.create", config: ask, neverAsk: true},
	} {
		for _, again := range []bool{false, true} {
			name := tc.name
			if again {
				name += ", continued after a restart"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				bin := makeFakeAgyScript(t)
				record := filepath.Join(t.TempDir(), "launch.jsonl")
				c, exit := newTestHarnessWithOpts(t, bin, harnessOpts{
					maxNative: 8, qual: makeQualificationForBinary(t, bin, true, false),
					extraEnv: map[string]string{"FAKE_AGY_RECORD_LAUNCH": record},
				})
				defer func() { _ = c.inW.Close(); <-exit }()
				c.call("1", proxysdk.MethodInitialize, map[string]any{
					"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
					"host":     map[string]any{"name": "gian-test", "version": "0.8.7"},
				})
				var services []map[string]any
				if tc.greeting != "" {
					url, _ := gianToolServer(t, tc.greeting, 0)
					services = append(services, gianToolService(url))
				}
				if tc.outside {
					services = append(services, outside)
				}
				params := map[string]any{"sessionId": "s1", "workspace": map[string]any{"cwd": t.TempDir()}, "config": tc.config, "hostServices": services}
				if again {
					params["nativeSession"] = map[string]any{"id": "11111111-2222-4333-8444-555555555555"}
				}
				c.call("2", proxysdk.MethodSessionCreate, params)
				args, settings := sessionLaunch(t, record, c.dataDir)
				if got := slices.Contains(args, agyNeverAskArg); got != tc.neverAsk {
					t.Errorf("%s = %v, want %v: %v", agyNeverAskArg, got, tc.neverAsk, args)
				}
				for key, want := range tc.want {
					if settings[key] != want {
						t.Errorf("agy's %s = %v, want %v", key, settings[key], want)
					}
				}
				if len(tc.want) == 0 && settings != nil {
					t.Errorf("agy got settings of its own: %v", settings)
				}
			})
		}
	}
}

func TestSessionWithoutGreetingDoesNotStart(t *testing.T) {
	bin := makeFakeAgyScript(t)
	rpcs := filepath.Join(t.TempDir(), "rpcs.jsonl")
	c, exit := newTestHarnessWithOpts(t, bin, harnessOpts{
		maxNative: 8, qual: makeQualificationForBinary(t, bin, true, false),
		extraEnv: map[string]string{"FAKE_AGY_RECORD_RPCS": rpcs},
	})
	defer func() { _ = c.inW.Close(); <-exit }()
	c.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.7"},
	})
	create := func(id string, url string) map[string]any {
		return map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{}, "hostServices": []map[string]any{gianToolService(url)}}
	}
	// One lost request is asked again.
	url, asked := gianToolServer(t, greetingOrdinary, 1)
	params := create("s1", url)
	first := c.call("2", proxysdk.MethodSessionCreate, params)["session"].(map[string]any)
	if asked.Load() != 2 {
		t.Fatalf("the greeting was asked %d times, want 2", asked.Load())
	}
	before, _ := os.ReadFile(rpcs)

	gone, _ := gianToolServer(t, greetingOrdinary, 1000)
	raw := c.callRaw("3", proxysdk.MethodSessionCreate, create("s2", gone))
	data, _ := raw["error"].(map[string]any)["data"].(map[string]any)
	if data["domainCode"] != string(proxysdk.DomainRuntimeUnavailable) || data["retryable"] != true {
		t.Fatalf("a start without a greeting gave %v", raw)
	}
	// A running session that the Host attaches again keeps running.
	params["nativeSession"] = first["nativeSession"]
	params["hostServices"] = []map[string]any{gianToolService(gone)}
	if code := c.callErrCode("4", proxysdk.MethodSessionCreate, params); code != proxysdk.DomainRuntimeUnavailable {
		t.Fatalf("attaching again without a greeting gave %q", code)
	}
	if after, _ := os.ReadFile(rpcs); !bytes.Equal(before, after) {
		t.Fatalf("agy was asked for something:\n%s", after[len(before):])
	}
	now := c.call("5", proxysdk.MethodSessionGet, map[string]any{"sessionId": "s1"})["session"].(map[string]any)
	if now["streamId"] != first["streamId"] || now["state"] != "idle" {
		t.Fatalf("the running session changed: %v", now)
	}
}
