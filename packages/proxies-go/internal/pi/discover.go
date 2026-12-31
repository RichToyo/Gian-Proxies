package pi

import (
	"bytes"
	"context"
	"encoding/json"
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
	PluginVersion = "0.1.1"
	piAuthHint    = "No Pi provider credentials found. Run `pi` to sign in or configure a provider API key, then retry."
)

type piAuthState int

const (
	piAuthUnknown piAuthState = iota
	piAuthSignedOut
	piAuthSignedIn
)

var piProviderAuthEnvVars = []string{
	"PI_API_KEY",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_OAUTH_TOKEN",
	"OPENAI_API_KEY",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"OPENROUTER_API_KEY",
	"XAI_API_KEY",
	"GROQ_API_KEY",
	"CEREBRAS_API_KEY",
	"MISTRAL_API_KEY",
	"DEEPSEEK_API_KEY",
	"AZURE_OPENAI_API_KEY",
	"AWS_BEARER_TOKEN_BEDROCK",
	"ZAI_API_KEY",
	"MINIMAX_API_KEY",
	"KIMI_API_KEY",
	"AI_GATEWAY_API_KEY",
	"COPILOT_GITHUB_TOKEN",
}

var piCredentialValueKeys = []string{
	"key",
	"apiKey",
	"api_key",
	"access",
	"accessToken",
	"access_token",
	"refresh",
	"refreshToken",
	"refresh_token",
	"token",
}

const maxPiAuthConfigBytes = 256 * 1024

func piConfigHome(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	userHome := strings.TrimSpace(getenv("HOME"))
	if dir := strings.TrimSpace(getenv("PI_CODING_AGENT_DIR")); dir != "" {
		if dir == "~" && userHome != "" {
			return filepath.Clean(userHome)
		}
		if strings.HasPrefix(dir, "~/") && userHome != "" {
			return filepath.Join(userHome, dir[2:])
		}
		return filepath.Clean(dir)
	}
	if dir := strings.TrimSpace(getenv(sdk.AgentHomeEnv)); dir != "" && filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	if userHome != "" {
		return filepath.Join(userHome, ".pi", "agent")
	}
	return ""
}

func hasPiCredentialFields(obj map[string]any) bool {
	for _, k := range piCredentialValueKeys {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// detectPiAuthState performs an offline, non-blocking check of Pi provider
// environment variables and local auth/model config files without exposing any
// credential values. Unreadable or malformed files resolve to piAuthUnknown
// rather than falsely reporting signed-out.
func detectPiAuthState(configHome string, getenv func(string) string) piAuthState {
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, key := range piProviderAuthEnvVars {
		if strings.TrimSpace(getenv(key)) != "" {
			return piAuthSignedIn
		}
	}
	if strings.TrimSpace(configHome) == "" {
		return piAuthUnknown
	}

	authState := inspectPiAuthFile(filepath.Join(configHome, "auth.json"))
	if authState == piAuthSignedIn {
		return piAuthSignedIn
	}
	modelsState := inspectPiModelsFile(filepath.Join(configHome, "models.json"))
	if modelsState == piAuthSignedIn {
		return piAuthSignedIn
	}
	if authState == piAuthUnknown || modelsState == piAuthUnknown {
		return piAuthUnknown
	}
	return piAuthSignedOut
}

func inspectPiAuthFile(path string) piAuthState {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return piAuthSignedOut
		}
		return piAuthUnknown
	}
	if !info.Mode().IsRegular() || info.Size() > maxPiAuthConfigBytes {
		return piAuthUnknown
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return piAuthUnknown
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return piAuthSignedOut
	}
	var entries map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		return piAuthUnknown
	}
	for _, v := range entries {
		switch cred := v.(type) {
		case string:
			if strings.TrimSpace(cred) != "" {
				return piAuthSignedIn
			}
		case map[string]any:
			if hasPiCredentialFields(cred) {
				return piAuthSignedIn
			}
		}
	}
	return piAuthSignedOut
}

func inspectPiModelsFile(path string) piAuthState {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return piAuthSignedOut
		}
		return piAuthUnknown
	}
	if !info.Mode().IsRegular() || info.Size() > maxPiAuthConfigBytes {
		return piAuthUnknown
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return piAuthUnknown
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return piAuthSignedOut
	}
	var cfg struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return piAuthUnknown
	}
	for _, prov := range cfg.Providers {
		if apiKey, ok := prov["apiKey"].(string); ok && strings.TrimSpace(apiKey) != "" {
			return piAuthSignedIn
		}
		if baseURL, ok := prov["baseUrl"].(string); ok && strings.TrimSpace(baseURL) != "" {
			return piAuthSignedIn
		}
	}
	return piAuthSignedOut
}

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
	home := piConfigHome(os.Getenv)
	var configHome *string
	if home != "" {
		configHome = &home
	}
	var readiness *sdk.RuntimeReadinessIssue
	if detectPiAuthState(home, os.Getenv) == piAuthSignedOut {
		readiness = &sdk.RuntimeReadinessIssue{
			Code:       string(sdk.DomainRuntimeAuthRequired),
			Message:    piAuthHint,
			Repairable: true,
		}
	}
	result.RuntimeProbeResult = sdk.RuntimeProbeResult{
		RuntimeID:      "pi",
		DisplayName:    "Pi CLI",
		Path:           path,
		Version:        version,
		ConfigHome:     configHome,
		ContentRoots:   []sdk.RuntimeContentRoot{{Path: path, Mode: "file"}},
		ReadinessIssue: readiness,
	}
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
