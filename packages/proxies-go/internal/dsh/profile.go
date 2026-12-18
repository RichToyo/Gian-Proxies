package dsh

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	bridgePackageName   = "@gian/dsh-bridge"
	profileManifestName = "gian-dsh-profile"
	// LaunchPatchName is the `--patch` overlay written inside each binding-scoped
	// profile directory on every launch.
	LaunchPatchName = "gian-launch.patch.yml"
)

var (
	profileBundles     = []string{"@deepseek-ai/dsh-base", "@gian/dsh-bridge"}
	profileNamePattern = regexp.MustCompile(`^gian-[0-9a-f]{16}$`)
)

// LaunchPatch disables DeepSeek official session-log upload for every DSH
// instance launched by Gian. Applied via `dsh --patch` above
// `$DSH_HOME/cordis.patch.yml`.
const LaunchPatch = "# Written by the Gian DSH Proxy on every launch; edits are overwritten.\n" +
	"# Gian disables the DeepSeek Session-log upload (dsh_session_log) for every\n" +
	"# DSH it launches. Applied with `dsh --patch`, above $DSH_HOME/cordis.patch.yml.\n" +
	"- id: session-log-deepseek\n" +
	"  disabled: true\n"

// EnsureProfileResult reports the binding-scoped profile paths and any repairs
// performed before spawning DSH.
type EnsureProfileResult struct {
	ProfileName      string
	ProfileDir       string
	BridgePackageDir string
	LaunchPatchPath  string
	Actions          []string
}

func identityPath(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return trimmed
	}
	return abs
}

// DSHHome resolves the DSH home served by this Proxy:
//  1. GIAN_AGENT_HOME (when set and absolute)
//  2. DSH_HOME
//  3. ~/.dsh
func DSHHome(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if agentHome := strings.TrimSpace(getenv(proxysdk.AgentHomeEnv)); agentHome != "" && filepath.IsAbs(agentHome) {
		return filepath.Clean(agentHome)
	}
	if configured := strings.TrimSpace(getenv("DSH_HOME")); configured != "" {
		if abs, err := filepath.Abs(configured); err == nil {
			return abs
		}
		return filepath.Clean(configured)
	}
	return filepath.Join(userHomeDir(getenv), ".dsh")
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

// GianProfileName derives the deterministic binding-scoped profile directory
// name (`gian-<sha256[:16]>`) matching packages/proxies/dsh-proxy/src/runtime/profile.ts.
func GianProfileName(getenv func(string) string, proxyEntry string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	dataDir := getenv("GIAN_DATA_DIR")
	if dataDir == "" {
		dataDir = getenv(proxysdk.PluginDataDirEnv)
	}
	runtimeBin := getenv(proxysdk.RuntimeBinEnv)
	if runtimeBin == "" {
		runtimeBin = getenv("DSH_HOST_ENTRY")
	}
	if proxyEntry == "" {
		if exe, err := os.Executable(); err == nil {
			proxyEntry = exe
		}
	}
	parts := []string{
		identityPath(dataDir),
		identityPath(runtimeBin),
		identityPath(proxyEntry),
		identityPath(getenv("GIAN_DSH_BRIDGE_PACKAGE_DIR")),
	}
	encoded, _ := proxysdk.MarshalCompactJSON(parts)
	sum := sha256.Sum256(encoded)
	return "gian-" + hex.EncodeToString(sum[:])[:16]
}

// LaunchPatchPath returns the path to `gian-launch.patch.yml` inside this
// binding's profile directory.
func LaunchPatchPath(getenv func(string) string, proxyEntry string) string {
	return filepath.Join(DSHHome(getenv), "profiles", GianProfileName(getenv, proxyEntry), LaunchPatchName)
}

func readBridgePackageName(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return ""
	}
	var pkg struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return ""
	}
	return pkg.Name
}

