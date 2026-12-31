package kimi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	PluginID           = "kimi"
	PluginName         = "Kimi Code"
	PluginVersion      = "0.8.3"
	RuntimeID          = "kimi"
	ManagedKimiVersion = "2.12.0"
	MinKimiVersion     = "2.7.1"
	MaxKimiMajor       = 3
	SetupURL           = "https://code.kimi.com/kimi-code/install.sh"
)

// SupportedKimiVersions lists the compatibility baselines, not a runtime allowlist.
// AssertSupportedVersion accepts any Kimi Code SemVer in [2.7.1, 3.0.0) so minor/patch
// CLI updates (2.10.1+, 2.11.x) do not break proxy startup.
var SupportedKimiVersions = []string{"2.7.1", "2.7.2", "2.8.1", "2.9.1", "2.10.0", "2.10.1", "2.10.2", "2.11.0", "2.11.1", ManagedKimiVersion}

var (
	semverRe       = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?\b`)
	strictSemverRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
)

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

// ResolveKimiCodeHome returns GIAN_AGENT_HOME -> KIMI_CODE_HOME -> ~/.kimi-code.
func ResolveKimiCodeHome(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if ah := getenv(proxysdk.AgentHomeEnv); ah != "" && filepath.IsAbs(ah) {
		return ah
	}
	if kh := getenv("KIMI_CODE_HOME"); kh != "" && filepath.IsAbs(kh) {
		return kh
	}
	return filepath.Join(userHomeDir(getenv), ".kimi-code")
}

// ApplyAgentHome binds GIAN_AGENT_HOME to KIMI_CODE_HOME in the current process.
func ApplyAgentHome() {
	if ah := os.Getenv(proxysdk.AgentHomeEnv); ah != "" && filepath.IsAbs(ah) {
		_ = os.Setenv("KIMI_CODE_HOME", ah)
	}
}

// ChildEnv builds the environment for every kimi child process.
func ChildEnv(base []string, getenv func(string) string) []string {
	if base == nil {
		base = os.Environ()
	}
	return proxysdk.EnvSlice(base, map[string]*string{
		"KIMI_CODE_HOME":           proxysdk.StrPtr(ResolveKimiCodeHome(getenv)),
		"KIMI_CODE_NO_AUTO_UPDATE": proxysdk.StrPtr("1"),
	})
}

// ResolveBinary resolves the kimi binary path from CLI args or environment.
func ResolveBinary(args map[string]string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(args["kimi-bin"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv(proxysdk.RuntimeBinEnv)); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("KIMI_BIN")); v != "" {
		return v
	}
	return ""
}

// ParseKimiVersion extracts the first semantic version from `kimi --version`.
func ParseKimiVersion(text string) string {
	return semverRe.FindString(text)
}

// IsSupportedKimiVersion reports whether version is a valid SemVer in [2.7.1, 3.0.0).
func IsSupportedKimiVersion(version string) bool {
	core, pre, ok := parseKimiSemver(version)
	if !ok {
		return false
	}
	if core[0] >= MaxKimiMajor {
		return false
	}
	floor, floorPre, okFloor := parseKimiSemver(MinKimiVersion)
	if !okFloor {
		return false
	}
	for i := 0; i < 3; i++ {
		if core[i] != floor[i] {
			return core[i] > floor[i]
		}
	}
	return !pre || floorPre
}

func parseKimiSemver(v string) ([3]int, bool, bool) {
	var out [3]int
	m := strictSemverRe.FindStringSubmatch(strings.TrimSpace(v))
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

// AssertSupportedVersion verifies version is within the supported Kimi Code SemVer range [2.7.1, 3.0.0).
func AssertSupportedVersion(version string) error {
	if IsSupportedKimiVersion(version) {
		return nil
	}
	msg := fmt.Sprintf(
		"Kimi Code %s is not supported by this Proxy. Use Kimi Code >= %s and < %d.0.0 (the managed Runtime is %s); other major versions speak a different local server protocol.",
		version,
		MinKimiVersion,
		MaxKimiMajor,
		ManagedKimiVersion,
	)
	return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, msg, false, map[string]any{
		"version":           version,
		"supportedRange":    fmt.Sprintf(">=%s <%d.0.0", MinKimiVersion, MaxKimiMajor),
		"supportedVersions": SupportedKimiVersions,
	})
}

// Discover implements gian.proxy/2.2 runtime.discover for Kimi Code.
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

	add(filepath.Join(ResolveKimiCodeHome(getenv), "bin", "kimi"), "official-user")
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if abs, err := filepath.Abs(filepath.Join(dir, "kimi")); err == nil {
			add(abs, "path")
		}
	}
	if home != "" {
		add(filepath.Join(home, ".local", "bin", "kimi"), "official-user")
	}
	add("/opt/homebrew/bin/kimi", "official-system")
	add("/usr/local/bin/kimi", "official-system")

	return proxysdk.RuntimeDiscoverResult{
		Candidates: candidates,
		SetupActions: []proxysdk.RuntimeSetupAction{
			{ID: "docs", Kind: "open_url", Label: "Install Kimi Code", URL: SetupURL},
			{ID: "pick-binary", Kind: "select_file", Label: "Choose Kimi binary"},
		},
	}, nil
}

// Probe implements gian.proxy/2.2 runtime.probe for Kimi Code.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, errors.New("Kimi runtime path must be absolute.")
	}
	if !proxysdk.IsExecutableFile(path) {
		return proxysdk.RuntimeProbeResult{}, errors.New("Selected Kimi binary is missing or not executable.")
	}
	res, err := proxysdk.RunBoundedCommand(ctx, path, []string{"--version"}, "", ChildEnv(os.Environ(), getenv), 8*time.Second, 64*1024)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	version := ParseKimiVersion(res.Stdout + "\n" + res.Stderr)
	if version == "" {
		return proxysdk.RuntimeProbeResult{}, errors.New("`kimi --version` did not report a semantic version")
	}
	if err := AssertSupportedVersion(version); err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	cfgHome := ResolveKimiCodeHome(getenv)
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

// PlanInstall implements gian.proxy/2.2 runtime.install.plan for Kimi Code.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "tar.gz",
		EntryRelativePath: "kimi",
	}, params)
}
