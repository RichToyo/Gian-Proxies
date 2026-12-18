package dsh

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// PluginID matches Manifest v4 id for DeepSeek Harness.
	PluginID = "ai.deepseek.harness"
	// PluginName is the human-readable display name.
	PluginName = "DeepSeek Harness"
	// PluginVersion matches Manifest v4 pluginVersion for dsh-proxy.
	PluginVersion = "0.8.0"
	// RuntimeID matches Manifest v4 runtime.id.
	RuntimeID = "deepseek-harness"
	// NodeBinEnv overrides the Node.js executable used to launch JS runtimes.
	NodeBinEnv = "GIAN_NODE_BIN"
)

// Reason constants attached in DomainError.Details["reason"] for Node/CLI
// resolution failures.
const (
	ReasonRuntimeNotFound  = "RUNTIME_NOT_FOUND"
	ReasonRuntimeUnhealthy = "RUNTIME_UNHEALTHY"
)

// ResolveNodeBinary resolves the Node.js executable for launching JS-hosted
// DeepSeek Harness entrypoints (`@deepseek-ai/dsh` bin.js + `@gian/dsh-bridge`).
// Resolution order:
//  1. GIAN_NODE_BIN (must be an existing executable file)
//  2. Bundled `runtime/node` relative to the executable or GIAN_DSH_BRIDGE_PACKAGE_DIR
//  3. `node` on PATH (from getenv("PATH"))
//  4. Standard macOS/Linux user-manager and system Node paths (Volta, nvm, fnm,
//     asdf, mise, Homebrew, /usr/local/bin, /usr/bin) for GUI launches with a minimal PATH
//
// Returns an explicit actionable Gian domain error (RUNTIME_UNAVAILABLE with
// details.reason = RUNTIME_NOT_FOUND or RUNTIME_UNHEALTHY) if Node is missing
// or unusable.
func ResolveNodeBinary(getenv func(string) string) (string, error) {
	exePath, _ := os.Executable()
	return resolveNodeBinaryWithOptions(getenv, exePath, defaultSystemNodeCandidates())
}

func nodeExecutableName() string {
	if runtime.GOOS == "windows" {
		return "node.exe"
	}
	return "node"
}

func defaultSystemNodeCandidates() []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	return []string{"/opt/homebrew/bin/node", "/usr/local/bin/node", "/usr/bin/node"}
}

func resolveNodeBinaryWithOptions(getenv func(string) string, exePath string, systemCandidates []string) (string, error) {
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

	nodeName := nodeExecutableName()

	// 2. Bundled runtime/node relative to executable or GIAN_DSH_BRIDGE_PACKAGE_DIR.
	if bundled := findBundledNode(exePath, strings.TrimSpace(getenv("GIAN_DSH_BRIDGE_PACKAGE_DIR")), nodeName); bundled != "" {
		return bundled, nil
	}

	// 3. Search PATH from getenv.
	if found := findNodeOnPath(getenv("PATH"), nodeName); found != "" {
		return found, nil
	}

	// 4. Standard macOS/Linux user-manager paths and system fallback paths.
	if runtime.GOOS != "windows" {
		home := userHomeDir(getenv)
		if home != "" {
			if found := findUserManagerNode(home, getenv, nodeName); found != "" {
				return found, nil
			}
		}
		for _, candidate := range systemCandidates {
			if abs, err := filepath.Abs(candidate); err == nil && proxysdk.IsExecutableFile(abs) {
				return abs, nil
			}
		}
	}

	return "", runtimeNotFoundError(
		fmt.Sprintf("Node.js runtime not found. Set %s to an executable node binary or ensure `node` is on PATH.", NodeBinEnv),
	)
}