// ResolveBridgePackageDir locates the compiled JS `@gian/dsh-bridge` Cordis
// plugin package that runs inside `@deepseek-ai/dsh`'s Node container.
//
// Packaging & discovery order (fails closed if no valid `@gian/dsh-bridge` is found):
//  1. `<exeDir>/bridge` — independently released proxy bundles ship the compiled
//     JS bridge directory (`package.json`, `dist/src`, `cordis.patch.yml`, `presets`)
//     directly beside the `dsh-proxy` binary (mirroring `package.json` bundlePackages
//     path `"bridge"`).
//  2. `GIAN_DSH_BRIDGE_PACKAGE_DIR` — explicit override (if set and invalid, fails closed).
//  3. Development monorepo fallback — walks up from `exePath` and cwd looking for
//     `packages/proxies/dsh-bridge`.
func ResolveBridgePackageDir(getenv func(string) string, exePath string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if exePath == "" {
		if exe, err := os.Executable(); err == nil {
			exePath = exe
		}
	}
	if exePath != "" {
		bundled := filepath.Join(filepath.Dir(exePath), "bridge")
		if readBridgePackageName(bundled) == bridgePackageName {
			abs, err := filepath.Abs(bundled)
			if err == nil {
				return abs, nil
			}
			return bundled, nil
		}
	}

	if configured := strings.TrimSpace(getenv("GIAN_DSH_BRIDGE_PACKAGE_DIR")); configured != "" {
		abs, err := filepath.Abs(configured)
		if err != nil {
			abs = configured
		}
		if readBridgePackageName(abs) == bridgePackageName {
			return abs, nil
		}
		return "", runtimeUnhealthyError(
			fmt.Sprintf("GIAN_DSH_BRIDGE_PACKAGE_DIR (%s) is not a %s package directory.", abs, bridgePackageName),
		)
	}

	// Development monorepo fallback: walk up from executable and working directory.
	searchRoots := []string{}
	if exePath != "" {
		searchRoots = append(searchRoots, filepath.Dir(exePath))
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		searchRoots = append(searchRoots, cwd)
	}
	for _, start := range searchRoots {
		dir := start
		for i := 0; i < 8; i++ {
			for _, rel := range []string{
				filepath.Join(dir, "packages", "proxies", "dsh-bridge"),
				filepath.Join(dir, "dsh-bridge"),
			} {
				if readBridgePackageName(rel) == bridgePackageName {
					abs, err := filepath.Abs(rel)
					if err == nil {
						return abs, nil
					}
					return rel, nil
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}

	return "", runtimeNotFoundError(
		fmt.Sprintf("Cannot locate the %s package directory; bundle it under <exeDir>/bridge or set GIAN_DSH_BRIDGE_PACKAGE_DIR.", bridgePackageName),
	)
}

func canonicalProfileManifest(bridgePackageDir string) string {
	doc := map[string]any{
		"name":    profileManifestName,
		"private": true,
		"dependencies": map[string]string{
			bridgePackageName: "file:" + bridgePackageDir,
		},
		"dsh": map[string]any{
			"profile": map[string]any{
				"bundles": profileBundles,
			},
		},
	}
	raw, _ := json.MarshalIndent(doc, "", "  ")
	return string(raw) + "\n"
}

func profileManifestMatches(raw []byte, bridgePackageDir string) bool {
	var parsed struct {
		Name         string            `json:"name"`
		Private      bool              `json:"private"`
		Dependencies map[string]string `json:"dependencies"`
		DSH          struct {
			Profile struct {
				Bundles []string `json:"bundles"`
			} `json:"profile"`
		} `json:"dsh"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false
	}
	if parsed.Name != profileManifestName || !parsed.Private {
		return false
	}
	if parsed.Dependencies[bridgePackageName] != "file:"+bridgePackageDir {
		return false
	}
	if len(parsed.DSH.Profile.Bundles) != len(profileBundles) {
		return false
	}
	for i, b := range profileBundles {
		if parsed.DSH.Profile.Bundles[i] != b {
			return false
		}
	}
	return true
}

// mkdirWithinHome creates target below home, refusing to follow symlinks out of home.
func mkdirWithinHome(home, target string) error {
	cleanHome := filepath.Clean(home)
	cleanTarget := filepath.Clean(target)
	if cleanTarget != cleanHome && !strings.HasPrefix(cleanTarget, cleanHome+string(filepath.Separator)) {
		return fmt.Errorf("refusing to create %s outside the DSH home %s", cleanTarget, cleanHome)
	}
	if err := os.MkdirAll(cleanHome, 0o755); err != nil {
		return err
	}
	rel := strings.TrimPrefix(cleanTarget, cleanHome)
	rel = strings.TrimPrefix(rel, string(filepath.Separator))
	if rel == "" {
		return nil
	}
	current := cleanHome
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" {
			continue
		}
		current = filepath.Join(current, seg)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				if mkErr := os.Mkdir(current, 0o755); mkErr != nil {
					return mkErr
				}
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("refusing to follow non-directory %s inside the DSH home", current)
		}
	}
	return nil
}

// EnsureGianProfile creates or repairs the binding-scoped Gian DSH profile
// under `$DSH_HOME/profiles/gian-<hash>`, symlinks `@gian/dsh-bridge`, writes
// `gian-launch.patch.yml`, and prunes stale Gian profiles whose bridge symlink
// no longer resolves.
func EnsureGianProfile(getenv func(string) string, exePath string) (EnsureProfileResult, error) {
	res, err := ensureGianProfileInner(getenv, exePath)
	if err != nil {
		var domErr *proxysdk.DomainError
		if errors.As(err, &domErr) && domErr.Details != nil && domErr.Details["reason"] != "" {
			return EnsureProfileResult{}, err
		}
		return EnsureProfileResult{}, runtimeUnhealthyError(fmt.Sprintf("Failed to prepare DSH Gian profile: %v", err))
	}
	return res, nil
}

func ensureGianProfileInner(getenv func(string) string, exePath string) (EnsureProfileResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := DSHHome(getenv)
	bridgePackageDir, err := ResolveBridgePackageDir(getenv, exePath)
	if err != nil {
		return EnsureProfileResult{}, err
	}
	profileName := GianProfileName(getenv, exePath)
	profileDir := filepath.Join(home, "profiles", profileName)
	var actions []string

	if err := mkdirWithinHome(home, filepath.Join(profileDir, "node_modules", "@gian")); err != nil {
		return EnsureProfileResult{}, err
	}

	manifestPath := filepath.Join(profileDir, "package.json")
	manifestInfo, lstatErr := os.Lstat(manifestPath)
	var existing []byte
	if lstatErr == nil && manifestInfo.Mode()&os.ModeSymlink == 0 {
		existing, _ = os.ReadFile(manifestPath)
	}
	if existing == nil || !profileManifestMatches(existing, bridgePackageDir) {
		if lstatErr == nil && manifestInfo.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(manifestPath); err != nil {
				return EnsureProfileResult{}, err
			}
		}
		if err := os.WriteFile(manifestPath, []byte(canonicalProfileManifest(bridgePackageDir)), 0o644); err != nil {
			return EnsureProfileResult{}, err
		}
		if existing == nil {
			actions = append(actions, "created package.json")
		} else {
			actions = append(actions, "repaired package.json")
		}
	}

	linkPath := filepath.Join(profileDir, "node_modules", "@gian", "dsh-bridge")
	linkInfo, linkErr := os.Lstat(linkPath)
	if linkErr != nil {
		if !os.IsNotExist(linkErr) {
			return EnsureProfileResult{}, linkErr
		}
		if err := os.Symlink(bridgePackageDir, linkPath); err != nil {
			return EnsureProfileResult{}, err
		}
		actions = append(actions, "created node_modules/@gian/dsh-bridge symlink")
	} else if linkInfo.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(linkPath)
		if err != nil {
			return EnsureProfileResult{}, err
		}
		resolvedTarget := target
		if !filepath.IsAbs(resolvedTarget) {
			resolvedTarget = filepath.Join(filepath.Dir(linkPath), target)
		}
		resolvedTarget = filepath.Clean(resolvedTarget)
		if resolvedTarget != filepath.Clean(bridgePackageDir) {
			if err := os.Remove(linkPath); err != nil {
				return EnsureProfileResult{}, err
			}
			if err := os.Symlink(bridgePackageDir, linkPath); err != nil {
				return EnsureProfileResult{}, err
			}
			actions = append(actions, "repaired node_modules/@gian/dsh-bridge symlink")
		}
	} else {
		return EnsureProfileResult{}, fmt.Errorf(
			"%s exists and is not a symlink; refusing to replace it. Move it aside and retry.",
			linkPath,
		)
	}

	patchPath := filepath.Join(profileDir, LaunchPatchName)
	patchInfo, patchErr := os.Lstat(patchPath)
	var currentPatch string
	hasPatchFile := false
	if patchErr == nil && patchInfo.Mode().IsRegular() {
		if raw, err := os.ReadFile(patchPath); err == nil {
			currentPatch = string(raw)
			hasPatchFile = true
		}
	}
	if !hasPatchFile || currentPatch != LaunchPatch {
		if patchErr == nil && !patchInfo.Mode().IsRegular() {
			if err := os.RemoveAll(patchPath); err != nil {
				return EnsureProfileResult{}, err
			}
		}
		if err := os.WriteFile(patchPath, []byte(LaunchPatch), 0o644); err != nil {
			return EnsureProfileResult{}, err
		}
		if !hasPatchFile {
			actions = append(actions, "created "+LaunchPatchName)
		} else {
			actions = append(actions, "repaired "+LaunchPatchName)
		}
	}

	for _, removed := range removeStaleProfiles(filepath.Join(home, "profiles"), profileName) {
		actions = append(actions, "removed stale profile "+removed)
	}

	return EnsureProfileResult{
		ProfileName:      profileName,
		ProfileDir:       profileDir,
		BridgePackageDir: bridgePackageDir,
		LaunchPatchPath:  patchPath,
		Actions:          actions,
	}, nil
}

func removeStaleProfiles(profilesDir, current string) []string {
	entries, err := os.ReadDir(profilesDir)
	if err != nil {
		return nil
	}
	var removed []string
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == current || !profileNamePattern.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(profilesDir, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			continue
		}
		var manifest struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil || manifest.Name != profileManifestName {
			continue
		}
		link := filepath.Join(dir, "node_modules", "@gian", "dsh-bridge")
		linfo, err := os.Lstat(link)
		if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := os.Stat(link); err == nil {
			// Target still resolves; keep live sibling binding.
			continue
		}
		if err := os.RemoveAll(dir); err == nil {
			removed = append(removed, entry.Name())
		}
	}
	return removed
}
