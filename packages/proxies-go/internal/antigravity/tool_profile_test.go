package antigravity

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func argFlagValue(args []string, flag string) (string, bool) {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func TestHostOnlyLaunchSkillsIsolation(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	qual := makeQualificationForBinary(t, fakeBin, true, true)
	hoProfile := AgyLaunchProfile{
		HostOnly: true,
		Settings: map[string]any{
			"enableTerminalSandbox":   true,
			"toolPermission":          "request-review",
			"allowNonWorkspaceAccess": false,
		},
	}

	assertIsolatedView := func(t *testing.T, pl *PreparedLaunch, userAppData string) {
		t.Helper()
		if pl.ConfigRoot == "" || pl.IsolatedAppData == "" {
			t.Fatalf("expected ConfigRoot and IsolatedAppData to be populated: %+v", pl)
		}
		geminiDir, ok := argFlagValue(pl.Args, "--gemini-dir")
		if !ok || geminiDir != pl.ConfigRoot {
			t.Fatalf("expected --gemini-dir=%q, got %q (args=%v)", pl.ConfigRoot, geminiDir, pl.Args)
		}
		appDataArg, ok := argFlagValue(pl.Args, "--app-data-dir")
		if !ok {
			t.Fatalf("missing --app-data-dir in args: %v", pl.Args)
		}
		resolvedAppData := filepath.Clean(filepath.Join(geminiDir, appDataArg))
		if resolvedAppData != pl.IsolatedAppData {
			t.Fatalf("expected --app-data-dir to resolve to %q, got %q", pl.IsolatedAppData, resolvedAppData)
		}
		canonUserAppData, _ := canonicalLaunchPath(userAppData)
		if resolvedAppData == canonUserAppData {
			t.Fatalf("host_only --app-data-dir must never point to user's real appData %q", canonUserAppData)
		}
		cliDirArg, ok := argFlagValue(pl.Args, agyCLIDirArg)
		if !ok {
			t.Fatalf("missing %s in args: %v", agyCLIDirArg, pl.Args)
		}
		canonLaneDir, err := canonicalLaunchPath(pl.LaneDir)
		if err != nil {
			t.Fatalf("canonicalLaunchPath(LaneDir): %v", err)
		}
		if gotLane := filepath.Clean(filepath.Join(resolvedAppData, cliDirArg)); gotLane != canonLaneDir {
			t.Fatalf("expected --cli_dir_name from isolated appData to resolve to %q, got %q", canonLaneDir, gotLane)
		}
		if _, err := os.Lstat(filepath.Join(pl.IsolatedAppData, "skills")); !os.IsNotExist(err) {
			t.Fatalf("host_only isolated app-data view must not contain skills entry, lstat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(pl.LaneDir, "cache")); !os.IsNotExist(err) {
			t.Fatalf("host_only lane must not symlink user cache, lstat err=%v", err)
		}
	}

	t.Run("broken_dead_symlink_at_skills", func(t *testing.T) {
		home := t.TempDir()
		laneRoot := t.TempDir()
		userAppData := filepath.Join(home, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(userAppData, 0o700); err != nil {
			t.Fatal(err)
		}
		deadTarget := filepath.Join(home, "nonexistent", "removed-skills-dir")
		skillsLink := filepath.Join(userAppData, "skills")
		if err := os.Symlink(deadTarget, skillsLink); err != nil {
			t.Fatal(err)
		}

		pl, err := PrepareLaunch(fakeBin, hoProfile, home, laneRoot, map[string]string{}, qual)
		if err != nil {
			t.Fatalf("host_only must succeed when skills is a broken symlink: %v", err)
		}
		assertIsolatedView(t, pl, userAppData)
		configRoot := pl.ConfigRoot

		pl.Cleanup()
		if _, err := os.Stat(configRoot); !os.IsNotExist(err) {
			t.Fatalf("expected Cleanup to remove isolated configRoot %q, stat err=%v", configRoot, err)
		}
		gotTarget, err := os.Readlink(skillsLink)
		if err != nil || gotTarget != deadTarget {
			t.Fatalf("user's real broken skills symlink must remain untouched: target=%q err=%v", gotTarget, err)
		}
	})

	t.Run("empty_skills_directory", func(t *testing.T) {
		home := t.TempDir()
		laneRoot := t.TempDir()
		userAppData := filepath.Join(home, ".gemini", "antigravity-cli")
		skillsDir := filepath.Join(userAppData, "skills")
		if err := os.MkdirAll(skillsDir, 0o700); err != nil {
			t.Fatal(err)
		}

		pl, err := PrepareLaunch(fakeBin, hoProfile, home, laneRoot, map[string]string{}, qual)
		if err != nil {
			t.Fatalf("host_only must succeed when skills directory is empty: %v", err)
		}
		assertIsolatedView(t, pl, userAppData)
		configRoot := pl.ConfigRoot

		pl.Cleanup()
		if _, err := os.Stat(configRoot); !os.IsNotExist(err) {
			t.Fatalf("expected Cleanup to remove isolated configRoot %q, stat err=%v", configRoot, err)
		}
		if fi, err := os.Stat(skillsDir); err != nil || !fi.IsDir() {
			t.Fatalf("user's real empty skills directory must remain untouched: err=%v", err)
		}
	})

	t.Run("populated_skills_directory_zero_leakage_and_untouched_user_files", func(t *testing.T) {
		home := t.TempDir()
		laneRoot := t.TempDir()
		userAppData := filepath.Join(home, ".gemini", "antigravity-cli")
		skillPath := filepath.Join(userAppData, "skills", "private-skill", "SKILL.md")
		const skillBody = "---\nname: private-skill\ndescription: Private user skill\n---\nNever leak to host_only.\n"
		for p, content := range map[string]string{
			skillPath:                                                 skillBody,
			filepath.Join(userAppData, "plugins", "ext", "p.json"):    `{"name":"ext"}`,
			filepath.Join(userAppData, "rules", "my-rule.md"):         "rule body",
			filepath.Join(userAppData, "hooks", "pre.sh"):             "#!/bin/sh\necho hi\n",
			filepath.Join(userAppData, "mcp", "user-mcp.json"):        `{"mcpServers":{"x":{"command":"x"}}}`,
			filepath.Join(userAppData, "cache", "marketplaces", "m"):  `{}`,
			filepath.Join(userAppData, "settings.json"):               `{"userCustomKey":"must-not-leak"}`,
			filepath.Join(userAppData, "antigravity-oauth-token"):     "oauth-token-fixture",
			filepath.Join(home, ".gemini", "config", "mcp_config.json"): `{"mcpServers":{"ext":{"command":"ext"}}}`,
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		pl, err := PrepareLaunch(fakeBin, hoProfile, home, laneRoot, map[string]string{}, qual)
		if err != nil {
			t.Fatalf("host_only must succeed when user skills directory is populated: %v", err)
		}
		assertIsolatedView(t, pl, userAppData)

		// Isolated view exposes ONLY the allowlisted auth symlink (never skills/plugins/rules/hooks/mcp/settings/cache).
		entries, err := os.ReadDir(pl.IsolatedAppData)
		if err != nil {
			t.Fatalf("ReadDir(IsolatedAppData): %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "antigravity-oauth-token" {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("expected only allowlisted auth entry in isolated app-data view, got %v", names)
		}
		tokenLink := filepath.Join(pl.IsolatedAppData, "antigravity-oauth-token")
		info, err := os.Lstat(tokenLink)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected allowlisted auth entry to be a symlink (not copied), err=%v mode=%v", err, info.Mode())
		}
		for _, forbidden := range []string{"skills", "plugins", "rules", "hooks", "mcp", "settings.json", "cache"} {
			if _, err := os.Lstat(filepath.Join(pl.IsolatedAppData, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("forbidden user entry %q leaked into host_only isolated app-data view", forbidden)
			}
		}
		if _, err := os.Lstat(filepath.Join(pl.ConfigRoot, "config", "mcp_config.json")); !os.IsNotExist(err) {
			t.Fatalf("user mcp_config.json leaked into host_only configRoot")
		}
		laneSettingsRaw, err := os.ReadFile(pl.SettingsPath)
		if err != nil {
			t.Fatalf("ReadFile(SettingsPath): %v", err)
		}
		if strings.Contains(string(laneSettingsRaw), "userCustomKey") {
			t.Fatalf("user settings.json leaked into host_only lane settings: %s", string(laneSettingsRaw))
		}

		configRoot := pl.ConfigRoot
		pl.Cleanup()
		if _, err := os.Stat(configRoot); !os.IsNotExist(err) {
			t.Fatalf("expected Cleanup to remove isolated configRoot %q, stat err=%v", configRoot, err)
		}
		// User's real skills and auth files must remain 100% untouched after launch and cleanup.
		gotSkill, err := os.ReadFile(skillPath)
		if err != nil || string(gotSkill) != skillBody {
			t.Fatalf("user's real skill file was altered or removed: err=%v got=%q", err, string(gotSkill))
		}
		gotToken, err := os.ReadFile(filepath.Join(userAppData, "antigravity-oauth-token"))
		if err != nil || string(gotToken) != "oauth-token-fixture" {
			t.Fatalf("user's real auth token file was altered or removed: err=%v", err)
		}
	})

	t.Run("symlinked_oauth_token_refused_and_unqualified_binary_rejected", func(t *testing.T) {
		home := t.TempDir()
		laneRoot := t.TempDir()
		userAppData := filepath.Join(home, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(userAppData, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(home, "outside-secret")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(userAppData, "antigravity-oauth-token")); err != nil {
			t.Fatal(err)
		}

		pl, err := PrepareLaunch(fakeBin, hoProfile, home, laneRoot, map[string]string{}, qual)
		if err != nil {
			t.Fatalf("PrepareLaunch: %v", err)
		}
		defer pl.Cleanup()
		if _, err := os.Lstat(filepath.Join(pl.IsolatedAppData, "antigravity-oauth-token")); !os.IsNotExist(err) {
			t.Fatalf("symlinked auth token must not be re-exposed in isolated app-data view")
		}

		unqual := makeQualificationForBinary(t, fakeBin, false, false)
		if _, err := PrepareLaunch(fakeBin, hoProfile, home, laneRoot, map[string]string{}, unqual); err == nil || !strings.Contains(err.Error(), "host_only requires a qualified isolated worker") {
			t.Fatalf("expected unqualified binary rejection for host_only, got: %v", err)
		}
	})
}

func TestToolProfile(t *testing.T) {
	dir := profiletest.Setup(t)
	bin := makeFakeAgyScript(t)
	// Populate a real user skill in HOME/.gemini/antigravity-cli/skills to prove
	// host_only session creation succeeds end-to-end (including --cli_dir_name Verify)
	// without seeing or modifying user skills.
	home := t.TempDir()
	skillFile := filepath.Join(home, ".gemini", "antigravity-cli", "skills", "user-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte("# user skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tc, exit := newTestHarnessWithOpts(t, bin, harnessOpts{maxNative: 32, qual: makeQualificationForBinary(t, bin, true, false), extraEnv: map[string]string{"HOME": home, profiletest.RecordEnv: dir}})
	defer func() { tc.inW.Close(); <-exit }()
	gianURL, _ := gianToolServer(t, greetingBot, 0)
	call := func(m string, params any) (map[string]any, map[string]any) {
		if m == "session.create" {
			tr := params.(map[string]any)["hostServices"].([]map[string]any)[0]["transport"].(map[string]any)
			tr["url"] = gianURL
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
	var strArgs []string
	for _, a := range args {
		if s, ok := a.(string); ok {
			strArgs = append(strArgs, s)
		}
	}
	if appDataArg, ok := argFlagValue(strArgs, "--app-data-dir"); !ok || appDataArg != hostOnlyAppDataName {
		t.Fatalf("expected isolated host_only --app-data-dir=%q, got %q (args=%v)", hostOnlyAppDataName, appDataArg, strArgs)
	}
	if rawSkill, err := os.ReadFile(skillFile); err != nil || string(rawSkill) != "# user skill\n" {
		t.Fatalf("user skill file was modified: err=%v raw=%q", err, string(rawSkill))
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
