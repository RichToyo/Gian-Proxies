package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestStage2B_AGY_P1_7_AvailableActionsOnSnapshotsAndUpdates(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	var (
		mu      sync.Mutex
		updates []proxysdk.SessionUpdatedData
		permCh  = make(chan string, 4)
		doneCh  = make(chan struct{}, 4)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        append(os.Environ(), "HOME="+synthHome),
		Getenv: func(k string) string {
			if k == "HOME" {
				return synthHome
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			if method == proxysdk.NotifySessionUpdated {
				var env struct {
					Data proxysdk.SessionUpdatedData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil {
					mu.Lock()
					updates = append(updates, env.Data)
					mu.Unlock()
				}
			}
			if method == proxysdk.NotifyInteractionRequested {
				var env struct {
					Data proxysdk.InteractionRequestedData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil && env.Data.InteractionID != "" {
					select {
					case permCh <- env.Data.InteractionID:
					default:
					}
				}
			}
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"test","version":"1"}}`),
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// 1. Fresh session snapshot: fork disabled (needs finished turn), sidechat enabled (empty conversation allowed).
	createRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-actions",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
	})
	createOut, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	sessRes := createOut.(proxysdk.SessionResult)
	if sessRes.Session.AvailableActions == nil {
		t.Fatalf("expected availableActions on session.create snapshot")
	}
	if sessRes.Session.AvailableActions["session.fork"].Enabled {
		t.Fatalf("expected session.fork disabled before any finished turn, got %+v", sessRes.Session.AvailableActions["session.fork"])
	}
	if !sessRes.Session.AvailableActions["sidechat.create"].Enabled {
		t.Fatalf("expected sidechat.create enabled on empty idle session, got %+v", sessRes.Session.AvailableActions["sidechat.create"])
	}

	// 2. session.get snapshot also includes availableActions.
	getRaw, _ := json.Marshal(map[string]any{"sessionId": "s-actions"})
	getOut, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionGet, Params: getRaw})
	if err != nil {
		t.Fatalf("session.get: %v", err)
	}
	getRes := getOut.(proxysdk.SessionResult)
	if getRes.Session.AvailableActions == nil || getRes.Session.AvailableActions["session.fork"].Enabled || !getRes.Session.AvailableActions["sidechat.create"].Enabled {
		t.Fatalf("unexpected session.get availableActions: %+v", getRes.Session.AvailableActions)
	}

	// 3. Run a turn: running update must disable both fork & sidechat; completed idle update must enable both.
	turnRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-actions",
		"streamId":  sessRes.Session.StreamID,
		"turnId":    "t-1",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: turnRaw}); err != nil {
		t.Fatalf("turn.start: %v", err)
	}
	select {
	case interID := <-permCh:
		respRaw, _ := json.Marshal(map[string]any{
			"sessionId":     "s-actions",
			"streamId":      sessRes.Session.StreamID,
			"turnId":        "t-1",
			"interactionId": interID,
			"responseId":    "resp-1",
			"actionId":      "allow_1",
		})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInteractionRespond, Params: respRaw}); err != nil {
			t.Fatalf("interaction.respond: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for interaction.requested")
	}
	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for turn.completed")
	}

	// Verify session.updated notifications reflected running -> idle transitions with availableActions.
	deadline := time.Now().Add(2 * time.Second)
	var sawRunningDisabled, sawIdleForkEnabled bool
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, u := range updates {
			if u.State == "running" && u.AvailableActions != nil &&
				!u.AvailableActions["session.fork"].Enabled &&
				!u.AvailableActions["sidechat.create"].Enabled {
				sawRunningDisabled = true
			}
			if u.State == "idle" && u.AvailableActions != nil &&
				u.AvailableActions["session.fork"].Enabled &&
				u.AvailableActions["sidechat.create"].Enabled {
				sawIdleForkEnabled = true
			}
		}
		mu.Unlock()
		if sawRunningDisabled && sawIdleForkEnabled {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !sawRunningDisabled || !sawIdleForkEnabled {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("expected running(disabled) and idle(enabled) session.updated availableActions; sawRunning=%v sawIdle=%v updates=%+v",
			sawRunningDisabled, sawIdleForkEnabled, updates)
	}

	// 4. session.get after completed turn enables session.fork.
	getOut2, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionGet, Params: getRaw})
	if err != nil {
		t.Fatalf("session.get after turn: %v", err)
	}
	getRes2 := getOut2.(proxysdk.SessionResult)
	if !getRes2.Session.AvailableActions["session.fork"].Enabled || !getRes2.Session.AvailableActions["sidechat.create"].Enabled {
		t.Fatalf("expected fork & sidechat enabled after finished turn, got %+v", getRes2.Session.AvailableActions)
	}

	// 5. Session with Gian tools (hostServices) disables session.fork with FORK_SHARES_TOOLS reason even when idle with finished turns.
	p.mu.Lock()
	sObj := p.sessions["s-actions"]
	sObj.gianTools = true
	snapTools := p.snapshotLocked(sObj)
	p.mu.Unlock()
	if snapTools.AvailableActions["session.fork"].Enabled {
		t.Fatalf("expected session.fork disabled when gianTools=true")
	}
	if !strings.Contains(snapTools.AvailableActions["session.fork"].Reason, "Gian tools") {
		t.Fatalf("expected Gian tools reason on disabled session.fork, got %q", snapTools.AvailableActions["session.fork"].Reason)
	}
	if !snapTools.AvailableActions["sidechat.create"].Enabled {
		t.Fatalf("expected sidechat.create enabled when gianTools=true")
	}
}

func TestStage2B_AGY_P1_9_ModelAllowlistHomeGuardSingleFlightAndCloseCancel(t *testing.T) {
	t.Run("model_allowlist_filters_non_gemini_non_claude_in_catalog_and_cli", func(t *testing.T) {
		rawOpts, _ := json.Marshal([]map[string]any{
			{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"},
			{"value": "gemini-3-pro-high", "name": "Gemini 3 Pro (High)"},
			{"value": "claude-sonnet-4-medium", "name": "Claude Sonnet 4 (Medium)"},
			{"value": "gpt-5-turbo", "name": "GPT-5 Turbo"},
			{"value": "llama-4-70b", "name": "Llama 4"},
		})
		native := []ACPConfigOption{{
			ID:           "model",
			Name:         "Model",
			Category:     "model",
			Type:         "select",
			CurrentValue: "gpt-5-turbo",
			Options:      rawOpts,
		}}
		cat := ProjectCatalog(native, nil, false, false, false)
		rawCat, _ := json.Marshal(cat)
		if strings.Contains(string(rawCat), "gpt-5-turbo") || strings.Contains(string(rawCat), "llama-4") {
			t.Fatalf("allowlist failed to strip disallowed models: %s", string(rawCat))
		}
		if !strings.Contains(string(rawCat), "gemini-3-pro") || !strings.Contains(string(rawCat), "claude-sonnet-4") {
			t.Fatalf("allowlist stripped valid gemini/claude models: %s", string(rawCat))
		}
		if _, err := TranslateNativeConfig(native, proxysdk.ConfigMap{"model": "gpt-5-turbo"}); err == nil {
			t.Fatalf("expected disallowed model value to be rejected by TranslateNativeConfig")
		}
	})

	t.Run("QueryCLIModels_enforces_default_home_strips_GEMINI_HOME_and_honors_env", func(t *testing.T) {
		tmp := t.TempDir()
		defaultHome := filepath.Join(tmp, "default-home")
		otherHome := filepath.Join(tmp, "other-home")
		_ = os.MkdirAll(defaultHome, 0o755)
		_ = os.MkdirAll(otherHome, 0o755)
		envDump := filepath.Join(tmp, "env.txt")

		helperBin := filepath.Join(tmp, "fake-agy-models")
		script := fmt.Sprintf(`#!/bin/sh
echo "GEMINI_HOME=$GEMINI_HOME" > %q
echo "CUSTOM_TEST_VAR=$CUSTOM_TEST_VAR" >> %q
echo '{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-3-pro","label":"Gemini 3 Pro"},{"id":"claude-opus-4","label":"Claude Opus 4"},{"id":"gpt-5-disallowed","label":"GPT 5"}]}}}'
`, envDump, envDump)
		if err := os.WriteFile(helperBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		// Non-default HOME must fail closed before spawn.
		_, _, err := QueryCLIModelsWithOptions(context.Background(), CLIModelsOptions{
			BinaryPath: helperBin,
			Timeout:    5 * time.Second,
			OSUserHome: defaultHome,
			Getenv: func(k string) string {
				if k == "HOME" {
					return otherHome
				}
				return ""
			},
		})
		if err == nil || !strings.Contains(err.Error(), "default Gemini home") {
			t.Fatalf("expected default Gemini home rejection, got %v", err)
		}

		// Matching HOME must succeed, strip GEMINI_HOME, honor opts.Env, and filter disallowed models.
		opt, _, err := QueryCLIModelsWithOptions(context.Background(), CLIModelsOptions{
			BinaryPath: helperBin,
			Timeout:    5 * time.Second,
			OSUserHome: defaultHome,
			Env:        []string{"HOME=" + defaultHome, "GEMINI_HOME=/bad/gemini", "CUSTOM_TEST_VAR=honored-value", "PATH=" + os.Getenv("PATH")},
			Getenv: func(k string) string {
				if k == "HOME" {
					return defaultHome
				}
				return ""
			},
		})
		if err != nil {
			t.Fatalf("QueryCLIModelsWithOptions failed: %v", err)
		}
		if strings.Contains(string(opt.Options), "gpt-5-disallowed") {
			t.Fatalf("expected gpt-5-disallowed filtered from CLI models, got %s", string(opt.Options))
		}
		if !strings.Contains(string(opt.Options), "gemini-3-pro") || !strings.Contains(string(opt.Options), "claude-opus-4") {
			t.Fatalf("expected gemini and claude models in CLI models, got %s", string(opt.Options))
		}
		dumped, err := os.ReadFile(envDump)
		if err != nil {
			t.Fatalf("read env dump: %v", err)
		}
		if !strings.Contains(string(dumped), "GEMINI_HOME=\n") {
			t.Fatalf("expected GEMINI_HOME stripped, got:\n%s", string(dumped))
		}
		if !strings.Contains(string(dumped), "CUSTOM_TEST_VAR=honored-value") {
			t.Fatalf("expected CUSTOM_TEST_VAR honored, got:\n%s", string(dumped))
		}
	})

	t.Run("single_flight_dedup_for_QueryCLIModels_and_CLIQuotaReader", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		_ = os.MkdirAll(home, 0o755)
		modelsCountFile := filepath.Join(tmp, "models.count")
		usageCountFile := filepath.Join(tmp, "usage.count")

		helperBin := filepath.Join(tmp, "fake-agy-sf")
		script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *models*)
    echo 1 >> %q
    sleep 0.15
    echo '{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-3-pro","label":"Gemini 3 Pro"}]}}}'
    ;;
  *--help*)
    echo "  changelog  Show changelog"
    ;;
  *changelog*)
    echo "## v1.5.28"
    ;;
  */usage*)
    echo 1 >> %q
    sleep 0.15
    echo '{"status":"SUCCESS","conversation_id":"","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"groups":[{"name":"Gemini","buckets":[{"id":"b1","name":"5h Limit Remaining","window":"5h","remaining_fraction":0.7,"reset_time":"2027-01-01T00:00:00Z"}]}]}}}'
    ;;
esac
`, modelsCountFile, usageCountFile)
		if err := os.WriteFile(helperBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		p, err := NewProxy(ProxyOptions{
			BinaryPath: helperBin,
			DataDir:    t.TempDir(),
			OSUserHome: home,
			Env:        []string{"HOME=" + home, proxysdk.AgentHomeEnv + "=" + home, "PATH=" + os.Getenv("PATH")},
			Getenv: func(k string) string {
				if k == "HOME" || k == proxysdk.AgentHomeEnv {
					return home
				}
				return os.Getenv(k)
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		// 5 concurrent QueryCLIModels calls must share 1 CLI invocation.
		var wg sync.WaitGroup
		errs := make([]error, 5)
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, _, errs[idx] = p.queryCLIModelsSingleFlight(context.Background())
			}(i)
		}
		wg.Wait()
		for i, e := range errs {
			if e != nil {
				t.Fatalf("concurrent models query %d failed: %v", i, e)
			}
		}
		mRaw, _ := os.ReadFile(modelsCountFile)
		if got := strings.Count(string(mRaw), "\n"); got != 1 {
			t.Fatalf("expected 1 single-flight models CLI invocation, got %d", got)
		}

		// 5 concurrent CLIQuotaReader.Read calls must share 1 CLI invocation.
		results := make([]proxysdk.QuotaReadResult, 5)
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx] = p.quota.Read(context.Background())
			}(i)
		}
		wg.Wait()
		for i, r := range results {
			if r.Status != "ready" {
				t.Fatalf("concurrent quota read %d expected ready, got %+v", i, r)
			}
		}
		uRaw, _ := os.ReadFile(usageCountFile)
		if got := strings.Count(string(uRaw), "\n"); got != 1 {
			t.Fatalf("expected 1 single-flight quota CLI invocation, got %d", got)
		}
	})

	t.Run("Proxy_Close_cancels_inflight_models_and_quota_helpers_immediately", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		_ = os.MkdirAll(home, 0o755)
		startedModels := filepath.Join(tmp, "models.started")
		startedQuota := filepath.Join(tmp, "quota.started")

		helperBin := filepath.Join(tmp, "fake-agy-slow")
		script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *models*)
    echo started > %q
    sleep 30
    ;;
  *--help*)
    echo started > %q
    sleep 30
    ;;
