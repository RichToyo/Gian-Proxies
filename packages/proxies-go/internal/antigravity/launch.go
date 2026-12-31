package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	agyNeverAskArg       = "--dangerously-skip-permissions"
	agyCLIDirArg         = "--cli_dir_name"
	keptLaneLogs         = 10
	defaultLaunchLogWait = 3 * time.Second
	envVarCustomArgs     = "GIAN_AGENT_CUSTOM_ARGS"
	envVarDisableUserMCP = "GIAN_AGY_DISABLE_USER_MCP"
	maxCustomArgs        = 128
	maxCustomArgBytes    = 16 * 1024
	maxUserMCPConfigSize = 4 * 1024 * 1024
	hostOnlyAppDataName  = "antigravity-cli"
)

// hostOnlyAuthFiles is the strict allowlist of regular non-symlink auth files
// from ~/.gemini/antigravity-cli that may be exposed via symlink inside a
// host_only isolated app-data view for file-based OAuth fallback. User skills,
// plugins, rules, hooks, settings, MCP configs, cache, and conversations are
// intentionally excluded.
var hostOnlyAuthFiles = []string{
	"antigravity-oauth-token",
}

// ParseCustomArgsEnv decodes JSON-encoded per-agent custom CLI arguments from
// GIAN_AGENT_CUSTOM_ARGS (never passed through a shell). Invalid JSON,
// oversized lists/tokens, empty tokens, or tokens containing NUL bytes are
// rejected fail-closed (returning nil).
func ParseCustomArgsEnv(getenv func(string) string) []string {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(envVarCustomArgs))
	if raw == "" {
		return nil
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil || len(args) == 0 || len(args) > maxCustomArgs {
		return nil
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) || len(arg) > maxCustomArgBytes || strings.TrimSpace(arg) == "" {
			return nil
		}
	}
	return args
}

// BuildACPArgs constructs the final argv slice for launching `agy acp`,
// appending per-agent extra/custom args after Gian-managed args without
// mutating either input slice.
func BuildACPArgs(managedArgs, extraArgs []string) []string {
	out := make([]string, 0, len(managedArgs)+len(extraArgs))
	out = append(out, managedArgs...)
	out = append(out, extraArgs...)
	return out
}

// PreparedLaunch holds the resolved `agy acp` CLI args and temporary filesystem
// state (lane settings dir and/or isolated worker config root) to clean up on stop.
type PreparedLaunch struct {
	Args            []string
	LaneDir         string
	SettingsPath    string
	SettingsFP      helperFingerprint
	HasFP           bool
	ConfigRoot      string
	IsolatedAppData string
	StartedAt       time.Time
	ExistingLogs    map[string]helperFingerprint
}

// SnapshotLogs captures pre-existing log files in `<LaneDir>/log` and the launch
// start timestamp right before spawning so Verify rejects stale/pre-existing
// logs from reused PIDs and symlinks (R2-P0-2 -> P1).
func (pl *PreparedLaunch) SnapshotLogs() {
	if pl == nil || pl.LaneDir == "" {
		return
	}
	pl.StartedAt = time.Now()
	logDir := filepath.Join(pl.LaneDir, "log")
	entries, err := os.ReadDir(logDir)
	if err != nil {
		pl.ExistingLogs = nil
		return
	}
	snap := make(map[string]helperFingerprint, len(entries))
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		full := filepath.Join(logDir, e.Name())
		if fp, serr := statHelper(full); serr == nil {
			snap[e.Name()] = fp
		}
	}
	pl.ExistingLogs = snap
}

