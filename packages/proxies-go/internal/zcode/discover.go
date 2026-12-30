package zcode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const zcodeSetupURL = "https://github.com/zai-org/ZCode"

var (
	semverRe = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?\b`)
	sha64Re  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Readiness issues matching packages/proxies/zcode-proxy/src/runtime/discover.ts.
var (
	CLIConfigReadinessIssue = proxysdk.RuntimeReadinessIssue{
		Code: "zcode_cli_config_missing",
		Message: "ZCode model configuration is missing. Configure a provider via v2/provider_config.json, " +
			"ZCODE_PERSONAL_PROVIDER_CONFIG_FILE, OPENAI_API_KEY, or the ZCode CLI, then retry. " +
			"Gian does not create or modify provider credentials.",
		Repairable: true,
	}
	BuiltinProviderConfigReadinessIssue = proxysdk.RuntimeReadinessIssue{
		Code: "zcode_builtin_provider_config_missing",
		Message: "ZCode builtin provider config (zcode-builtin.json) is not reachable from the CLI " +
			"entry's own lookup paths, so a standalone-spawned app-server exits at startup. " +
			"Reinstall the certified ZCode CLI Runtime package, including its provider directory.",
		Repairable: true,
	}
	SourceReadinessIssue = proxysdk.RuntimeReadinessIssue{
		Code:       "zcode_runtime_source_mismatch",
		Message:    "ZCode CLI Runtime does not match this Proxy's pinned Git source. Install the matching Runtime from Gian.",
		Repairable: true,
	}
)

// BuiltinProviderConfigCandidates mirrors `resolveBundledZCodeBuiltinProviderConfig`
// in zcode.cjs: next to the entry (`provider/zcode-builtin.json`), then five
// levels up plus `config/provider/zcode-builtin.json`.
func BuiltinProviderConfigCandidates(entryPath string) [2]string {
	abs, err := filepath.Abs(entryPath)
	if err != nil {
		abs = entryPath
	}
	dir := filepath.Dir(abs)
	return [2]string{
		filepath.Join(dir, "provider", "zcode-builtin.json"),
		filepath.Clean(filepath.Join(dir, "..", "..", "..", "..", "..", "config", "provider", "zcode-builtin.json")),
	}
}

// LocateBuiltinProviderConfig returns the first existing builtin provider config file, or "".
func LocateBuiltinProviderConfig(entryPath string) string {
	for _, candidate := range BuiltinProviderConfigCandidates(entryPath) {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func userHomeDir(getenv func(string) string) string {
	if getenv != nil {
		if h := strings.TrimSpace(getenv("HOME")); h != "" && filepath.IsAbs(h) {
			return filepath.Clean(h)
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "/"
}

// Discover returns ZCode's runtime discovery payload. Managed installations
// are resolved by the Host; floating PATH binaries are never silently substituted.
func Discover(_ context.Context, _ func(string) string) (proxysdk.RuntimeDiscoverResult, error) {
	return proxysdk.RuntimeDiscoverResult{
		Candidates: []proxysdk.RuntimeCandidate{},
		SetupActions: []proxysdk.RuntimeSetupAction{
			{ID: "docs", Kind: "open_url", Label: "ZCode CLI source", URL: zcodeSetupURL},
			{ID: "pick-binary", Kind: "select_file", Label: "Choose certified ZCode CLI entry"},
		},
	}, nil
}

// Probe validates a ZCode CLI entry (`zcode.cjs`), runs `<node> <path> --version`,
// verifies builtin provider config, pinned source provenance, and CLI config
// readiness, and returns a RuntimeProbeResult.
func Probe(ctx context.Context, path string, getenv func(string) string) (proxysdk.RuntimeProbeResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if path == "" || !filepath.IsAbs(path) {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("ZCode runtime path must be absolute.")
	}
	if !proxysdk.IsExecutableFile(path) {
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return proxysdk.RuntimeProbeResult{}, runtimeNotFoundError(fmt.Sprintf("ZCode runtime path %q does not exist.", path))
			}
			return proxysdk.RuntimeProbeResult{}, runtimeUnhealthyError(fmt.Sprintf("Cannot access ZCode runtime path %q: %v", path, err))
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return proxysdk.RuntimeProbeResult{}, runtimeUnhealthyError(fmt.Sprintf("ZCode runtime path %q is not a regular file.", path))
		}
		// Match TS access(path, X_OK) requirement for non-JS or strict entries.
		if !isNodeScript(path) {
			return proxysdk.RuntimeProbeResult{}, runtimeUnhealthyError(fmt.Sprintf("ZCode runtime path %q is not executable.", path))
		}
	}

	bin := path
	args := []string{"--version"}
	if isNodeScript(path) {
		nodeBin, err := ResolveNodeBinary(getenv)
		if err != nil {
			return proxysdk.RuntimeProbeResult{}, err
		}
		bin = nodeBin
		args = []string{path, "--version"}
	}

	res, err := proxysdk.RunBoundedCommand(ctx, bin, args, "", os.Environ(), 10*time.Second, 256*1024)
	if err != nil {
		return proxysdk.RuntimeProbeResult{}, err
	}
	version := semverRe.FindString(res.Stdout + "\n" + res.Stderr)
	if version == "" {
		return proxysdk.RuntimeProbeResult{}, fmt.Errorf("`zcode --version` did not report a semantic version")
	}

	configHome := filepath.Join(userHomeDir(getenv), ".zcode")
	runtimeRoot := filepath.Clean(filepath.Join(filepath.Dir(path), ".."))
	readiness := RuntimeLayoutIssue(path, version)
	sourceMatches := readiness == nil
	if sourceMatches {
		skipOfficialLogin := strings.TrimSpace(getenv("ZCODE_SKIP_OFFICIAL_LOGIN")) == "1"
		hasOpenAIKey := strings.TrimSpace(getenv("OPENAI_API_KEY")) != ""
		configPaths := []string{
			filepath.Join(configHome, "v2", "provider_config.json"),
			filepath.Join(configHome, "cli", "config.json"),
		}
		if explicit := strings.TrimSpace(getenv("ZCODE_PERSONAL_PROVIDER_CONFIG_FILE")); explicit != "" {
			configPaths = append(configPaths, explicit)
		}
		if dataBaseDir := strings.TrimSpace(getenv("ZCODE_DATA_BASE_DIR")); dataBaseDir != "" {
			configPaths = append(configPaths,
				filepath.Join(dataBaseDir, ".zcode", "v2", "provider_config.json"),
				filepath.Join(dataBaseDir, ".zcode", "cli", "config.json"),
			)
		}
		configured := skipOfficialLogin || hasOpenAIKey
		if !configured {
			for _, cp := range configPaths {
				if info, err := os.Stat(cp); err == nil && info.Mode().IsRegular() {
					configured = true
					break
				}
			}
		}
		if !configured {
			issue := CLIConfigReadinessIssue
			readiness = &issue
		}
	}

	roots := []proxysdk.RuntimeContentRoot{{Path: path, Mode: "file"}}
	if sourceMatches {
		roots = []proxysdk.RuntimeContentRoot{{Path: runtimeRoot, Mode: "directory"}}
	}

	return proxysdk.RuntimeProbeResult{
		RuntimeID:      RuntimeID,
		DisplayName:    RuntimeDisplayName,
		Path:           path,
		Version:        version,
		ConfigHome:     &configHome,
		ContentRoots:   roots,
		ReadinessIssue: readiness,
	}, nil
}

// RuntimeLayoutIssue checks the same pinned layout at bootstrap and normal
// startup. Provider configuration is agent-specific and not a package defect.
func RuntimeLayoutIssue(path, version string) *proxysdk.RuntimeReadinessIssue {
	if LocateBuiltinProviderConfig(path) == "" {
		issue := BuiltinProviderConfigReadinessIssue
		return &issue
	}
	root := filepath.Dir(filepath.Dir(path))
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || !filepath.IsAbs(path) ||
		path != filepath.Join(filepath.Dir(root), CertifiedSource.EntryRelativePath) ||
		!checkCertifiedProvenance(root, version) {
		issue := SourceReadinessIssue
		return &issue
	}
	return nil
}

func checkCertifiedProvenance(runtimeRoot, version string) bool {
	if version != CertifiedSource.CLIVersion {
		return false
	}
	srcRaw, err := os.ReadFile(filepath.Join(runtimeRoot, "gian-source.json"))
	if err != nil {
		return false
	}
	var provMap map[string]any
	if err := json.Unmarshal(srcRaw, &provMap); err != nil {
		return false
	}
	expectedBytes, _ := json.Marshal(CertifiedSource)
	var expectedMap map[string]any
	_ = json.Unmarshal(expectedBytes, &expectedMap)
	if len(provMap) != len(expectedMap) {
		return false
	}
	for k, ev := range expectedMap {
		if provMap[k] != ev {
			return false
		}
	}

	intRaw, err := os.ReadFile(filepath.Join(runtimeRoot, "gian-integration.json"))
	if err != nil {
		return false
	}
	var integration struct {
		SchemaVersion              int    `json:"schemaVersion"`
		UpstreamEntrypointSHA256   string `json:"upstreamEntrypointSha256"`
		IntegratedEntrypointSHA256 string `json:"integratedEntrypointSha256"`
		CatalogProjectionSHA256    string `json:"catalogProjectionSha256"`
	}
	if err := json.Unmarshal(intRaw, &integration); err != nil {
		return false
	}
	return integration.SchemaVersion == CertifiedSource.IntegrationVersion &&
		integration.UpstreamEntrypointSHA256 == CertifiedSource.ProtocolEntrypointSHA256 &&
		sha64Re.MatchString(integration.IntegratedEntrypointSHA256) &&
		sha64Re.MatchString(integration.CatalogProjectionSHA256)
}

func isNodeScript(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".cjs") ||
		strings.HasSuffix(lower, ".mjs") ||
		strings.HasSuffix(lower, ".js")
}

// PlanInstall returns the certified managed installation plan for ZCode CLI.
func PlanInstall(_ context.Context, params proxysdk.RuntimeInstallPlanParams) (proxysdk.RuntimeInstallPlanResult, error) {
	if params.Version != CertifiedSource.CLIVersion || params.Platform != CertifiedSource.Platform {
		return proxysdk.RuntimeInstallPlanResult{}, fmt.Errorf("ZCode Runtime does not match this Proxy's pinned source version/platform.")
	}
	return proxysdk.PlanRuntimeInstall(proxysdk.RuntimeInstallRecipe{
		RuntimeID:         RuntimeID,
		Kind:              "managed",
		Format:            "tar.gz",
		EntryRelativePath: CertifiedSource.EntryRelativePath,
	}, params)
}
