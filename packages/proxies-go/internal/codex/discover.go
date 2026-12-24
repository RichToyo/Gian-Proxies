package codex

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	PluginID           = "codex"
	PluginName         = "Codex"
	PluginVersion      = "0.8.1"
	RuntimeID          = "codex"
	RuntimeDisplayName = "Codex CLI"
)

var semverRe = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?\b`)

// ResolveCodexHome returns the isolated Codex home directory following the
// precedence: absolute GIAN_AGENT_HOME > absolute CODEX_HOME > ~/.codex.
func ResolveCodexHome(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if h := getenv(proxysdk.AgentHomeEnv); h != "" && filepath.IsAbs(h) {
		return h
	}
	if h := getenv("CODEX_HOME"); h != "" && filepath.IsAbs(h) {
		return h
	}
	home := getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// ApplyAgentHome ensures CODEX_HOME is bound to GIAN_AGENT_HOME when set.
func ApplyAgentHome() {
	if agentHome := os.Getenv(proxysdk.AgentHomeEnv); agentHome != "" && filepath.IsAbs(agentHome) {
		_ = os.Setenv("CODEX_HOME", agentHome)
		_ = os.MkdirAll(agentHome, 0o700)
	}
}

const chatGPTCodexCLIPath = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"

// parseCodexConfigCLIPath reads an explicit CODEX_CLI_PATH / codex_cli_path
// entry from <codexHome>/config.toml if present.
func parseCodexConfigCLIPath(codexHome string) string {
	if strings.TrimSpace(codexHome) == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key != "CODEX_CLI_PATH" && key != "codex_cli_path" && key != "cli_path" {
			continue
		}
		// Strip inline comments outside quotes.
		val := strings.TrimSpace(v)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
			q := val[0]
			if end := strings.IndexByte(val[1:], q); end >= 0 {
				val = val[1 : 1+end]
			}
		} else if idx := strings.IndexByte(val, '#'); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		if strings.HasPrefix(val, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				val = filepath.Join(home, val[2:])
			}
		}
		if filepath.IsAbs(val) {
			return val
		}
	}
	return ""
}

// ResolveCodexBinary selects the codex executable path in priority order:
// --codex-bin > GIAN_RUNTIME_BIN > CODEX_CLI_PATH > CODEX_BIN >
// ~/.codex/config.toml > PATH > ChatGPT.app > standard install dirs.
func ResolveCodexBinary(args map[string]string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if p := strings.TrimSpace(args["codex-bin"]); p != "" {
		return p
	}
	if p := strings.TrimSpace(getenv(proxysdk.RuntimeBinEnv)); p != "" {
		return p
	}
	if p := strings.TrimSpace(getenv("CODEX_CLI_PATH")); p != "" {
		return p
	}
	if p := strings.TrimSpace(getenv("CODEX_BIN")); p != "" {
		return p
	}
	if res, err := Discover(context.Background(), getenv); err == nil && len(res.Candidates) > 0 {
		return res.Candidates[0].Path
	}
	if p, err := exec.LookPath("codex"); err == nil && p != "" {
		return p
	}
	return "codex"
}

// Discover searches configured paths, PATH, ChatGPT.app, and standard install
// locations for the codex CLI.
func Discover(_ context.Context, getenv func(string) string) (proxysdk.RuntimeDiscoverResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		home, _ = os.UserHomeDir()
	}

	type candidateSpec struct {
		path   string
		source string
	}
	var specs []candidateSpec
	if p := strings.TrimSpace(getenv(proxysdk.RuntimeBinEnv)); p != "" && filepath.IsAbs(p) {
		specs = append(specs, candidateSpec{path: p, source: "configured"})
	}
	if p := strings.TrimSpace(getenv("CODEX_CLI_PATH")); p != "" && filepath.IsAbs(p) {
		specs = append(specs, candidateSpec{path: p, source: "configured"})
	}
	if p := strings.TrimSpace(getenv("CODEX_BIN")); p != "" && filepath.IsAbs(p) {
		specs = append(specs, candidateSpec{path: p, source: "configured"})
	}
	if cfgPath := parseCodexConfigCLIPath(ResolveCodexHome(getenv)); cfgPath != "" {
		specs = append(specs, candidateSpec{path: cfgPath, source: "official-user"})
	}
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		specs = append(specs, candidateSpec{path: filepath.Join(dir, "codex"), source: "path"})
	}
	if runtime.GOOS == "darwin" {
		specs = append(specs, candidateSpec{path: chatGPTCodexCLIPath, source: "official-system"})
	}
	if home != "" {
		specs = append(specs,
			candidateSpec{path: filepath.Join(home, ".local", "bin", "codex"), source: "official-user"},
		)
	}
	specs = append(specs,
		candidateSpec{path: "/opt/homebrew/bin/codex", source: "official-system"},
		candidateSpec{path: "/usr/local/bin/codex", source: "official-system"},
	)
	if home != "" {
		specs = append(specs,
			candidateSpec{path: filepath.Join(home, ".npm-global", "bin", "codex"), source: "official-user"},
			candidateSpec{path: filepath.Join(home, ".volta", "bin", "codex"), source: "official-user"},
		)
	}

	seen := make(map[string]struct{})
	candidates := make([]proxysdk.RuntimeCandidate, 0, len(specs))
	for _, spec := range specs {
		abs, err := filepath.Abs(spec.path)
		if err != nil {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		if !proxysdk.IsExecutableFile(abs) {
			continue
		}
		seen[abs] = struct{}{}
		candidates = append(candidates, proxysdk.RuntimeCandidate{
			Path:   abs,
			Source: spec.source,
			Label:  RuntimeDisplayName,
		})
		if len(candidates) >= proxysdk.MaxRuntimeCandidates {
			break
		}
	}

	return proxysdk.RuntimeDiscoverResult{
		Candidates: candidates,
		SetupActions: []proxysdk.RuntimeSetupAction{
			{
				ID:    "docs",
				Kind:  "open_url",
				Label: "Install Codex",
				URL:   "https://chatgpt.com/codex/install.sh",
			},
			{
				ID:    "pick-binary",
				Kind:  "select_file",
				Label: "Choose Codex binary",
			},
		},
	}, nil
}

// Probe validates a codex CLI executable by running `<path> --version`.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, proxysdk.ErrConfigValueInvalid("Codex runtime path must be absolute.")
	}
	if !proxysdk.IsExecutableFile(path) {
		return proxysdk.RuntimeProbeResult{}, proxysdk.ErrRuntimeUnavailable("Codex binary is not executable.", false)
	}
	res, err := proxysdk.RunBoundedCommand(ctx, path, []string{"--version"}, "", nil, 8*time.Second, 64*1024)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	combined := res.Stdout + "\n" + res.Stderr
	version := semverRe.FindString(combined)
	if version == "" {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("unable to parse Codex CLI SemVer from --version output")
	}
	var configHome *string
	if h := ResolveCodexHome(getenv); h != "" && filepath.IsAbs(h) {
		configHome = proxysdk.StrPtr(h)
	}
	return proxysdk.RuntimeProbeResult{
		RuntimeID:    RuntimeID,
		DisplayName:  RuntimeDisplayName,
		Path:         path,
		Version:      version,
		ConfigHome:   configHome,
		ContentRoots: []proxysdk.RuntimeContentRoot{{Path: path, Mode: "file"}},
	}, nil
}

// PlanInstall returns the closed content-addressed managed installation recipe.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "tar.gz",
		EntryRelativePath: "bin/codex",
	}, params)
}
