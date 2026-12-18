package dsh

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	dshCommandName = "dsh"
	dshSetupURL    = "https://www.npmjs.com/package/@deepseek-ai/dsh"
)

var semverRe = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?\b`)

func firstSemver(text string) string {
	return semverRe.FindString(text)
}

// Discover searches standard user/system paths and PATH for DeepSeek Harness
// executables, matching packages/proxies/dsh-proxy/src/runtime/discover.ts.
func Discover(_ context.Context, getenv func(string) string) (proxysdk.RuntimeDiscoverResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := userHomeDir(getenv)
	seen := make(map[string]struct{})
	candidates := make([]proxysdk.RuntimeCandidate, 0)

	officials := []struct {
		path   string
		source string
	}{
		{filepath.Join(home, ".dsh", "bin", dshCommandName), "official-user"},
		{filepath.Join(home, ".local", "bin", dshCommandName), "official-user"},
		{"/opt/homebrew/bin/" + dshCommandName, "official-system"},
		{"/usr/local/bin/" + dshCommandName, "official-system"},
	}
	for _, off := range officials {
		if _, dup := seen[off.path]; dup {
			continue
		}
		if !proxysdk.IsExecutableFile(off.path) {
			continue
		}
		seen[off.path] = struct{}{}
		candidates = append(candidates, proxysdk.RuntimeCandidate{
			Path:   off.path,
			Source: off.source,
			Label:  PluginName,
		})
	}

	for _, dir := range filepath.SplitList(getenv("PATH")) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		candidate, err := filepath.Abs(filepath.Join(dir, dshCommandName))
		if err != nil || !filepath.IsAbs(candidate) {
			continue
		}
		if _, dup := seen[candidate]; dup {
			continue
		}
		if !proxysdk.IsExecutableFile(candidate) {
			continue
		}
		seen[candidate] = struct{}{}
		candidates = append(candidates, proxysdk.RuntimeCandidate{
			Path:   candidate,
			Source: "path",
			Label:  PluginName,
		})
	}

	return proxysdk.RuntimeDiscoverResult{
		Candidates: candidates,
		SetupActions: []proxysdk.RuntimeSetupAction{
			{ID: "docs", Kind: "open_url", Label: "Install DeepSeek Harness", URL: dshSetupURL},
			{ID: "pick-binary", Kind: "select_file", Label: "Choose DSH binary"},
		},
	}, nil
}

// Probe validates an absolute DSH runtime path, executes `--version` (via
// Node if the target is a `.js`/`.mjs`/`.cjs` script), and returns the
// RuntimeProbeResult.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if path == "" || !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("DSH runtime path must be absolute.")
	}

	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return proxysdk.RuntimeProbeResult{}, runtimeNotFoundError(fmt.Sprintf("DSH runtime path %q does not exist.", path))
		}
		return proxysdk.RuntimeProbeResult{}, runtimeUnhealthyError(fmt.Sprintf("Cannot access DSH runtime path %q: %v", path, err))
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return proxysdk.RuntimeProbeResult{}, runtimeUnhealthyError(fmt.Sprintf("DSH runtime path %q is not a regular file.", path))
	}

	script := isJSScriptPath(path)
	if !script && !proxysdk.IsExecutableFile(path) {
		return proxysdk.RuntimeProbeResult{}, runtimeUnhealthyError(fmt.Sprintf("DSH runtime path %q is not executable.", path))
	}

	bin := path
	args := []string{"--version"}
	if script {
		nodeBin, nerr := ResolveNodeBinary(getenv)
		if nerr != nil {
			return proxysdk.RuntimeProbeResult{}, nerr
		}
		bin = nodeBin
		args = []string{path, "--version"}
	}

	env := proxysdk.EnvSlice(os.Environ(), map[string]*string{
		"DSH_TELEMETRY_DISABLED": proxysdk.StrPtr("1"),
		"NO_COLOR":               proxysdk.StrPtr("1"),
		"FORCE_COLOR":            proxysdk.StrPtr("0"),
	})
	res, err := proxysdk.RunBoundedCommand(ctx, bin, args, "", env, 8*time.Second, 256*1024)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	version := firstSemver(res.Stdout + "\n" + res.Stderr)
	if version == "" {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("`dsh --version` did not report a semantic version")
	}

	home := DSHHome(getenv)
	return proxysdk.RuntimeProbeResult{
		RuntimeID:    RuntimeID,
		DisplayName:  PluginName,
		Path:         path,
		Version:      version,
		ConfigHome:   &home,
		ContentRoots: []proxysdk.RuntimeContentRoot{{Path: path, Mode: "file"}},
	}, nil
}

// PlanInstall returns the certified managed install plan for `@deepseek-ai/dsh`.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "tar.gz",
		EntryRelativePath: "node_modules/@deepseek-ai/dsh/lib/bin.js",
		LegacyDirectories: func(version string) []string {
			return []string{"deepseek-harness/runtimes/deepseek-harness/" + version}
		},
	}, params)
}
