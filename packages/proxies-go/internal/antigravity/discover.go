package antigravity

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	PluginID                  = "io.gian.antigravity"
	PluginName                = "Antigravity"
	PluginVersion             = "0.8.1"
	RuntimeID                 = "antigravity-acp"
	RuntimeDisplayName        = "Antigravity ACP Server"
	CLIAgentName              = "Antigravity ACP Server"
	LegacyAgentName           = "antigravity-acp"
	CLIMinVersion             = "1.5.9"
	DisableAutoUpdateEnv      = "AGY_CLI_DISABLE_AUTO_UPDATE"
	SetupURL                  = "https://antigravity.google/docs/ide/extensions/acp/"
	probeStartupTimeout       = 15 * time.Second
	probeGracefulStopDuration = 1 * time.Second
)

var strictSemverRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

// IsCLIBinary reports whether path points to the `agy` CLI executable.
func IsCLIBinary(path string) bool {
	base := filepath.Base(path)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(base, "agy.exe") || strings.EqualFold(base, "agy")
	}
	return base == "agy"
}

// ResolveCLIGeminiHome returns the OS user's ~/.gemini directory used by `agy`.
func ResolveCLIGeminiHome(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini")
}

func pairedHarness(server string) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(server))
	if err != nil || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("invalid Antigravity server directory")
	}
	for _, name := range []string{"localharness_external", "localharness"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		path, err := filepath.EvalSymlinks(filepath.Join(dir, name))
		if err != nil || filepath.Dir(path) != dir {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			if !proxysdk.IsExecutableFile(path) {
				return "", fmt.Errorf("Antigravity harness is not executable")
			}
			return path, nil
		}
	}
	return "", fmt.Errorf("Antigravity server requires a sibling localharness")
}

func legacyGeminiHome(home, agent, gemini string) (string, error) {
	if agent != "" {
		gemini = agent
	}
	if gemini == "~" || strings.HasPrefix(gemini, "~/") {
		gemini = filepath.Join(home, gemini[1:])
	}
	if gemini != "" && (!filepath.IsAbs(gemini) || strings.ContainsRune(gemini, 0)) {
		return "", fmt.Errorf("Gemini home must be absolute or start with ~/")
	}
	return gemini, nil
}

// ResolveBinary selects the antigravity binary path from CLI flags, env, or
// auto-discovered local installs.
func ResolveBinary(args map[string]string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if p := strings.TrimSpace(args["antigravity-bin"]); p != "" {
		return p
	}
	if p := strings.TrimSpace(getenv(proxysdk.RuntimeBinEnv)); p != "" {
		return p
	}
	if p := strings.TrimSpace(getenv("ANTIGRAVITY_BIN")); p != "" {
		return p
	}
	if res, err := Discover(context.Background(), getenv); err == nil && len(res.Candidates) > 0 {
		return res.Candidates[0].Path
	}
	return ""
}

// Discover searches ~/.local/bin, PATH, and standard macOS/Linux system bin
// directories for `agy` CLI candidates.
func Discover(_ context.Context, getenv func(string) string) (proxysdk.RuntimeDiscoverResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		home, _ = os.UserHomeDir()
	}

	var dirs []string
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".volta", "bin"),
		)
	}
	for _, entry := range filepath.SplitList(getenv("PATH")) {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			dirs = append(dirs, entry)
		}
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")

	names := []string{"agy", "agy_acp_server.par"}
	if runtime.GOOS == "windows" {
		names = []string{"agy.exe", "agy_acp_server.exe", "agy_acp_server.par"}
	}

	seen := make(map[string]struct{})
	candidates := []proxysdk.RuntimeCandidate{}
