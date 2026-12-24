package claude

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
	PluginID      = "claude"
	PluginName    = "Claude Code"
	PluginVersion = "0.8.1"
	RuntimeID     = "claude"
	SetupURL      = "https://claude.ai/install.sh"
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

// ConfigDir returns the active Claude config directory ($CLAUDE_CONFIG_DIR or ~/.claude).
func ConfigDir(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if dir := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		if strings.HasPrefix(dir, "~/") {
			return filepath.Join(userHomeDir(getenv), dir[2:])
		}
		if dir == "~" {
			return userHomeDir(getenv)
		}
		return dir
	}
	return filepath.Join(userHomeDir(getenv), ".claude")
}

// ResolveBinary selects the claude binary from CLI args, GIAN_RUNTIME_BIN,
// CLAUDE_BIN, auto-discovered local installs, or "claude" on PATH.
func ResolveBinary(args map[string]string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(args["claude-bin"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv(proxysdk.RuntimeBinEnv)); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("CLAUDE_BIN")); v != "" {
		return v
	}
	if res, err := Discover(context.Background(), getenv); err == nil && len(res.Candidates) > 0 {
		return res.Candidates[0].Path
	}
	return "claude"
}

// Discover implements gian.proxy/2.2 runtime.discover for Claude Code.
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
			Label:  PluginName,
		})
	}

	for _, dir := range filepath.SplitList(getenv("PATH")) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(filepath.Join(dir, "claude"))
		if err == nil {
			add(abs, "path")
		}
	}
	if home != "" {
		add(filepath.Join(home, ".local", "bin", "claude"), "official-user")
		add(filepath.Join(home, ".claude", "local", "claude"), "official-user")
		add(filepath.Join(home, ".npm-global", "bin", "claude"), "official-user")
		add(filepath.Join(home, ".volta", "bin", "claude"), "official-user")
	}
	add("/opt/homebrew/bin/claude", "official-system")
	add("/usr/local/bin/claude", "official-system")

	return proxysdk.RuntimeDiscoverResult{
		Candidates: candidates,
		SetupActions: []proxysdk.RuntimeSetupAction{
			{ID: "docs", Kind: "open_url", Label: "Install Claude Code", URL: SetupURL},
			{ID: "pick-binary", Kind: "select_file", Label: "Choose Claude binary"},
		},
	}, nil
}

// Probe implements gian.proxy/2.2 runtime.probe for Claude Code.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, errors.New("Claude runtime path must be absolute.")
	}
	if !proxysdk.IsExecutableFile(path) {
		return proxysdk.RuntimeProbeResult{}, errors.New("Selected Claude binary is missing or not executable.")
	}
	env := proxysdk.EnvSlice(os.Environ(), map[string]*string{
		"DISABLE_AUTOUPDATER": proxysdk.StrPtr("1"),
		"DISABLE_UPDATES":     proxysdk.StrPtr("1"),
	})
	res, err := proxysdk.RunBoundedCommand(ctx, path, []string{"--version"}, "", env, 8*time.Second, 64*1024)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	version := semverRe.FindString(res.Stdout + "\n" + res.Stderr)
	if version == "" {
		return proxysdk.RuntimeProbeResult{}, errors.New("`claude --version` did not report a semantic version")
	}
	cfgHome := filepath.Join(userHomeDir(getenv), ".claude")
	return proxysdk.RuntimeProbeResult{
		RuntimeID:   RuntimeID,
		DisplayName: PluginName,
		Path:        path,
		Version:     version,
		ConfigHome:  &cfgHome,
		ContentRoots: []proxysdk.RuntimeContentRoot{
			{Path: path, Mode: "file"},
		},
	}, nil
}

// PlanInstall implements gian.proxy/2.2 runtime.install.plan for Claude Code.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "raw",
		EntryRelativePath: "bin/claude",
	}, params)
}

// LaunchEnv builds the child environment for `claude -p`, disabling auto-updates
// and honoring the optional 1h prompt caching opt-in for direct Anthropic API keys.
func LaunchEnv(base []string, getenv func(string) string) []string {
	if base == nil {
		base = os.Environ()
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	overrides := map[string]*string{
		"DISABLE_AUTOUPDATER": proxysdk.StrPtr("1"),
		"DISABLE_UPDATES":     proxysdk.StrPtr("1"),
	}
	baseURL := strings.TrimRight(getenv("ANTHROPIC_BASE_URL"), "/")
	direct := baseURL == "" || baseURL == "https://api.anthropic.com"
	routed := getenv("CLAUDE_CODE_USE_BEDROCK") != "" ||
		getenv("CLAUDE_CODE_USE_VERTEX") != "" ||
		getenv("CLAUDE_CODE_USE_FOUNDRY") != "" ||
		getenv("CLAUDE_CODE_USE_ANTHROPIC_AWS") != "" ||
		getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" ||
		getenv("ANTHROPIC_AUTH_TOKEN") != ""
	if getenv("GIAN_CC_CACHE_TTL") == "1h" &&
		getenv("ANTHROPIC_API_KEY") != "" &&
		direct && !routed &&
		getenv("ENABLE_PROMPT_CACHING_1H") == "" &&
		getenv("FORCE_PROMPT_CACHING_5M") == "" {
		overrides["ENABLE_PROMPT_CACHING_1H"] = proxysdk.StrPtr("1")
	}
	return proxysdk.EnvSlice(base, overrides)
}

// SanitizeDisplayName strips control characters and caps length at 200 runes.
func SanitizeDisplayName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	cleaned := strings.TrimSpace(b.String())
	runes := []rune(cleaned)
	if len(runes) > proxysdk.MaxSessionNameCodePoints {
		runes = runes[:proxysdk.MaxSessionNameCodePoints]
	}
	return string(runes)
}