// Verify confirms that `agy` adopted `--cli_dir_name` by waiting for a newly
// created/updated regular (non-symlink) PID log file (`*-<pid>.log`) inside
// `<LaneDir>/log`, matching TS agy-launch.ts:128-145 (R2-P0-2).
func (pl *PreparedLaunch) Verify(ctx context.Context, pid int, timeout time.Duration) error {
	if pl == nil || pl.LaneDir == "" {
		return nil
	}
	if timeout <= 0 {
		timeout = defaultLaunchLogWait
	}
	logDir := filepath.Join(pl.LaneDir, "log")
	suffix := fmt.Sprintf("-%d.log", pid)
	deadline := time.Now().Add(timeout)
	for {
		if pl.hasFreshRegularLog(logDir, suffix) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(`this agy did not take the Antigravity options Gian set for the chat, so the chat was not started. Set the options back to "Use my agy settings", or use agy 1.5.24`)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (pl *PreparedLaunch) hasFreshRegularLog(dir, suffix string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	// Reject stale/pre-existing logs (e.g. 24h old reused-PID file) and symlinks.
	minTime := pl.StartedAt
	if minTime.IsZero() {
		minTime = time.Now()
	}
	// Allow 1s floor only for coarse filesystem mtime granularity when file is brand-new
	// (not in ExistingLogs); never accept pre-existing files or old timestamps.
	freshFloor := minTime.Add(-1 * time.Second)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		full := filepath.Join(dir, name)
		info, lerr := os.Lstat(full)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(freshFloor) {
			continue
		}
		curFP, serr := statHelper(full)
		if serr != nil {
			continue
		}
		if prev, existed := pl.ExistingLogs[name]; existed {
			// File already existed before launch: accept ONLY if modified/replaced since launch!
			if prev.dev == curFP.dev && prev.ino == curFP.ino && prev.modTime == curFP.modTime && prev.size == curFP.size {
				continue
			}
		}
		return true
	}
	return false
}

// Cleanup removes ONLY the settings copy owned by this launch generation
// (requiring HasFP && matching dev/ino/modTime; never removes unconditionally)
// and this launch's isolated configRoot (R2-P0-2).
func (pl *PreparedLaunch) Cleanup() {
	if pl == nil {
		return
	}
	if pl.SettingsPath != "" && pl.HasFP {
		if cur, err := statHelper(pl.SettingsPath); err == nil &&
			cur.dev == pl.SettingsFP.dev &&
			cur.ino == pl.SettingsFP.ino &&
			cur.modTime == pl.SettingsFP.modTime {
			_ = os.Remove(pl.SettingsPath)
		}
	}
	if pl.ConfigRoot != "" {
		_ = os.RemoveAll(pl.ConfigRoot)
	}
}

// canonicalLaunchPath resolves symlinks along the longest existing path prefix so
// filepath.Rel between temp directories (e.g. /var/folders vs /private/var/folders
// on macOS) and user paths never drifts in directory depth.
func canonicalLaunchPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
	}
}

// prepareHostOnlyAppData constructs an isolated, session-scoped app-data view
// under configRoot for host_only launches. It exposes ONLY allowlisted regular
// auth files via read-only symlinks (never copying secrets or modifying the
// user's real ~/.gemini/antigravity-cli) and excludes skills, plugins, rules,
// hooks, settings, MCP configs, cache, and conversation state.
func prepareHostOnlyAppData(configRoot, userAppData string) (string, error) {
	isolatedAppData := filepath.Join(configRoot, hostOnlyAppDataName)
	if err := os.MkdirAll(isolatedAppData, 0o700); err != nil {
		return "", err
	}
	if userAppData != "" {
		for _, name := range hostOnlyAuthFiles {
			src := filepath.Join(userAppData, name)
			info, err := os.Lstat(src)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				continue
			}
			_ = os.Symlink(src, filepath.Join(isolatedAppData, name))
		}
	}
	return isolatedAppData, nil
}

func isolatedWorkerDirArgsForAppData(configRoot, appData string) ([]string, error) {
	absRoot, err := canonicalLaunchPath(configRoot)
	if err != nil {
		return nil, err
	}
	absAppData, err := canonicalLaunchPath(appData)
	if err != nil {
		return nil, err
	}
	relAppData, err := filepath.Rel(absRoot, absAppData)
	if err != nil {
		return nil, err
	}
	return []string{
		"--process-per-session",
		"--gemini-dir", absRoot,
		"--app-data-dir", relAppData,
	}, nil
}

// IsolatedWorkerDirArgs builds exact `--process-per-session` flags matching
// a6d3a11:process-transport.ts:89-97 (`--gemini-dir` absolute, `--app-data-dir`
// relative to `--gemini-dir`).
func IsolatedWorkerDirArgs(configRoot, home string) ([]string, error) {
	return isolatedWorkerDirArgsForAppData(configRoot, filepath.Join(home, ".gemini", "antigravity-cli"))
}

