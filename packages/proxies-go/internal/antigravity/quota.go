package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

var (
	helpChangelogRe = regexp.MustCompile(`(?m)^\s+changelog\s+`)
	helpUsageRe     = regexp.MustCompile(`(?m)^\s+usage\s+`)
	changelogVerRe  = regexp.MustCompile(`^(?:#{1,2}\s*)?v?(\d+)\.(\d+)\.(\d+)(?::|\s|$)`)
	window5hRe      = regexp.MustCompile(`(?i)^(?:5h|5 hours)$`)
	window7dRe      = regexp.MustCompile(`(?i)^(?:weekly|7d|7 days)$`)
	trailingRemRe   = regexp.MustCompile(`(?i)\s*remaining\s*$`)
	saysWindowRe    = regexp.MustCompile(`(?i)week|day|hour|month|\b\d+\s*h\b`)
	authErrRe       = regexp.MustCompile(`(?i)authentication required|authentication failed|waiting for authentication|paste the authorization code|please sign in`)
	safeQuotaTextRe = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,128}$`)
	noResetBeforeMS = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
)

type helperFingerprint struct {
	path    string
	dev     uint64
	ino     uint64
	size    int64
	modTime int64
}

func statHelper(path string) (helperFingerprint, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return helperFingerprint{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return helperFingerprint{}, os.ErrNotExist
	}
	dev, ino := extractDevIno(info)
	return helperFingerprint{
		path:    resolved,
		dev:     dev,
		ino:     ino,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}, nil
}

func defaultOSUserHome() string {
	if u, err := user.Current(); err == nil && u.HomeDir != "" && filepath.IsAbs(u.HomeDir) {
		return u.HomeDir
	}
	h, _ := os.UserHomeDir()
	return h
}

func canonicalPath(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) || strings.ContainsRune(p, '\x00') {
		return "", errors.New("invalid path")
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(p), nil
}

// AssertDefaultCLIHome enforces the default-account-home guard (P2-3):
// if HOME is set and non-empty, it MUST canonicalize to the OS account home.
func AssertDefaultCLIHome(getenv func(string) string, osUserHome string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	if osUserHome == "" {
		osUserHome = defaultOSUserHome()
	}
	configured := getenv("HOME")
	if configured == "" {
		return nil
	}
	actual, err1 := canonicalPath(configured)
	expected, err2 := canonicalPath(osUserHome)
	if err1 != nil || err2 != nil || actual != expected {
		return errors.New("home_not_default")
	}
	return nil
}

type quotaFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  proxysdk.QuotaReadResult
}

// CLIQuotaReader executes the 3-step agy CLI quota preflight and /usage report
// with dev/ino helper identity validation across every step (P2-3) and
// single-flight deduplication (AGY-P1-9).
type CLIQuotaReader struct {
	binaryPath string
	getenv     func(string) string
	osUserHome string
	env        []string
	parentCtx  context.Context

	mu             sync.Mutex
	proven         *helperFingerprint
	provenUsageCmd bool
	inflight       *quotaFlight
}

// NewCLIQuotaReader constructs a quota reader bound to binaryPath.
func NewCLIQuotaReader(binaryPath string, getenv func(string) string) *CLIQuotaReader {
	if getenv == nil {
		getenv = os.Getenv
	}
	return &CLIQuotaReader{binaryPath: binaryPath, getenv: getenv}
}

func cliQuotaState(status string) proxysdk.QuotaReadResult {
	return proxysdk.QuotaReadResult{
		Source:       "cli",
		Status:       status,
		AuthRevision: nil,
		Error:        nil,
		Windows:      []proxysdk.QuotaWindow{},
		Balances:     []proxysdk.QuotaBalance{},
	}
}

func cliQuotaError(code string) proxysdk.QuotaReadResult {
	return proxysdk.QuotaReadResult{
		Source:       "cli",
		Status:       "error",
		AuthRevision: nil,
		Error:        proxysdk.StrPtr(code),
		Windows:      []proxysdk.QuotaWindow{},
		Balances:     []proxysdk.QuotaBalance{},
	}
}

// Read performs the bounded 24s agy CLI quota check with default-HOME guard,
// pre/post dev/ino helper fingerprint checks, and single-flight deduplication.
func (q *CLIQuotaReader) Read(ctx context.Context) proxysdk.QuotaReadResult {
	return q.ReadWithNonce(ctx, "")
}

// ReadWithNonce performs Read and binds a credential-safe AuthRevision to
// identityNonce (using proxysdk.QuotaIdentity when a 64-char hex nonce is
// provided, or a non-secret SHA-256 fingerprint otherwise).
func (q *CLIQuotaReader) ReadWithNonce(ctx context.Context, identityNonce string) proxysdk.QuotaReadResult {
	agentHome := q.getenv(proxysdk.AgentHomeEnv)
	if agentHome == "" || !filepath.IsAbs(agentHome) {
		return cliQuotaState("unsupported")
	}
	if err := AssertDefaultCLIHome(q.getenv, q.osUserHome); err != nil {
		return cliQuotaState("unsupported")
	}
	if q.binaryPath == "" || !proxysdk.IsExecutableFile(q.binaryPath) {
		return cliQuotaState("unsupported")
	}
	if ctx.Err() != nil {
		return q.classifyErr(ctx.Err(), "")
	}
	parent := q.parentCtx
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return q.classifyErr(parent.Err(), "")
	}

	q.mu.Lock()
	flight := q.inflight
	if flight != nil {
		flight.waiters++
		q.mu.Unlock()
	} else {
		flightCtx, cancel := context.WithCancel(parent)
		flight = &quotaFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		q.inflight = flight
		q.mu.Unlock()

		go func(f *quotaFlight, fCtx context.Context) {
			res := q.readOnce(fCtx)
			q.mu.Lock()
			f.result = res
			if q.inflight == f {
				q.inflight = nil
			}
			close(f.done)
			q.mu.Unlock()
			f.cancel()
		}(flight, flightCtx)
	}

	select {
	case <-flight.done:
		res := flight.result
		if res.Status == "ready" {
			res.AuthRevision = q.computeAuthRevision(agentHome, identityNonce)
		}
		return res
	case <-ctx.Done():
		q.mu.Lock()
		flight.waiters--
		shouldCancel := flight.waiters == 0
		// Do not let a retry join a canceled helper while its pipes drain.
		if shouldCancel && q.inflight == flight {
			q.inflight = nil
		}
		q.mu.Unlock()
		if shouldCancel {
			flight.cancel()
		}
		return q.classifyErr(ctx.Err(), "")
	case <-parent.Done():
		return q.classifyErr(parent.Err(), "")
	}
}

func (q *CLIQuotaReader) computeAuthRevision(agentHome, identityNonce string) *string {
	canonHome, err := canonicalPath(agentHome)
	if err != nil {
		canonHome = filepath.Clean(agentHome)
	}
	home := q.getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		home = q.osUserHome
	}
	if home == "" {
		home = defaultOSUserHome()
	}
	credDigest := antigravityCredentialDigest(home)
	if identityNonce != "" {
		if rev, err := proxysdk.QuotaIdentity([]any{"antigravity", canonHome, credDigest}, identityNonce); err == nil {
			return &rev
		}
	}
	sum := sha256.Sum256([]byte("antigravity\x00" + canonHome + "\x00" + credDigest))
	rev := hex.EncodeToString(sum[:])
	return &rev
}

// antigravityCredentialDigest hashes the local Antigravity OAuth token file
// (one-way SHA-256, bounded read, symlink-refusing) so AuthRevision changes on
// account switch/re-login without ever exposing credential bytes.
func antigravityCredentialDigest(home string) string {
	if home == "" || !filepath.IsAbs(home) {
		return "none"
	}
	candidates := []string{
		filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
		filepath.Join(home, ".gemini", "antigravity", "antigravity-oauth-token"),
	}
	for _, p := range candidates {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 64*1024 {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 {
			continue
		}
		sum := sha256.Sum256(raw)
		return "oauth:" + hex.EncodeToString(sum[:])
	}
	return "none"
}

func (q *CLIQuotaReader) readOnce(ctx context.Context) proxysdk.QuotaReadResult {
	qCtx, cancel := context.WithTimeout(ctx, 24*time.Second)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "agy-quota-")
	if err != nil {
		return cliQuotaError("unavailable")
	}
	defer os.RemoveAll(tmpDir)

	baseEnv := q.env
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	env := proxysdk.EnvSlice(baseEnv, map[string]*string{
		DisableAutoUpdateEnv: proxysdk.StrPtr("true"),
		"PWD":                proxysdk.StrPtr(tmpDir),
		"GEMINI_HOME":        nil,
	})

	fp, err := statHelper(q.binaryPath)
	if err != nil {
		return cliQuotaState("unsupported")
	}

	runChecked := func(args []string, timeout time.Duration, maxBytes int, expected helperFingerprint) (proxysdk.BoundedCommandResult, error) {
		before, berr := statHelper(q.binaryPath)
		if berr != nil || before != expected {
			return proxysdk.BoundedCommandResult{}, errors.New("helper_changed")
		}
		res, rerr := proxysdk.RunBoundedCommand(qCtx, q.binaryPath, args, tmpDir, env, timeout, maxBytes)
		if rerr != nil {
			return res, rerr
		}
		after, aerr := statHelper(q.binaryPath)
		if aerr != nil || after != expected {
			return proxysdk.BoundedCommandResult{}, errors.New("helper_changed")
		}
		return res, nil
	}

	q.mu.Lock()
	alreadyProven := q.proven != nil && *q.proven == fp
	hasUsageSubcmd := q.provenUsageCmd
	q.mu.Unlock()

	if !alreadyProven {
		helpRes, err := runChecked([]string{"--help"}, 4*time.Second, 256*1024, fp)
		if err != nil {
			return q.classifyErr(err, helpRes.Stderr)
		}
		helpText := helpRes.Stdout + "\n" + helpRes.Stderr
		if !helpChangelogRe.MatchString(helpText) {
			return cliQuotaState("unsupported")
		}
		hasUsageSubcmd = helpUsageRe.MatchString(helpText)

		clRes, err := runChecked([]string{"changelog"}, 4*time.Second, 512*1024, fp)
		if err != nil {
			return q.classifyErr(err, clRes.Stderr)
		}
		if !SupportsCLIQuota(clRes.Stdout) {
			return cliQuotaState("unsupported")
		}

		q.mu.Lock()
		q.proven = &fp
		q.provenUsageCmd = hasUsageSubcmd
		q.mu.Unlock()
	}

	// Prefer native `agy usage --json` when advertised in `--help`, falling back
	// cleanly to `--output-format json --print /usage` if an older CLI rejects
	// the subcommand or `--json` flag.
	if hasUsageSubcmd {
		jsonRes, err := runChecked([]string{"usage", "--json"}, 20*time.Second, 256*1024, fp)
		if err != nil {
			if err.Error() == "helper_changed" || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return q.classifyErr(err, jsonRes.Stderr)
			}
			var bErr *proxysdk.BoundedCommandError
			if errors.As(err, &bErr) {
				if authErrRe.MatchString(bErr.Stderr) || bErr.TimedOut {
					return q.classifyErr(err, jsonRes.Stderr)
				}
			} else if authErrRe.MatchString(jsonRes.Stderr) {
				return cliQuotaState("auth_required")
			}
			// Non-auth, non-timeout failure (e.g. unsupported --json flag): fall through to --print /usage.
		} else {
			if authErrRe.MatchString(jsonRes.Stderr) {
				return cliQuotaState("auth_required")
			}
			windows, normErr := NormalizeCLIUsageJSON(jsonRes.Stdout)
			if normErr == nil {
				return proxysdk.QuotaReadResult{
					Source:       "cli",
					Status:       "ready",
					AuthRevision: nil,
					Error:        nil,
					Windows:      windows,
					Balances:     []proxysdk.QuotaBalance{},
				}
			}
			if normErr.Error() == "unsupported" {
				return cliQuotaState("unsupported")
			}
			// If stdout was valid JSON with a usage command payload, surface invalid_response
			// rather than masking a malformed quota payload; only fall back on non-JSON output.
			if isJSONObject(jsonRes.Stdout) {
				return cliQuotaError("invalid_response")
			}
		}
	}

	usageArgs := []string{"--output-format", "json", "--print", "/usage", "--print-timeout", "20s", "--disable-slash-commands=false"}
	usageRes, err := runChecked(usageArgs, 20*time.Second, 256*1024, fp)
	if err != nil {
		return q.classifyErr(err, usageRes.Stderr)
	}
	if authErrRe.MatchString(usageRes.Stderr) {
		return cliQuotaState("auth_required")
	}

	windows, normErr := NormalizeCLIQuota(usageRes.Stdout)
	if normErr != nil {
		if normErr.Error() == "unsupported" {
			return cliQuotaState("unsupported")
		}
		return cliQuotaError("invalid_response")
	}

	return proxysdk.QuotaReadResult{
		Source:       "cli",
		Status:       "ready",
		AuthRevision: nil,
		Error:        nil,
		Windows:      windows,
		Balances:     []proxysdk.QuotaBalance{},
	}
}

func (q *CLIQuotaReader) classifyErr(err error, stderr string) proxysdk.QuotaReadResult {
	if err.Error() == "helper_changed" {
		q.mu.Lock()
		q.proven = nil
		q.provenUsageCmd = false
		q.mu.Unlock()
		return cliQuotaError("unavailable")
	}
	if authErrRe.MatchString(stderr) {
		return cliQuotaState("auth_required")
	}
	var bErr *proxysdk.BoundedCommandError
	if errors.As(err, &bErr) {
		if authErrRe.MatchString(bErr.Stderr) {
			return cliQuotaState("auth_required")
		}
		if bErr.TimedOut {
			return cliQuotaError("timeout")
		}
		if bErr.Overflow {
			return cliQuotaError("invalid_response")
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return cliQuotaError("timeout")
	}
	return cliQuotaError("unavailable")
}

// SupportsCLIQuota parses the leading SemVer of `agy changelog` and checks >= 1.1.11 (< 2.0.0).
func SupportsCLIQuota(changelog string) bool {
	m := changelogVerRe.FindStringSubmatch(strings.TrimLeft(changelog, " \t\r\n"))
	if len(m) < 4 {
		return false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	patch, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	return major == 1 && (minor > 1 || (minor == 1 && patch >= 11))
}

func isJSONObject(s string) bool {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var m map[string]any
	return json.Unmarshal([]byte(trimmed), &m) == nil && m != nil
}

// NormalizeCLIUsageJSON parses and strictly validates `agy usage --json` stdout.
// It accepts both the standard agy CLI command envelope (command.name=="usage")
// and a direct structured quota object ({"groups":[...]} or {"quota":{"groups":[...]}}).
func NormalizeCLIUsageJSON(stdout string) ([]proxysdk.QuotaWindow, error) {
	if windows, err := NormalizeCLIQuota(stdout); err == nil || err.Error() == "unsupported" {
		return windows, err
	}
	var direct map[string]any
	if err := json.Unmarshal([]byte(stdout), &direct); err != nil || direct == nil {
		return nil, errors.New("invalid_response")
	}
	if _, hasCmd := direct["command"]; hasCmd {
		// Standard command envelope already failed strict validation above.
		return nil, errors.New("invalid_response")
	}
	return normalizeQuotaDataObject(direct)
}

// NormalizeCLIQuota parses and strictly validates `agy --output-format json --print /usage` stdout.
func NormalizeCLIQuota(stdout string) ([]proxysdk.QuotaWindow, error) {
	var raw struct {
		Status         string         `json:"status"`
		ConversationID string         `json:"conversation_id"`
		NumTurns       int            `json:"num_turns"`
		Usage          map[string]any `json:"usage"`
		Command        struct {
			Name string         `json:"name"`
			Data map[string]any `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, errors.New("invalid_response")
	}
	if raw.Status != "SUCCESS" || raw.ConversationID != "" || raw.NumTurns != 0 || raw.Usage == nil || raw.Command.Name != "usage" {
		return nil, errors.New("invalid_response")
	}
	for _, field := range []string{"input_tokens", "output_tokens", "thinking_tokens", "cache_read_tokens", "total_tokens"} {
		if v, ok := raw.Usage[field]; ok && v != nil {
			if n, ok := v.(float64); !ok || n != 0 {
				return nil, errors.New("invalid_response")
			}
		}
	}
	return normalizeQuotaDataObject(raw.Command.Data)
}