search:
	for _, name := range names {
		for _, dir := range dirs {
			absDir, err := filepath.Abs(dir)
			if err != nil {
				continue
			}
			full := filepath.Join(absDir, name)
			if _, dup := seen[full]; dup {
				continue
			}
			if !proxysdk.IsExecutableFile(full) {
				continue
			}
			if !IsCLIBinary(full) {
				if _, err := pairedHarness(full); err != nil {
					continue
				}
			}
			seen[full] = struct{}{}
			src := "path"
			if home != "" && absDir == filepath.Join(home, ".local", "bin") {
				src = "official-user"
			} else if absDir == "/opt/homebrew/bin" || absDir == "/usr/local/bin" {
				src = "official-system"
			}
			candidates = append(candidates, proxysdk.RuntimeCandidate{
				Path:   full,
				Source: src,
				Label:  RuntimeDisplayName,
			})
			if len(candidates) >= proxysdk.MaxRuntimeCandidates {
				break search
			}
		}
	}

	return proxysdk.RuntimeDiscoverResult{
		Candidates: candidates,
		SetupActions: []proxysdk.RuntimeSetupAction{
			{
				ID:    "docs",
				Kind:  "open_url",
				Label: "Install the agy CLI (Antigravity ACP)",
				URL:   SetupURL,
			},
			{
				ID:    "pick-server",
				Kind:  "select_file",
				Label: "Choose the agy CLI or an extracted ACP server",
			},
		},
	}, nil
}

// Probe validates the binary via a real bounded ACP initialize handshake
// (never `--version`), enforcing agentInfo.name and agy >= 1.5.9.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, proxysdk.ErrConfigValueInvalid("Antigravity runtime path must be absolute.")
	}
	if !proxysdk.IsExecutableFile(path) {
		return proxysdk.RuntimeProbeResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity runtime binary is not executable.", false)
	}
	cli := IsCLIBinary(path)
	if getenv == nil {
		getenv = os.Getenv
	}
	roots := []proxysdk.RuntimeContentRoot{{Path: path, Mode: "file"}}
	cfgHome := ResolveCLIGeminiHome(getenv)
	var env []string
	if !cli {
		harness, err := pairedHarness(path)
		if err != nil {
			return proxysdk.RuntimeProbeResult{}, err
		}
		roots = append(roots, proxysdk.RuntimeContentRoot{Path: harness, Mode: "file"})
		override, err := legacyGeminiHome(filepath.Dir(cfgHome), getenv(proxysdk.AgentHomeEnv), getenv("GEMINI_HOME"))
		if err != nil {
			return proxysdk.RuntimeProbeResult{}, err
		}
		if override != "" {
			cfgHome = override
		}
		env = proxysdk.EnvSlice(os.Environ(), map[string]*string{
			proxysdk.AgentHomeEnv: nil,
			"GEMINI_HOME":         proxysdk.StrPtr(override),
		})
	}
	client := NewACPClient(ACPClientOptions{
		Env:            env,
		BinaryPath:     path,
		CWD:            filepath.Dir(path),
		StartupTimeout: probeStartupTimeout,
		GracefulStop:   probeGracefulStopDuration,
	})
	defer func() { _ = client.Stop() }()

	initResp, err := client.EnsureStarted(ctx)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	expectedName := LegacyAgentName
	if cli {
		expectedName = CLIAgentName
	}
	if initResp.AgentInfo == nil || initResp.AgentInfo.Name != expectedName {
		actual := ""
		if initResp.AgentInfo != nil {
			actual = initResp.AgentInfo.Name
		}
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("Antigravity ACP initialize reported agentInfo.name %q; expected %q", actual, expectedName)
	}
	ver := initResp.AgentInfo.Version
	if !strictSemverRe.MatchString(ver) {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("Antigravity ACP initialize did not report a SemVer agentInfo.version")
	}
	if cli && !atLeastSemver(ver, CLIMinVersion) {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("agy %s is too old for Gian: agy acp needs agy %s or later", ver, CLIMinVersion)
	}
	return proxysdk.RuntimeProbeResult{
		RuntimeID:    RuntimeID,
		DisplayName:  RuntimeDisplayName,
		Path:         path,
		Version:      ver,
		ConfigHome:   proxysdk.StrPtr(cfgHome),
		ContentRoots: roots,
	}, nil
}

// PlanInstall returns the closed content-addressed managed installation recipe.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "tar.gz",
		EntryRelativePath: "agy",
	}, params)
}

func atLeastSemver(version, floor string) bool {
	a, aPre, okA := parseSemverCore(version)
	b, bPre, okB := parseSemverCore(floor)
	if !okA || !okB {
		return false
	}
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return !aPre || bPre
}

func parseSemverCore(v string) ([3]int, bool, bool) {
	var out [3]int
	m := strictSemverRe.FindStringSubmatch(v)
	if len(m) < 4 {
		return out, false, false
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return out, false, false
		}
		out[i] = n
	}
	pre := strings.Contains(strings.SplitN(v, "+", 2)[0], "-")
	return out, pre, true
}