// PrepareLaunch enforces subscription-only credential checks, permission lane
// `--cli_dir_name` settings materialization, and isolated-worker directory args
// matching a6d3a11:process-transport.ts:124-152 & agy-launch.ts.
func PrepareLaunch(
	binaryPath string,
	profile AgyLaunchProfile,
	home string,
	laneRoot string,
	envMap map[string]string,
	qual *QualificationConfig,
) (*PreparedLaunch, error) {
	cli := IsCLIBinary(binaryPath)
	var args []string
	if cli {
		args = append(args, "acp")
	}

	subOnly := envMap["GIAN_AGY_SUBSCRIPTION_ONLY"] == "1"
	if subOnly {
		if !IsSubscriptionOnlyBinary(binaryPath, qual) {
			return nil, fmt.Errorf("unqualified subscription-only Antigravity runtime")
		}
		for _, forbidden := range SubscriptionOnlyForbiddenEnv {
			if envMap[forbidden] != "" {
				return nil, fmt.Errorf("alternate billing credentials (%s) are not supported in subscription-only mode", forbidden)
			}
		}
		args = append([]string(nil), SubscriptionOnlyArgs...)
	}

	if profile.HostOnly {
		if !cli || subOnly || !IsIsolatedWorkerBinary(binaryPath, qual) {
			return nil, fmt.Errorf("host_only requires a qualified isolated worker")
		}
	}

	out := &PreparedLaunch{}
	var (
		useIsolatedWorker = cli && !subOnly && IsIsolatedWorkerBinary(binaryPath, qual)
		configRoot        string
		effectiveAppData  string
		userAppData       string
	)
	if home != "" && filepath.IsAbs(home) {
		userAppData = filepath.Join(home, ".gemini", "antigravity-cli")
		effectiveAppData = userAppData
	}

	if useIsolatedWorker {
		resolvedHome := home
		if resolvedHome == "" || !filepath.IsAbs(resolvedHome) {
			resolvedHome, _ = os.UserHomeDir()
		}
		rawConfigRoot, err := os.MkdirTemp("", "gian-agy-config-")
		if err != nil {
			return nil, err
		}
		_ = os.Chmod(rawConfigRoot, 0o700)
		configRoot, err = canonicalLaunchPath(rawConfigRoot)
		if err != nil {
			_ = os.RemoveAll(rawConfigRoot)
			return nil, err
		}
		out.ConfigRoot = configRoot
		if profile.HostOnly {
			var srcAppData string
			if resolvedHome != "" && filepath.IsAbs(resolvedHome) {
				srcAppData = filepath.Join(resolvedHome, ".gemini", "antigravity-cli")
			}
			isolatedAppData, err := prepareHostOnlyAppData(configRoot, srcAppData)
			if err != nil {
				out.Cleanup()
				return nil, err
			}
			out.IsolatedAppData = isolatedAppData
			effectiveAppData = isolatedAppData
		} else {
			effectiveAppData = filepath.Join(resolvedHome, ".gemini", "antigravity-cli")
			if envMap[envVarDisableUserMCP] != "1" {
				materializeUserMCPConfig(resolvedHome, configRoot, profile.ExternalMCPNames)
			}
		}
	}

	hasLaunchOpts := profile.NeverAsk || len(profile.Settings) > 0
	if hasLaunchOpts {
		if !cli || subOnly {
			out.Cleanup()
			return nil, fmt.Errorf("this Antigravity runtime does not accept permission options")
		}
		if profile.NeverAsk {
			args = append(args, agyNeverAskArg)
		}
		if len(profile.Settings) > 0 {
			if laneRoot == "" || !filepath.IsAbs(laneRoot) || home == "" || !filepath.IsAbs(home) {
				out.Cleanup()
				return nil, fmt.Errorf("Antigravity permission options require an absolute laneRoot and HOME")
			}
			sum := sha256.Sum256([]byte(profile.Key()))
			laneDir := filepath.Join(laneRoot, "lane-"+hex.EncodeToString(sum[:])[:16])
			if err := os.MkdirAll(laneDir, 0o700); err != nil {
				out.Cleanup()
				return nil, err
			}
			canonAppData, err := canonicalLaunchPath(effectiveAppData)
			if err != nil {
				out.Cleanup()
				return nil, err
			}
			canonLaneDir, err := canonicalLaunchPath(laneDir)
			if err != nil {
				out.Cleanup()
				return nil, err
			}
			relDir, err := filepath.Rel(canonAppData, canonLaneDir)
			if err != nil || relDir == "" || filepath.IsAbs(relDir) {
				out.Cleanup()
				return nil, fmt.Errorf("lane directory cannot be reached from agy app data directory")
			}
			pruneLaneLogs(filepath.Join(laneDir, "log"))

			merged := map[string]any{}
			if !profile.HostOnly {
				merged = readUserAgySettings(filepath.Join(userAppData, "settings.json"))
			}
			for k, v := range profile.Settings {
				merged[k] = v
			}
			rawSettings, err := json.MarshalIndent(merged, "", "  ")
			if err != nil {
				out.Cleanup()
				return nil, err
			}
			settingsPath := filepath.Join(laneDir, "settings.json")
			tmp := fmt.Sprintf("%s.%d.tmp", settingsPath, os.Getpid())
			if err := os.WriteFile(tmp, append(rawSettings, '\n'), 0o600); err != nil {
				out.Cleanup()
				return nil, err
			}
			if err := os.Rename(tmp, settingsPath); err != nil {
				_ = os.Remove(tmp)
				out.Cleanup()
				return nil, err
			}
			// Fail closed if settings fingerprint acquisition fails (never allow unconditional cleanup).
			fp, serr := statHelper(settingsPath)
			if serr != nil {
				_ = os.Remove(settingsPath)
				out.Cleanup()
				return nil, fmt.Errorf("stat materialized lane settings: %w", serr)
			}
			out.SettingsFP = fp
			out.HasFP = true
			out.LaneDir = laneDir
			out.SettingsPath = settingsPath
			out.SnapshotLogs()

			// Symlink cache back to user's agy cache if present (never in host_only).
			if !profile.HostOnly {
				ownCache := filepath.Join(laneDir, "cache")
				userCache := filepath.Join(userAppData, "cache")
				if _, err := os.Lstat(ownCache); os.IsNotExist(err) {
					if info, serr := os.Stat(userCache); serr == nil && info.IsDir() {
						_ = os.Symlink(userCache, ownCache)
					}
				}
			}

			args = append(args, agyCLIDirArg, relDir)
		}
	}

	if useIsolatedWorker {
		workerArgs, err := isolatedWorkerDirArgsForAppData(configRoot, effectiveAppData)
		if err != nil {
			out.Cleanup()
			return nil, err
		}
		hasDefaultCust := false
		for _, a := range args {
			if a == "--include-default-customizations=false" {
				hasDefaultCust = true
				break
			}
		}
		if !hasDefaultCust {
			args = append(args, "--include-default-customizations=false")
		}
		args = append(args, workerArgs...)
	}

	out.Args = args
	return out, nil
}