func normalizeQuotaDataObject(data map[string]any) ([]proxysdk.QuotaWindow, error) {
	if data == nil {
		return nil, errors.New("invalid_response")
	}
	_, hasQuota := data["quota"]
	_, hasGroups := data["groups"]
	if hasQuota && hasGroups {
		return nil, errors.New("invalid_response")
	}
	quotaObj := data
	if hasQuota {
		if data["quota"] == nil {
			return nil, errors.New("unsupported")
		}
		m, ok := data["quota"].(map[string]any)
		if !ok {
			return nil, errors.New("invalid_response")
		}
		quotaObj = m
	}

	rawGroups, ok := quotaObj["groups"].([]any)
	if !ok || len(rawGroups) > 32 {
		return nil, errors.New("invalid_response")
	}

	var windows []proxysdk.QuotaWindow
	seen := make(map[string]string)
	for _, gEntry := range rawGroups {
		gm, ok := gEntry.(map[string]any)
		if !ok {
			return nil, errors.New("invalid_response")
		}
		groupName, _ := gm["name"].(string)
		rawBuckets, ok := gm["buckets"].([]any)
		if !safeQuotaTextRe.MatchString(groupName) || !ok || len(rawBuckets) > 64 {
			return nil, errors.New("invalid_response")
		}
		for _, bEntry := range rawBuckets {
			bm, ok := bEntry.(map[string]any)
			if !ok {
				return nil, errors.New("invalid_response")
			}
			if disVal, exists := bm["disabled"]; exists && disVal != nil {
				dis, ok := disVal.(bool)
				if !ok {
					return nil, errors.New("invalid_response")
				}
				if dis {
					continue
				}
			}
			bucketName, _ := bm["name"].(string)
			if !safeQuotaTextRe.MatchString(bucketName) {
				return nil, errors.New("invalid_response")
			}
			bucketID := bucketName
			if idVal, exists := bm["id"]; exists && idVal != nil {
				s, ok := idVal.(string)
				if !ok || !safeQuotaTextRe.MatchString(s) {
					return nil, errors.New("invalid_response")
				}
				bucketID = s
			}
			winStr := ""
			if wVal, exists := bm["window"]; exists && wVal != nil {
				s, ok := wVal.(string)
				if !ok || !safeQuotaTextRe.MatchString(s) {
					return nil, errors.New("invalid_response")
				}
				winStr = s
			}

			var usedRatio *float64
			if remVal, exists := bm["remaining_fraction"]; exists && remVal != nil {
				rem, ok := remVal.(float64)
				if !ok || rem < 0 || rem > 1 {
					return nil, errors.New("invalid_response")
				}
				used := 1.0 - rem
				usedRatio = &used
			}

			var resetAt *int64
			if rtVal, exists := bm["reset_time"]; exists && rtVal != nil {
				rtStr, ok := rtVal.(string)
				if !ok {
					return nil, errors.New("invalid_response")
				}
				parsed, err := time.Parse(time.RFC3339Nano, rtStr)
				if err != nil {
					return nil, errors.New("invalid_response")
				}
				ms := parsed.UnixMilli()
				if ms < 0 {
					return nil, errors.New("invalid_response")
				}
				if ms >= noResetBeforeMS {
					resetAt = &ms
				}
			}

			var durMins *int
			if window5hRe.MatchString(winStr) {
				durMins = proxysdk.IntPtr(300)
			} else if window7dRe.MatchString(winStr) {
				durMins = proxysdk.IntPtr(10080)
			}

			idKeyRaw, _ := proxysdk.MarshalJSJSON([]string{groupName, bucketID, winStr})
			sum := sha256.Sum256(idKeyRaw)
			idHex := hex.EncodeToString(sum[:])

			w := proxysdk.QuotaWindow{
				ID:                    idHex,
				Label:                 formatQuotaWindowLabel(groupName, bucketName, winStr),
				UsedRatio:             usedRatio,
				ResetAt:               resetAt,
				WindowDurationMinutes: durMins,
			}
			if utf8.RuneCountInString(w.Label) > 256 {
				return nil, errors.New("invalid_response")
			}
			enc, _ := proxysdk.MarshalCompactJSON(w)
			if prev, dup := seen[idHex]; dup {
				if prev != string(enc) {
					return nil, errors.New("invalid_response")
				}
				continue
			}
			seen[idHex] = string(enc)
			windows = append(windows, w)
			if len(windows) > 64 {
				return nil, errors.New("invalid_response")
			}
		}
	}
	if len(windows) == 0 {
		return nil, errors.New("unsupported")
	}
	return windows, nil
}

func formatQuotaWindowLabel(group, bucket, window string) string {
	clean := strings.TrimSpace(trailingRemRe.ReplaceAllString(bucket, ""))
	if clean == "" {
		clean = bucket
	}
	if window != "" && !saysWindowRe.MatchString(clean) {
		return fmt.Sprintf("%s \u00b7 %s (%s)", group, clean, window)
	}
	return fmt.Sprintf("%s \u00b7 %s", group, clean)
}
