package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	maxCustomArgs        = 128
	maxCustomArgBytes    = 16 * 1024
)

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
	Args         []string
	LaneDir      string
	SettingsPath string
	SettingsFP   helperFingerprint
	HasFP        bool
	ConfigRoot   string
	StartedAt    time.Time
	ExistingLogs map[string]helperFingerprint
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

// IsolatedWorkerDirArgs builds exact `--process-per-session` flags matching
// a6d3a11:process-transport.ts:89-97 (`--gemini-dir` absolute, `--app-data-dir`
// relative to `--gemini-dir`).
func IsolatedWorkerDirArgs(configRoot, home string) ([]string, error) {
	absRoot, err := filepath.Abs(configRoot)
	if err != nil {
		return nil, err
	}
	absAppData, err := filepath.Abs(filepath.Join(home, ".gemini", "antigravity-cli"))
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

	out := &PreparedLaunch{}
	hasLaunchOpts := profile.NeverAsk || len(profile.Settings) > 0
	if hasLaunchOpts {
		if !cli || subOnly {
			return nil, fmt.Errorf("this Antigravity runtime does not accept permission options")
		}
		if profile.NeverAsk {
			args = append(args, agyNeverAskArg)
		}
		if len(profile.Settings) > 0 {
			if laneRoot == "" || !filepath.IsAbs(laneRoot) || home == "" || !filepath.IsAbs(home) {
				return nil, fmt.Errorf("Antigravity permission options require an absolute laneRoot and HOME")
			}
			appData := filepath.Join(home, ".gemini", "antigravity-cli")
			sum := sha256.Sum256([]byte(profile.Key()))
			laneDir := filepath.Join(laneRoot, "lane-"+hex.EncodeToString(sum[:])[:16])
			relDir, err := filepath.Rel(appData, laneDir)
			if err != nil || relDir == "" || filepath.IsAbs(relDir) {
				return nil, fmt.Errorf("lane directory cannot be reached from agy app data directory")
			}
			if err := os.MkdirAll(laneDir, 0o700); err != nil {
				return nil, err
			}
			pruneLaneLogs(filepath.Join(laneDir, "log"))

			merged := readUserAgySettings(filepath.Join(appData, "settings.json"))
			for k, v := range profile.Settings {
				merged[k] = v
			}
			rawSettings, err := json.MarshalIndent(merged, "", "  ")
			if err != nil {
				return nil, err
			}
			settingsPath := filepath.Join(laneDir, "settings.json")
			tmp := fmt.Sprintf("%s.%d.tmp", settingsPath, os.Getpid())
			if err := os.WriteFile(tmp, append(rawSettings, '\n'), 0o600); err != nil {
				return nil, err
			}
			if err := os.Rename(tmp, settingsPath); err != nil {
				_ = os.Remove(tmp)
				return nil, err
			}
			// Fail closed if settings fingerprint acquisition fails (never allow unconditional cleanup).
			fp, serr := statHelper(settingsPath)
			if serr != nil {
				_ = os.Remove(settingsPath)
				return nil, fmt.Errorf("stat materialized lane settings: %w", serr)
			}
			out.SettingsFP = fp
			out.HasFP = true
			out.LaneDir = laneDir
			out.SettingsPath = settingsPath
			out.SnapshotLogs()

			// Symlink cache back to user's agy cache if present.
			ownCache := filepath.Join(laneDir, "cache")
			userCache := filepath.Join(appData, "cache")
			if _, err := os.Lstat(ownCache); os.IsNotExist(err) {
				if info, serr := os.Stat(userCache); serr == nil && info.IsDir() {
					_ = os.Symlink(userCache, ownCache)
				}
			}

			args = append(args, agyCLIDirArg, relDir)
		}
	}

	if cli && !subOnly && IsIsolatedWorkerBinary(binaryPath, qual) {
		if home == "" || !filepath.IsAbs(home) {
			home, _ = os.UserHomeDir()
		}
		configRoot, err := os.MkdirTemp("", "gian-agy-config-")
		if err != nil {
			out.Cleanup()
			return nil, err
		}
		_ = os.Chmod(configRoot, 0o700)
		workerArgs, err := IsolatedWorkerDirArgs(configRoot, home)
		if err != nil {
			_ = os.RemoveAll(configRoot)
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
		out.ConfigRoot = configRoot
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