func readUserAgySettings(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func isConflictingUserMCPName(name string, excluded map[string]struct{}) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}
	if _, ok := excluded[lower]; ok {
		return true
	}
	switch lower {
	case "gian", "gian-tool", "gian_tool", "mcp_gian":
		return true
	}
	return strings.HasPrefix(lower, "gian_") || strings.HasPrefix(lower, "mcp_gian_")
}

// materializeUserMCPConfig copies the user's global ~/.gemini/config/mcp_config.json
// into the isolated worker configRoot while stripping Gian built-in entries and any
// names colliding with Host-injected external MCP services. Missing, unreadable, or
// malformed files fail open without logging file contents or secrets.
func materializeUserMCPConfig(home, configRoot string, excludedNames []string) {
	if home == "" || configRoot == "" {
		return
	}
	srcPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	f, err := os.Open(srcPath)
	if err != nil {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxUserMCPConfigSize+1))
	_ = f.Close()
	if err != nil || len(raw) == 0 || len(raw) > maxUserMCPConfigSize {
		return
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		fmt.Fprintf(os.Stderr, "[antigravity] warning: ignoring malformed user mcp_config.json\n")
		return
	}

	excluded := make(map[string]struct{}, len(excludedNames))
	for _, n := range excludedNames {
		if trimmed := strings.ToLower(strings.TrimSpace(n)); trimmed != "" {
			excluded[trimmed] = struct{}{}
		}
	}

	remaining := 0
	for _, key := range []string{"mcpServers", "servers"} {
		servers, ok := doc[key].(map[string]any)
		if !ok || servers == nil {
			continue
		}
		filtered := make(map[string]any, len(servers))
		for name, entry := range servers {
			if isConflictingUserMCPName(name, excluded) {
				continue
			}
			filtered[name] = entry
		}
		remaining += len(filtered)
		doc[key] = filtered
	}
	if remaining == 0 {
		return
	}

	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return
	}
	dstDir := filepath.Join(configRoot, "config")
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return
	}
	dstPath := filepath.Join(dstDir, "mcp_config.json")
	_ = os.WriteFile(dstPath, append(encoded, '\n'), 0o600)
}

func pruneLaneLogs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var logs []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".log") {
			logs = append(logs, e.Name())
		}
	}
	sort.Strings(logs)
	for i := 0; i < len(logs)-keptLaneLogs; i++ {
		_ = os.Remove(filepath.Join(dir, logs[i]))
	}
}