esac
`, startedModels, startedQuota)
		if err := os.WriteFile(helperBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		p, err := NewProxy(ProxyOptions{
			BinaryPath: helperBin,
			DataDir:    t.TempDir(),
			OSUserHome: home,
			Env:        []string{"HOME=" + home, proxysdk.AgentHomeEnv + "=" + home, "PATH=" + os.Getenv("PATH")},
			Getenv: func(k string) string {
				if k == "HOME" || k == proxysdk.AgentHomeEnv {
					return home
				}
				return os.Getenv(k)
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}

		modelsDone := make(chan error, 1)
		quotaDone := make(chan proxysdk.QuotaReadResult, 1)
		go func() {
			_, _, merr := p.queryCLIModelsSingleFlight(context.Background())
			modelsDone <- merr
		}()
		go func() {
			quotaDone <- p.quota.Read(context.Background())
		}()

		waitFile := func(path string) {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(path); err == nil {
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for helper start marker %s", path)
		}
		waitFile(startedModels)
		waitFile(startedQuota)

		closeStart := time.Now()
		_ = p.Close()

		select {
		case merr := <-modelsDone:
			if merr == nil {
				t.Fatalf("expected models query error after Proxy.Close")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight QueryCLIModels did not abort on Proxy.Close")
		}
		select {
		case qres := <-quotaDone:
			if qres.Status != "error" {
				t.Fatalf("expected quota error after Proxy.Close, got %+v", qres)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight CLIQuotaReader did not abort on Proxy.Close")
		}
		if elapsed := time.Since(closeStart); elapsed > 3*time.Second {
			t.Fatalf("Proxy.Close helper cancellation took too long: %v", elapsed)
		}
	})
}