func findBundledNode(exePath, bridgeDir, nodeName string) string {
	var baseDirs []string
	if strings.TrimSpace(exePath) != "" {
		if absExe, err := filepath.Abs(exePath); err == nil {
			exeDir := filepath.Dir(absExe)
			baseDirs = append(baseDirs, exeDir)
			if parent := filepath.Dir(exeDir); parent != exeDir {
				baseDirs = append(baseDirs, parent)
			}
		}
	}
	if bridgeDir != "" {
		if absBridge, err := filepath.Abs(bridgeDir); err == nil {
			baseDirs = append(baseDirs, absBridge)
			if parent := filepath.Dir(absBridge); parent != absBridge {
				baseDirs = append(baseDirs, parent)
			}
		}
	}

	seen := make(map[string]struct{}, len(baseDirs)*2)
	for _, base := range baseDirs {
		for _, candidate := range []string{
			filepath.Join(base, "runtime", nodeName),
			filepath.Join(base, "runtime", "bin", nodeName),
		} {
			if _, dup := seen[candidate]; dup {
				continue
			}
			seen[candidate] = struct{}{}
			if proxysdk.IsExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func findNodeOnPath(pathEnv, nodeName string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		candidate, err := filepath.Abs(filepath.Join(dir, nodeName))
		if err != nil {
			continue
		}
		if proxysdk.IsExecutableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func findUserManagerNode(home string, getenv func(string) string, nodeName string) string {
	directCandidates := []string{
		filepath.Join(home, ".volta", "bin", nodeName),
		filepath.Join(home, ".asdf", "shims", nodeName),
		filepath.Join(home, ".local", "share", "mise", "shims", nodeName),
		filepath.Join(home, ".nvm", "current", "bin", nodeName),
		filepath.Join(home, ".fnm", "current", "bin", nodeName),
		filepath.Join(home, ".fnm", "aliases", "default", "bin", nodeName),
		filepath.Join(home, "Library", "Application Support", "fnm", "aliases", "default", "bin", nodeName),
		filepath.Join(home, ".local", "share", "fnm", "aliases", "default", "bin", nodeName),
	}
	if nvmDir := strings.TrimSpace(getenv("NVM_DIR")); nvmDir != "" {
		if abs, err := filepath.Abs(nvmDir); err == nil {
			directCandidates = append(directCandidates, filepath.Join(abs, "current", "bin", nodeName))
		}
	}
	if fnmDir := strings.TrimSpace(getenv("FNM_DIR")); fnmDir != "" {
		if abs, err := filepath.Abs(fnmDir); err == nil {
			directCandidates = append(directCandidates,
				filepath.Join(abs, "current", "bin", nodeName),
				filepath.Join(abs, "aliases", "default", "bin", nodeName),
			)
		}
	}
	for _, candidate := range directCandidates {
		if proxysdk.IsExecutableFile(candidate) {
			return candidate
		}
	}

	// Versioned directory lookups (pick highest semver version).
	versionRoots := []struct {
		dir    string
		suffix []string
	}{
		{filepath.Join(home, ".nvm", "versions", "node"), []string{"bin", nodeName}},
		{filepath.Join(home, ".fnm", "node-versions"), []string{"installation", "bin", nodeName}},
		{filepath.Join(home, "Library", "Application Support", "fnm", "node-versions"), []string{"installation", "bin", nodeName}},
		{filepath.Join(home, ".local", "share", "fnm", "node-versions"), []string{"installation", "bin", nodeName}},
		{filepath.Join(home, ".local", "share", "mise", "installs", "node"), []string{"bin", nodeName}},
	}
	if nvmDir := strings.TrimSpace(getenv("NVM_DIR")); nvmDir != "" {
		if abs, err := filepath.Abs(nvmDir); err == nil {
			versionRoots = append(versionRoots, struct {
				dir    string
				suffix []string
			}{filepath.Join(abs, "versions", "node"), []string{"bin", nodeName}})
		}
	}
	if fnmDir := strings.TrimSpace(getenv("FNM_DIR")); fnmDir != "" {
		if abs, err := filepath.Abs(fnmDir); err == nil {
			versionRoots = append(versionRoots, struct {
				dir    string
				suffix []string
			}{filepath.Join(abs, "node-versions"), []string{"installation", "bin", nodeName}})
		}
	}

	for _, root := range versionRoots {
		if found := findNewestVersionedBinary(root.dir, root.suffix...); found != "" {
			return found
		}
	}
	return ""
}

func findNewestVersionedBinary(rootDir string, relParts ...string) string {
	entries, err := os.ReadDir(rootDir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Name() == "" {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Slice(names, func(i, j int) bool {
		return compareVersionNamesDesc(names[i], names[j])
	})
	for _, name := range names {
		parts := append([]string{rootDir, name}, relParts...)
		candidate := filepath.Join(parts...)
		if proxysdk.IsExecutableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func compareVersionNamesDesc(a, b string) bool {
	pa, oka := parseSemverTuple(a)
	pb, okb := parseSemverTuple(b)
	if oka && okb {
		for i := 0; i < 3; i++ {
			if pa[i] != pb[i] {
				return pa[i] > pb[i]
			}
		}
	} else if oka != okb {
		return oka
	}
	return a > b
}

func parseSemverTuple(name string) ([3]int, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(name), "v")
	if idx := strings.IndexAny(trimmed, "-+"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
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

func isJSScriptPath(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".js") ||
		strings.HasSuffix(lower, ".mjs") ||
		strings.HasSuffix(lower, ".cjs")
}
