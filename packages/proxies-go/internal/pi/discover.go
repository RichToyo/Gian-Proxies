package pi

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	PluginID      = "works.earendil.pi"
	PluginVersion = "0.1.0"
)

func Discover(context.Context) (sdk.RuntimeDiscoverResult, error) {
	result := sdk.RuntimeDiscoverResult{Candidates: []sdk.RuntimeCandidate{}, SetupActions: []sdk.RuntimeSetupAction{
		{ID: "install", Kind: "open_url", Label: "Install Pi", URL: "https://github.com/earendil-works/pi"},
		{ID: "select", Kind: "select_file", Label: "Select Pi executable"},
	}}
	seen := map[string]bool{}
	add := func(path, source string) {
		if !seen[path] && len(result.Candidates) < sdk.MaxRuntimeCandidates && sdk.IsExecutableFile(path) {
			result.Candidates = append(result.Candidates, sdk.RuntimeCandidate{Path: path, Source: source, Label: "Pi CLI"})
			seen[path] = true
		}
	}
	add(os.Getenv("PI_BIN"), "configured")
	add(filepath.Join(os.Getenv("HOME"), ".local", "bin", "pi"), "official-user")
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		add(filepath.Join(dir, "pi"), "path")
	}
	add("/opt/homebrew/bin/pi", "official-system")
	add("/usr/local/bin/pi", "official-system")
	add(os.Getenv(sdk.RuntimeBinEnv), "configured")
	return result, nil
}

type Runtime struct {
	sdk.RuntimeProbeResult
	legacyEnd bool
}

// Never silently substitute another binary for an explicit binding.
func ResolveBinary(ctx context.Context, explicit string) (Runtime, error) {
	for _, path := range []string{explicit, os.Getenv(sdk.RuntimeBinEnv)} {
		if path != "" {
			return probe(ctx, path, true)
		}
	}
	candidates, _ := Discover(ctx)
	for _, c := range candidates.Candidates {
		if rt, err := probe(ctx, c.Path, c.Source == "configured"); err == nil {
			return rt, nil
		}
	}
	return Runtime{}, sdk.ErrRuntimeUnavailable("No compatible Pi RPC executable found.", false)
}

var versionPattern = regexp.MustCompile(`^(?:pi\s+)?v?((0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))$`)

func Probe(ctx context.Context, path string) (sdk.RuntimeProbeResult, error) {
	rt, err := probe(ctx, path, true)
	return rt.RuntimeProbeResult, err
}

// Runtime selection accepts compatible forks, but automatic discovery still
// skips known obsolete vanilla releases in favor of another system/managed Pi.
func probe(ctx context.Context, path string, configured bool) (Runtime, error) {
	var result Runtime
	if !sdk.IsExecutableFile(path) {
		return result, sdk.ErrRuntimeUnavailable("Pi executable not found.", false)
	}
	out, err := sdk.RunBoundedCommand(ctx, path, []string{"--version"}, filepath.Dir(path), childEnv(), 5*time.Second, 4096)
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(out.Stdout))
	// The wire schema requires SemVer. Do not pass through arbitrary banner
	// text or claim a certified vanilla version for an unversioned fork.
	version := "0.0.0-rpc"
	standard := err == nil && m != nil
	modern := false
	if standard {
		major, a := strconv.Atoi(m[2])
		minor, b := strconv.Atoi(m[3])
		modern = a == nil && b == nil && (major > 1 || major == 1 && minor >= 10)
		version = m[1]
		if !configured && !modern {
			return result, sdk.ErrRuntimeUnavailable("System Pi CLI 1.10.0 or newer is required.", false)
		}
	}
	if configured || !standard {
		if err := checkState(ctx, path); err != nil {
			return result, err
		}
	}
	home := os.Getenv("PI_CODING_AGENT_DIR")
	if home == "" {
		home = filepath.Join(os.Getenv("HOME"), ".pi", "agent")
	}
	result.RuntimeProbeResult = sdk.RuntimeProbeResult{RuntimeID: "pi", DisplayName: "Pi CLI", Path: path, Version: version, ConfigHome: &home,
		ContentRoots: []sdk.RuntimeContentRoot{{Path: path, Mode: "file"}}}
	// A fork's own major version need not describe its underlying Pi core.
	result.legacyEnd = !modern || (filepath.Base(path) != "pi" && !strings.HasPrefix(version, "1."))
	return result, nil
}

func checkState(ctx context.Context, path string) error {
	dir, err := os.MkdirTemp("", "pi-rpc-probe-*")
	if err != nil {
		return sdk.ErrRuntimeUnavailable("Cannot isolate Pi RPC probe.", true)
	}
	defer os.RemoveAll(dir)
	// Use the same physical path for the child working directory and HOME
	// when the system temp directory is a symlink (e.g. /var on macOS).
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return sdk.ErrRuntimeUnavailable("Cannot resolve Pi RPC probe directory.", true)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	env := []string{"HOME=" + dir, "PI_CODING_AGENT_DIR=" + filepath.Join(dir, "agent"), "PATH=" + os.Getenv("PATH")}
	r, err := launchWithEnv(path, dir, env, idleEvent, func() {})
	if err != nil {
		return err
	}
	defer r.close()
	var state object
	if err := r.call(ctx, "get_state", nil, &state); err != nil || state == nil {
		return sdk.ErrRuntimeUnavailable("Pi RPC get_state handshake failed.", true)
	}
	return nil
}

func InstallPlan(_ context.Context, params sdk.RuntimeInstallPlanParams) (sdk.RuntimeInstallPlanResult, error) {
	return sdk.PlanRuntimeInstall(sdk.RuntimeInstallRecipe{RuntimeID: "pi", Kind: "managed", Format: "tar.gz", EntryRelativePath: "pi/pi"}, params)
}

func childEnv() []string {
	return sdk.EnvSlice(os.Environ(), map[string]*string{
		sdk.HostBindingKeyEnv: nil, sdk.RuntimeBinEnv: nil, sdk.PluginDataDirEnv: nil,
		sdk.AgentHomeEnv: nil, sdk.PluginIDEnv: nil, sdk.RuntimeBootstrapEnv: nil,
	})
}
