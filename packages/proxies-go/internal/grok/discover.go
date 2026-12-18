package grok

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	PluginID       = "grok"
	PluginName     = "Grok Build"
	PluginVersion  = "0.8.0"
	RuntimeID      = "grok"
	RuntimeDisplay = "Grok CLI"
	OriginClientID = "gian-grok-proxy"
	SetupURL       = "https://x.ai/cli/install.sh"
)

var semverRe = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?\b`)

func userHomeDir(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if h := getenv("HOME"); h != "" && filepath.IsAbs(h) {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// ResolveGrokHome returns GIAN_AGENT_HOME -> GROK_HOME -> ~/.grok.
func ResolveGrokHome(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if ah := getenv(proxysdk.AgentHomeEnv); ah != "" && filepath.IsAbs(ah) {
		return ah
	}
	if gh := getenv("GROK_HOME"); gh != "" && filepath.IsAbs(gh) {
		return gh
	}
	return filepath.Join(userHomeDir(getenv), ".grok")
}

// ChildEnv constructs the isolated environment for the `grok` child process.
func ChildEnv(base []string, getenv func(string) string, sandboxProfile string) []string {
	if base == nil {
		base = os.Environ()
	}
	if sandboxProfile == "" {
		sandboxProfile = "workspace"
	}
	return proxysdk.EnvSlice(base, map[string]*string{
		"GROK_HOME":                proxysdk.StrPtr(ResolveGrokHome(getenv)),
		"GROK_DISABLE_AUTOUPDATER": proxysdk.StrPtr("1"),
		"GROK_SANDBOX":             proxysdk.StrPtr(sandboxProfile),
	})
}

// ResolveBinary selects the grok binary path from CLI args or environment.
func ResolveBinary(args map[string]string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(args["grok-bin"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv(proxysdk.RuntimeBinEnv)); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("GROK_BIN")); v != "" {
		return v
	}
	return ""
}

// Discover implements gian.proxy/2.2 runtime.discover for Grok CLI.
func Discover(_ context.Context, getenv func(string) string) (proxysdk.RuntimeDiscoverResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := userHomeDir(getenv)
	seen := make(map[string]bool)
	candidates := []proxysdk.RuntimeCandidate{}

	add := func(p, source string) {
		if p == "" || !filepath.IsAbs(p) || seen[p] || !proxysdk.IsExecutableFile(p) {
			return
		}
		seen[p] = true
		candidates = append(candidates, proxysdk.RuntimeCandidate{
			Path:   p,
			Source: source,
			Label:  RuntimeDisplay,
		})
	}

	for _, dir := range filepath.SplitList(getenv("PATH")) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if abs, err := filepath.Abs(filepath.Join(dir, "grok")); err == nil {
			add(abs, "path")
		}
	}
	if home != "" {
		add(filepath.Join(home, ".grok", "bin", "grok"), "official-user")
		add(filepath.Join(home, ".local", "bin", "grok"), "official-user")
	}
	add("/opt/homebrew/bin/grok", "official-system")
	add("/usr/local/bin/grok", "official-system")

	return proxysdk.RuntimeDiscoverResult{
		Candidates: candidates,
		SetupActions: []proxysdk.RuntimeSetupAction{
			{ID: "docs", Kind: "open_url", Label: "Install Grok CLI", URL: SetupURL},
			{ID: "pick-binary", Kind: "select_file", Label: "Choose Grok binary"},
		},
	}, nil
}

// Probe implements gian.proxy/2.2 runtime.probe for Grok CLI.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, errors.New("Grok runtime path must be absolute.")
	}
	if !proxysdk.IsExecutableFile(path) {
		return proxysdk.RuntimeProbeResult{}, errors.New("Selected Grok binary is missing or not executable.")
	}
	res, err := proxysdk.RunBoundedCommand(ctx, path, []string{"--version"}, "", ChildEnv(os.Environ(), getenv, "workspace"), 8*time.Second, 64*1024)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	version := semverRe.FindString(res.Stdout + "\n" + res.Stderr)
	if version == "" {
		return proxysdk.RuntimeProbeResult{}, errors.New("`grok --version` did not report a semantic version")
	}
	cfgHome := ResolveGrokHome(getenv)
	return proxysdk.RuntimeProbeResult{
		RuntimeID:   RuntimeID,
		DisplayName: RuntimeDisplay,
		Path:        path,
		Version:     version,
		ConfigHome:  &cfgHome,
		ContentRoots: []proxysdk.RuntimeContentRoot{
			{Path: path, Mode: "file"},
		},
	}, nil
}

// PlanInstall implements gian.proxy/2.2 runtime.install.plan for Grok CLI.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "raw",
		EntryRelativePath: "bin/grok",
	}, params)
}
