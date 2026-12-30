package minimax

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	PluginID       = "io.minimax.code"
	PluginVersion  = "0.1.0"
	PluginName     = "MiniMax Code"
	RuntimeID      = "minimax-code"
	RuntimeDisplay = "MiniMax Code CLI"
	runtimeVersion = "0.9.4"
	setupURL       = "https://www.npmjs.com/package/@minimax-ai/code"
)

func ResolveBinary(args map[string]string, env func(string) string) string {
	for _, path := range []string{args["mcode-bin"], env(sdk.RuntimeBinEnv), env("MCODE_BIN")} {
		if v := strings.TrimSpace(path); v != "" {
			return v
		}
	}
	return ""
}

func configHome(env func(string) string) string {
	for _, k := range []string{sdk.AgentHomeEnv, "MINIMAX_DATA_DIR"} {
		if v := env(k); filepath.IsAbs(v) {
			return filepath.Clean(v)
		}
	}
	return filepath.Join(env("HOME"), ".minimax")
}

func Discover(_ context.Context, env func(string) string) (sdk.RuntimeDiscoverResult, error) {
	out := sdk.RuntimeDiscoverResult{Candidates: []sdk.RuntimeCandidate{}, SetupActions: []sdk.RuntimeSetupAction{
		{ID: "docs", Kind: "open_url", Label: "Install MiniMax Code", URL: setupURL},
		{ID: "pick-binary", Kind: "select_file", Label: "Choose mcode"},
	}}
	seen := map[string]bool{}
	add := func(path, source string) {
		if !filepath.IsAbs(path) || seen[path] || len(out.Candidates) >= sdk.MaxRuntimeCandidates || !sdk.IsExecutableFile(path) {
			return
		}
		seen[path] = true
		out.Candidates = append(out.Candidates, sdk.RuntimeCandidate{Path: path, Source: source, Label: RuntimeDisplay})
	}
	add(env("MCODE_BIN"), "path")
	for _, dir := range filepath.SplitList(env("PATH")) {
		add(filepath.Join(dir, "mcode"), "path")
	}
	for _, dir := range []string{".local", ".npm-global", ".volta"} {
		add(filepath.Join(env("HOME"), dir, "bin/mcode"), "official-user")
	}
	add("/opt/homebrew/bin/mcode", "official-system")
	add("/usr/local/bin/mcode", "official-system")
	return out, nil
}

// A read-only ACP query checks the selected profile. Never open the CLI's
// credential store or initiate an interactive login from a bootstrap probe.
func Probe(ctx context.Context, path string, env func(string) string) (sdk.RuntimeProbeResult, error) {
	var out sdk.RuntimeProbeResult
	home := configHome(env)
	if !filepath.IsAbs(path) || !sdk.IsExecutableFile(path) || !filepath.IsAbs(home) {
		return out, errors.New("Invalid mcode executable or data directory.")
	}
	c, err := launch(ctx, path, "", env, nil)
	if err != nil {
		return out, err
	}
	defer c.client.Stop()
	out = sdk.RuntimeProbeResult{RuntimeID: RuntimeID, DisplayName: RuntimeDisplay, Path: path, ConfigHome: &home,
		Version: c.info.AgentInfo.Version, ContentRoots: []sdk.RuntimeContentRoot{{Path: path, Mode: "file"}}}
	if !c.apiKey {
		_, err = c.call(ctx, "session/list", object{})
		if isRPC(err, -32000) {
			out.ReadinessIssue = &sdk.RuntimeReadinessIssue{Code: "RUNTIME_AUTH_REQUIRED", Message: authHint, Repairable: true}
		} else if err != nil {
			return sdk.RuntimeProbeResult{}, runtimeError(err)
		}
	}
	return out, nil
}

func PlanInstall(_ context.Context, in sdk.RuntimeInstallPlanParams) (sdk.RuntimeInstallPlanResult, error) {
	if in.Version != runtimeVersion || in.Platform != "darwin-arm64" {
		return sdk.RuntimeInstallPlanResult{}, errors.New("Unsupported MiniMax Code runtime version or platform.")
	}
	return sdk.PlanRuntimeInstall(sdk.RuntimeInstallRecipe{RuntimeID: RuntimeID, Kind: "managed", Format: "tar.gz", EntryRelativePath: "bin/mcode"}, in)
}
