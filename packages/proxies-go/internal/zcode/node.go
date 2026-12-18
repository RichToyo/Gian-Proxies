package zcode

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// PluginID matches Manifest v4 id for ZCode.
	PluginID = "com.zhipu.zcode"
	// PluginName is the human-readable display name.
	PluginName = "ZCode"
	// PluginVersion matches Manifest v4 pluginVersion for zcode-proxy.
	PluginVersion = "0.8.0"
	// RuntimeID matches Manifest v4 runtime.id.
	RuntimeID = "zcode"
	// RuntimeDisplayName matches Manifest v4 runtime.displayName.
	RuntimeDisplayName = "ZCode Runtime"
	// InnerProtocolName and InnerProtocolVersion match ZCode Protocol v1.
	InnerProtocolName    = "ZCode Protocol"
	InnerProtocolVersion = 1
	// NodeBinEnv overrides the Node.js binary used to spawn zcode.cjs.
	NodeBinEnv = "GIAN_NODE_BIN"
)

// Reason constants carried in DomainError.Details["reason"] for Node/CLI
// resolution failures.
const (
	ReasonRuntimeNotFound  = "RUNTIME_NOT_FOUND"
	ReasonRuntimeUnhealthy = "RUNTIME_UNHEALTHY"
)

// PinnedSource mirrors packages/proxies/zcode-proxy/src/runtime/source.json.
type PinnedSource struct {
	SchemaVersion            int    `json:"schemaVersion"`
	IntegrationVersion       int    `json:"integrationVersion"`
	ProtocolEntrypointSHA256 string `json:"protocolEntrypointSha256"`
	Repository               string `json:"repository"`
	Commit                   string `json:"commit"`
	CLIVersion               string `json:"cliVersion"`
	NodeVersion              string `json:"nodeVersion"`
	PnpmVersion              string `json:"pnpmVersion"`
	LockfileSHA256           string `json:"lockfileSha256"`
	Platform                 string `json:"platform"`
	EntryRelativePath        string `json:"entryRelativePath"`
}

// CertifiedSource is the pinned ZCode CLI source provenance.
var CertifiedSource = PinnedSource{
	SchemaVersion:            1,
	IntegrationVersion:       1,
	ProtocolEntrypointSHA256: "6a839384466c308d3442821ca38993b48491f5f1036a158464a6da52f4c08eef",
	Repository:               "https://github.com/zai-org/ZCode.git",
	Commit:                   "82a618d43999f50b22115cfba5d602ec2c6b9e8b",
	CLIVersion:               "0.18.4",
	NodeVersion:              "24.14.0",
	PnpmVersion:              "10.33.2",
	LockfileSHA256:           "8b5308e01bbc9f73a3cac898dbab573592e7042f48968422e51262e7ac4b8977",
	Platform:                 "darwin-arm64",
	EntryRelativePath:        "zcode/agent/zcode.cjs",
}

// CapabilitiesFor builds the exact advertised capability map for ZCode.
func CapabilitiesFor(interaction bool, protocolVersion string) map[string]int {
	caps := map[string]int{
		proxysdk.CapInputLocalFile:           1,
		proxysdk.CapInputLocalImage:          1,
		proxysdk.CapInputSkill:               1,
		proxysdk.CapCatalogResolve:           1,
		proxysdk.CapSessionNativeList:        1,
		proxysdk.CapSessionReplay:            1,
		proxysdk.CapSessionRename:            1,
		proxysdk.CapSessionFork:              1,
		proxysdk.CapSessionForkAtTurn:        1,
		proxysdk.CapTurnSteer:                1,
		proxysdk.CapEventReasoning:           1,
		proxysdk.CapEventPlan:                1,
		proxysdk.CapEventDiff:                1,
		proxysdk.CapEventUsage:               1,
		proxysdk.CapIntegrationMCPStreamable: 1,
	}
	if interaction {
		caps[proxysdk.CapInteraction] = 1
	}
	if protocolVersion != proxysdk.ProtocolV21 {
		caps[proxysdk.CapRuntimeDiscover] = 1
		caps[proxysdk.CapRuntimeProbe] = 1
	}
	if protocolVersion == proxysdk.ProtocolV23 {
		caps[proxysdk.CapCustomizationList] = 1
	}
	return caps
}

// ResolveNodeBinary resolves the Node.js executable for launching `zcode.cjs`.
// Supports GIAN_NODE_BIN override with exec.LookPath("node") and standard POSIX
// tool directory fallback. Returns an explicit actionable Gian domain error
// (RUNTIME_UNAVAILABLE with details.reason = RUNTIME_NOT_FOUND or
// RUNTIME_UNHEALTHY) when Node is missing or unusable.
func ResolveNodeBinary(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if configured := strings.TrimSpace(getenv(NodeBinEnv)); configured != "" {
		abs, err := filepath.Abs(configured)
		if err != nil {
			return "", runtimeUnhealthyError(fmt.Sprintf("Invalid %s path %q: %v", NodeBinEnv, configured, err))
		}
		info, err := os.Stat(abs)
		if err != nil {
			if os.IsNotExist(err) {
				return "", runtimeNotFoundError(fmt.Sprintf("%s points to %q, which does not exist. Install Node.js or update %s.", NodeBinEnv, abs, NodeBinEnv))
			}
			return "", runtimeUnhealthyError(fmt.Sprintf("%s points to %q, which cannot be accessed: %v", NodeBinEnv, abs, err))
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return "", runtimeUnhealthyError(fmt.Sprintf("%s points to %q, which is not a regular executable file.", NodeBinEnv, abs))
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			return "", runtimeUnhealthyError(fmt.Sprintf("%s points to %q, which is not executable.", NodeBinEnv, abs))
		}
		return abs, nil
	}

	if found, err := exec.LookPath("node"); err == nil && found != "" {
		if abs, aerr := filepath.Abs(found); aerr == nil && proxysdk.IsExecutableFile(abs) {
			return abs, nil
		}
	}

	if runtime.GOOS != "windows" {
		for _, candidate := range []string{"/opt/homebrew/bin/node", "/usr/local/bin/node", "/usr/bin/node"} {
			if proxysdk.IsExecutableFile(candidate) {
				return candidate, nil
			}
		}
	}

	return "", runtimeNotFoundError(
		fmt.Sprintf("Node.js runtime not found. Set %s to an executable node binary or ensure `node` is on PATH.", NodeBinEnv),
	)
}

func runtimeNotFoundError(msg string) *proxysdk.DomainError {
	return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, msg, false, map[string]any{
		"reason": ReasonRuntimeNotFound,
	})
}

func runtimeUnhealthyError(msg string) *proxysdk.DomainError {
	return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, msg, false, map[string]any{
		"reason": ReasonRuntimeUnhealthy,
	})
}
