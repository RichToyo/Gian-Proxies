package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	defaultIdleTimeout       = 10 * time.Minute
	hostOnlySystemPrompt     = "Use only the tools provided by the Host."
	defaultMCPReadyTimeout   = 5 * time.Second
	defaultMCPStatusRPCTime  = 1500 * time.Millisecond
	defaultMCPReadyPollDelay = 20 * time.Millisecond
)

func idleTimeoutFromEnv(getenv func(string) string) time.Duration {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("GIAN_CLAUDE_IDLE_TIMEOUT_MS"))
	if raw == "" {
		return defaultIdleTimeout
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms < 0 {
		return defaultIdleTimeout
	}
	return time.Duration(ms) * time.Millisecond
}

// AgentTaskUpdate describes a Claude Code native subagent task lifecycle event.
type AgentTaskUpdate struct {
	TaskID       string
	ToolUseID    string
	Status       string // "running", "done", "error"
	Description  string
	AgentType    string
	Summary      string
	OutputFile   string
	LastToolName string
	Usage        map[string]any
	Text         string
}

// ToolProgressUpdate describes a streaming `tool_progress` update from Claude CLI.
type ToolProgressUpdate struct {
	ToolUseID          string
	ParentToolUseID    string
	ToolName           string
	TaskID             string
	Description        string
	Text               string
	ElapsedTimeSeconds int64
	HasElapsed         bool
	Heartbeat          bool
}

type pendingPermission struct {
	toolName              string
	input                 map[string]any
	permissionSuggestions []any
	managedRulesOnly      bool
}

type agentTaskMeta struct {
	toolUseID   string
	description string
	agentType   string
}

// MCPServer configures one Streamable HTTP MCP server injected via --mcp-config.
type MCPServer struct {
	Name    string
	URL     string
	Headers map[string]string
}

// StreamArgsSpec describes the CLI flags for spawning `claude -p --input-format stream-json`.
type StreamArgsSpec struct {
	HostOnly            bool
	SystemPrompt        string
	ClaudeSessionID     string
	Resume              bool
	Model               string
	PermissionMode      string
	Effort              string
	Directories         []string
	MCPConfigPath       string
	DisplayName         string
	ForwardSubagentText bool
	CustomArgs          []string
}

// streamLaunchFingerprint records the deterministic launch parameters of a
// supervised Claude CLI subprocess so EnsureRunning can verify reuse eligibility
// or trigger a clean teardown and rebuild when non-hot-swappable settings differ.
type streamLaunchFingerprint struct {
	BinaryPath          string
	CWD                 string
	HostOnly            bool
	SystemPrompt        string
	ClaudeSessionID     string
	Resume              bool
	Bypass              bool
	PermissionMode      string
	Model               string
	Effort              string
	Directories         []string
	MCPServers          []MCPServer
	DisplayName         string
	ForwardSubagentText bool
	CustomArgs          []string
	EnvHash             string
}

// ParseCustomArgsEnv decodes JSON-encoded per-agent custom CLI arguments from
// GIAN_AGENT_CUSTOM_ARGS (never passed through a shell).
func ParseCustomArgsEnv(getenv func(string) string) []string {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("GIAN_AGENT_CUSTOM_ARGS"))
	if raw == "" {
		return nil
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil || len(args) == 0 {
		return nil
	}
	return args
}

// BuildStreamArgs constructs the exact `claude -p` streaming-input argument list.
func BuildStreamArgs(spec StreamArgsSpec) []string {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--replay-user-messages",
	}
	if spec.HostOnly {
		spec.CustomArgs = nil
		spec.Directories = nil
		spec.PermissionMode = "default"
		spec.Resume = false
		spec.ForwardSubagentText = false
		sysPrompt := spec.SystemPrompt
		if sysPrompt == "" {
			sysPrompt = hostOnlySystemPrompt
		}
		args = append(args,
			"--tools", "", "--settings", `{"disableAllHooks":true}`,
			"--setting-sources", "", "--disable-slash-commands", "--no-session-persistence",
			"--system-prompt", sysPrompt,
		)
	} else if spec.SystemPrompt != "" {
		args = append(args, "--system-prompt", spec.SystemPrompt)
	}
	if !spec.HostOnly && spec.ForwardSubagentText {
		args = append(args, "--forward-subagent-text")
	}
	if len(spec.Directories) > 0 {
		args = append(args, "--add-dir")
		args = append(args, spec.Directories...)
	}
	if spec.HostOnly {
		args = append(args, "--strict-mcp-config")
	}
	if spec.MCPConfigPath != "" {
		args = append(args, "--mcp-config", spec.MCPConfigPath)
	}
	if spec.PermissionMode == "bypassPermissions" {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		mode := spec.PermissionMode
		if mode == "" {
			mode = "default"
		}
		args = append(args, "--permission-mode", mode, "--permission-prompt-tool", "stdio")
	}
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	if spec.Resume {
		args = append(args, "--resume", spec.ClaudeSessionID)
	} else {
		args = append(args, "--session-id", spec.ClaudeSessionID)
		if dn := SanitizeDisplayName(spec.DisplayName); dn != "" {
			args = append(args, "--name", dn)
		}
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if len(spec.CustomArgs) > 0 {
		args = append(args, spec.CustomArgs...)
	}
	return args
}

// StreamCallbacks receives parsed events from a supervised Claude CLI process.
type StreamCallbacks struct {
	OnToolReport            func(*[]string)
	OnTextDelta             func(itemID, delta string)
	OnReasoningDelta        func(itemID, delta string)
	OnToolUse               func(callID, toolName string, input map[string]any)
	OnToolProgress          func(update ToolProgressUpdate)
	OnToolResult            func(callID string, output any, isError bool)
	OnToolResultMeta        func(callID string, output any, isError bool, toolUseResult any)
	OnAgentTask             func(update AgentTaskUpdate)
	OnLimitEvent            func(ev map[string]any)
	OnUnknownEvent          func(ev map[string]any)
	OnAutoClassifierDenied  func(action, reason string, consecutive, total int)
	OnAutoCircuitBreaker    func(trigger string, consecutive, total int)
	OnPermissionRequest     func(reqID, toolName, description string, input map[string]any)
	OnPermissionRequestMeta func(reqID, toolName, description string, input map[string]any, suggestions []any, managedRulesOnly bool)
	OnPermissionCancelled   func(reqID string)
	OnUsage                 func(usage proxysdk.UsageUpdatedData)
	OnTurnCompleted         func(finalText string)
	OnTurnFailed            func(errMsg string, retryable bool)
	OnDetectedModel         func(modelID string)
	OnProcessExit           func(err error)
	OnDebug                 func(msg string)
}

type pendingControl struct {
	ch chan controlOutcome
}

type controlOutcome struct {
	resp map[string]any
	err  error
}

type activeStreamTurn struct {
	openingUUID              string
	live                     bool
	unconsumed               map[string]bool
	interrupted              bool
	finalized                bool
	streamedAnyText          bool
	streamedMessages         map[string]bool
	emittedUnknownKeys       map[string]bool
	messageID                string
	contextUsed              *int64
	model                    string
	resultError              string
	conversationDeltaEmitted bool
}

type claudePipe struct {
	sp               *proxysdk.SupervisedProcess
	writeCh          chan []byte
	stopCh           chan struct{}
	stopOnce         sync.Once
	stderrWg         sync.WaitGroup
	loopWg           sync.WaitGroup
	mcpConfigPath    string
	removeMCPOnce    sync.Once
	expectedStop     atomic.Bool
	pendingInterrupt chan struct{}
	agentTasks       map[string]agentTaskMeta
	running          bool
	prewarmed        bool
	fingerprint      streamLaunchFingerprint
}

func (cp *claudePipe) closeWriter() {
	cp.stopOnce.Do(func() { close(cp.stopCh) })
}

func (cp *claudePipe) removeMCPConfig() {
	cp.removeMCPOnce.Do(func() {
		if cp.mcpConfigPath != "" {
			_ = os.Remove(cp.mcpConfigPath)
		}
	})
}

func (cp *claudePipe) enqueue(ctx context.Context, frame []byte) error {
	select {
	case <-cp.stopCh:
		return errors.New("Claude stdin writer closed")
	default:
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var deadlineCh <-chan time.Time
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		t := time.NewTimer(5 * time.Second)
		defer t.Stop()
		deadlineCh = t.C
	}
	select {
	case cp.writeCh <- frame:
		return nil
	case <-cp.stopCh:
		return errors.New("Claude stdin writer closed")
	case <-ctx.Done():
		return ctx.Err()
	case <-deadlineCh:
		return errors.New("Claude stdin write queue full")
	}
}

// StreamProcess supervises one long-lived `claude -p --input-format stream-json`
// subprocess for a Claude session with bidirectional control_request/control_response.
type StreamProcess struct {
	hostOnly            bool
	hostServers         []MCPServer
	forwardSubagentText bool
	systemPrompt        string
	binaryPath          string
	cwd                 string
	env                 []string
	getenv              func(string) string
	customArgs          []string
	callbacks           StreamCallbacks

	mu              sync.Mutex
	pipe            *claudePipe
	bypass          bool
	directories     []string
	model           string
	permissionMode  string
	effort          string
	detectedModel   string
	usageBaseline   map[string]map[string]int64
	controls        map[string]*pendingControl
	permissions     map[string]pendingPermission // reqID -> original tool permission metadata
	backgroundTasks map[string]bool
	turn            *activeStreamTurn
	idleTimeout     time.Duration
	mcpReadyTimeout time.Duration
	mcpStatusRPC    time.Duration
	idleTimer       *time.Timer
	idleGen         uint64
	stopEpoch       uint64
	nextControlID   atomic.Int64
}

// NewStreamProcess creates an unstarted StreamProcess controller for one session.
func NewStreamProcess(binaryPath, cwd string, env []string, getenv func(string) string, cb StreamCallbacks) *StreamProcess {
	if binaryPath == "" {
		binaryPath = "claude"
	}
	return &StreamProcess{
		binaryPath:      binaryPath,
		cwd:             cwd,
		env:             env,
		getenv:          getenv,
		customArgs:      ParseCustomArgsEnv(getenv),
		callbacks:       cb,
		controls:        make(map[string]*pendingControl),
		permissions:     make(map[string]pendingPermission),
		backgroundTasks: make(map[string]bool),
		idleTimeout:     idleTimeoutFromEnv(getenv),
	}
}

// SetForwardSubagentText enables or disables --forward-subagent-text and
// subagent progress summaries on newly spawned standard (non-host_only) sessions.
func (sp *StreamProcess) SetForwardSubagentText(enabled bool) {
	sp.mu.Lock()
	sp.forwardSubagentText = enabled
	sp.mu.Unlock()
}

// SetCustomArgs overrides the per-agent custom CLI arguments appended to BuildStreamArgs.
func (sp *StreamProcess) SetCustomArgs(args []string) {
	sp.mu.Lock()
	sp.customArgs = slices.Clone(args)
	sp.mu.Unlock()
}

// SetSystemPrompt overrides the system prompt passed via --system-prompt on newly
// spawned processes (host_only defaults to hostOnlySystemPrompt when empty).
func (sp *StreamProcess) SetSystemPrompt(prompt string) {
	sp.mu.Lock()
	sp.systemPrompt = prompt
	sp.mu.Unlock()
}

// SetCWD overrides the working directory used for subsequent process launches.
func (sp *StreamProcess) SetCWD(cwd string) {
	sp.mu.Lock()
	sp.cwd = cwd
	sp.mu.Unlock()
}

// SetIdleTimeout overrides the idle process timeout (0 disables idle stops).
// Primarily used as a deterministic test seam.
func (sp *StreamProcess) SetIdleTimeout(d time.Duration) {
	sp.mu.Lock()
	sp.idleTimeout = d
	if sp.pipe != nil && !sp.isBusyLocked(sp.pipe) {
		sp.armIdleTimerLocked()
	}
	sp.mu.Unlock()
}

// HasRunningProcess reports whether a supervised Claude subprocess is currently attached.
func (sp *StreamProcess) HasRunningProcess() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.pipe != nil
}

// ProcessPID returns the PID of the currently attached subprocess, or 0 if none.
func (sp *StreamProcess) ProcessPID() int {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.pipe == nil || sp.pipe.sp == nil {
		return 0
	}
	return sp.pipe.sp.PID()
}

// DetectedModel returns the last model reported by `system:init` for this process.
func (sp *StreamProcess) DetectedModel() string {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.detectedModel
}

// HasPendingInterrupt reports whether the current process has an unsettled interrupt.
func (sp *StreamProcess) HasPendingInterrupt() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.pipe != nil && sp.pipe.pendingInterrupt != nil
}

// WaitPendingInterrupt blocks until any in-flight interrupt on the current
// process settles (either confirmed by Claude or the process has been stopped).
func (sp *StreamProcess) WaitPendingInterrupt(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		sp.mu.Lock()
		var ch chan struct{}
		if sp.pipe != nil {
			ch = sp.pipe.pendingInterrupt
		}
		sp.mu.Unlock()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (sp *StreamProcess) emitDebug(msg string) {
	if sp.callbacks.OnDebug != nil {
		sp.callbacks.OnDebug(msg)
	}
}

func (sp *StreamProcess) isBusyLocked(cp *claudePipe) bool {
	if cp == nil {
		return false
	}
	return sp.turn != nil || cp.running || len(sp.backgroundTasks) > 0
}

func (sp *StreamProcess) clearIdleTimerLocked() {
	sp.idleGen++
	if sp.idleTimer != nil {
		sp.idleTimer.Stop()
		sp.idleTimer = nil
	}
}

func (sp *StreamProcess) armIdleTimerLocked() {
	sp.clearIdleTimerLocked()
	cp := sp.pipe
	if sp.idleTimeout <= 0 || cp == nil || sp.isBusyLocked(cp) {
		return
	}
	gen := sp.idleGen
	d := sp.idleTimeout
	sp.idleTimer = time.AfterFunc(d, func() {
		sp.onIdleTimerFired(cp, gen)
	})
}

func (sp *StreamProcess) onIdleTimerFired(cp *claudePipe, gen uint64) {
	sp.mu.Lock()
	if sp.idleGen != gen || sp.pipe != cp || sp.isBusyLocked(cp) {
		sp.mu.Unlock()
		return
	}
	sp.idleTimer = nil
	sp.mu.Unlock()

	sp.emitDebug("[runtime] Stopping idle Claude process")
	_ = sp.stopPipe(cp)
}

// Prewarm starts the supervised Claude CLI subprocess ahead of the first turn,
// completes the stream-json `initialize` handshake and (when MCP servers are
// configured) waits for MCP `initialize` + `tools/list` readiness without
// sending any user prompt or consuming any LLM token.
func (sp *StreamProcess) Prewarm(
	ctx context.Context,
	claudeSessionID string,
	model string,
	permissionMode string,
	effort string,
	directories []string,
	mcpServers []MCPServer,
	displayName string,
) error {
	return sp.ensureRunningInternal(ctx, claudeSessionID, false, model, permissionMode, effort, directories, mcpServers, displayName, true)
}

// EnsureRunning starts or reuses the `claude -p` process for the given settings,
// restarting if launch-only flags changed or applying runtime control updates in place.
func (sp *StreamProcess) EnsureRunning(
	ctx context.Context,
	claudeSessionID string,
	resume bool,
	model string,
	permissionMode string,
	effort string,
	directories []string,
	mcpServers []MCPServer,
	displayName string,
) error {
	return sp.ensureRunningInternal(ctx, claudeSessionID, resume, model, permissionMode, effort, directories, mcpServers, displayName, false)
}

func (sp *StreamProcess) buildLaunchFingerprintLocked(
	claudeSessionID string,
	resume bool,
	model string,
	permissionMode string,
	effort string,
	directories []string,
	mcpServers []MCPServer,
	displayName string,
	envHash string,
) streamLaunchFingerprint {
	sysPrompt := sp.systemPrompt
	customArgs := slices.Clone(sp.customArgs)
	forwardSubagent := !sp.hostOnly && sp.forwardSubagentText
	dirs := slices.Clone(directories)
	if sp.hostOnly {
		permissionMode = "default"
		dirs = nil
		resume = false
		customArgs = nil
		forwardSubagent = false
		if sysPrompt == "" {
			sysPrompt = hostOnlySystemPrompt
		}
	}
	if permissionMode == "" {
		permissionMode = "default"
	}
	return streamLaunchFingerprint{
		BinaryPath:          sp.binaryPath,
		CWD:                 sp.cwd,
		HostOnly:            sp.hostOnly,
		SystemPrompt:        sysPrompt,
		ClaudeSessionID:     claudeSessionID,
		Resume:              resume,
		Bypass:              permissionMode == "bypassPermissions",
		PermissionMode:      permissionMode,
		Model:               model,
		Effort:              effort,
		Directories:         dirs,
		MCPServers:          cloneMCPServers(mcpServers),
		DisplayName:         SanitizeDisplayName(displayName),
		ForwardSubagentText: forwardSubagent,
		CustomArgs:          customArgs,
		EnvHash:             envHash,
	}
}

func (sp *StreamProcess) canReuseLocked(cp *claudePipe, want streamLaunchFingerprint) bool {
	if cp == nil {
		return false
	}
	have := cp.fingerprint
	if have.BinaryPath != want.BinaryPath ||
		have.CWD != want.CWD ||
		have.HostOnly != want.HostOnly ||
		have.SystemPrompt != want.SystemPrompt ||
		have.ClaudeSessionID != want.ClaudeSessionID ||
		have.Bypass != want.Bypass ||
		have.ForwardSubagentText != want.ForwardSubagentText ||
		have.EnvHash != want.EnvHash ||
		!slices.Equal(have.CustomArgs, want.CustomArgs) ||
		!mcpServersEqual(have.MCPServers, want.MCPServers) ||
		!containsAll(have.Directories, want.Directories) {
		return false
	}
	// Effort cannot be cleared via apply_flag_settings without respawning.
	if want.Effort == "" && have.Effort != "" {
		return false
	}
	// A resumed process cannot be downgraded to a fresh --session-id launch.
	if have.Resume && !want.Resume {
		return false
	}
	// Before the first turn runs on a prewarmed subprocess, also require exact
	// match on resume mode and display name (--name).
	if cp.prewarmed {
		if have.Resume != want.Resume || have.DisplayName != want.DisplayName {
			return false
		}
	}
	return true
}

func (sp *StreamProcess) ensureRunningInternal(
	ctx context.Context,
	claudeSessionID string,
	resume bool,
	model string,
	permissionMode string,
	effort string,
	directories []string,
	mcpServers []MCPServer,
	displayName string,
	prewarm bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sp.WaitPendingInterrupt(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	sp.mu.Lock()
	sp.clearIdleTimerLocked()
	stopEpoch := sp.stopEpoch
	baseEnv := slices.Clone(sp.env)
	getenv := sp.getenv
	sp.mu.Unlock()

	launchEnv := LaunchEnv(baseEnv, getenv)
	envHash := hashLaunchEnv(launchEnv)

	sp.mu.Lock()
	if sp.stopEpoch != stopEpoch {
		sp.mu.Unlock()
		return proxysdk.ErrCancelled("Claude Code stopped during startup.")
	}
	want := sp.buildLaunchFingerprintLocked(claudeSessionID, resume, model, permissionMode, effort, directories, mcpServers, displayName, envHash)
	pipe := sp.pipe
	wasPrewarmed := pipe != nil && pipe.prewarmed
	dead := false
	if pipe != nil && pipe.sp != nil {
		select {
		case <-pipe.sp.Done():
			dead = true
		default:
		}
	}
	canReuse := !dead && sp.canReuseLocked(pipe, want)
	var curModel, curPerm, curEffort string
	if pipe != nil {
		curModel = pipe.fingerprint.Model
		curPerm = pipe.fingerprint.PermissionMode
		curEffort = pipe.fingerprint.Effort
	}
	bgCount := len(sp.backgroundTasks)
	sp.mu.Unlock()

	if pipe != nil && !canReuse {
		if bgCount > 0 && !dead {
			sp.emitDebug(fmt.Sprintf("[runtime] Restarting Claude: launch flags changed; %d background task(s) stop with it", bgCount))
		}
		_ = sp.stopPipe(pipe)
		pipe = nil
	}

	if pipe != nil {
		if err := sp.applyHotSwappableControls(ctx, pipe, want, curModel, curPerm, curEffort); err != nil {
			if wasPrewarmed && ctx.Err() == nil {
				sp.emitDebug(fmt.Sprintf("[runtime] Rebuilding prewarmed Claude process after control update error: %v", err))
				_ = sp.stopPipe(pipe)
				pipe = nil
			} else {
				return err
			}
		} else {
			if prewarm {
				sp.mu.Lock()
				if sp.pipe == pipe {
					sp.armIdleTimerLocked()
				}
				sp.mu.Unlock()
			}
			return nil
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if sp.hostOnly && sp.callbacks.OnToolReport != nil {
		sp.callbacks.OnToolReport(nil)
	}
	var mcpPath string
	if len(want.MCPServers) > 0 {
		var err error
		mcpPath, err = writeTempMCPConfig(want.MCPServers)
		if err != nil {
			return err
		}
	}

	args := BuildStreamArgs(StreamArgsSpec{
		HostOnly:            want.HostOnly,
		SystemPrompt:        want.SystemPrompt,
		ClaudeSessionID:     want.ClaudeSessionID,
		Resume:              want.Resume,
		Model:               want.Model,
		PermissionMode:      want.PermissionMode,
		Effort:              want.Effort,
		Directories:         want.Directories,
		MCPConfigPath:       mcpPath,
		DisplayName:         want.DisplayName,
		ForwardSubagentText: want.ForwardSubagentText,
		CustomArgs:          want.CustomArgs,
	})

	child, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: want.BinaryPath,
		Args:   args,
		Dir:    want.CWD,
		Env:    launchEnv,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		if mcpPath != "" {
			_ = os.Remove(mcpPath)
		}
		return proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to spawn claude: %v", err), true)
	}

	cp := &claudePipe{
		sp:            child,
		writeCh:       make(chan []byte, 256),
		stopCh:        make(chan struct{}),
		mcpConfigPath: mcpPath,
		agentTasks:    make(map[string]agentTaskMeta),
		prewarmed:     prewarm,
		fingerprint:   want,
	}

	var initialBaseline map[string]map[string]int64
	if want.Resume {
		if saved := ReadSavedModelUsage(want.ClaudeSessionID, want.CWD, sp.getenv); saved != nil {
			initialBaseline = claudeModelUsageTotals(saved)
		}
	}
	if initialBaseline == nil {
		initialBaseline = make(map[string]map[string]int64)
	}

	sp.mu.Lock()
	if sp.stopEpoch != stopEpoch {
		sp.mu.Unlock()
		_ = child.Stop(time.Second)
		child.CloseOutput()
		cp.removeMCPConfig()
		return proxysdk.ErrCancelled("Claude Code stopped during startup.")
	}
	sp.clearIdleTimerLocked()
	sp.pipe = cp
	sp.bypass = want.Bypass
	sp.directories = append([]string(nil), want.Directories...)
	sp.model = want.Model
	sp.permissionMode = want.PermissionMode
	sp.effort = want.Effort
	sp.usageBaseline = initialBaseline
	sp.backgroundTasks = make(map[string]bool)
	sp.mu.Unlock()

	cp.stderrWg.Add(1)
	cp.loopWg.Add(3)
	go func() {
		defer cp.loopWg.Done()
		defer cp.stderrWg.Done()
		_, _ = io.Copy(io.Discard, child.Stderr)
	}()
	go func() {
		defer cp.loopWg.Done()
		sp.writeLoop(cp)
	}()
	go func() {
		defer cp.loopWg.Done()
		sp.readLoop(cp)
	}()

	initReq := map[string]any{"subtype": "initialize", "hooks": map[string]any{}}
	if want.ForwardSubagentText {
		initReq["forwardSubagentText"] = true
		initReq["agentProgressSummaries"] = true
	}
	if _, err := sp.controlOnPipe(ctx, cp, initReq, 30*time.Second); err != nil {
		_ = sp.stopPipe(cp)
		return err
	}
	if prewarm && len(want.MCPServers) > 0 {
		if err := sp.waitForMCPReady(ctx, cp, want.MCPServers); err != nil {
			_ = sp.stopPipe(cp)
			return err
		}
	}
	if prewarm {
		sp.mu.Lock()
		if sp.pipe == cp {
			sp.armIdleTimerLocked()
		}
		sp.mu.Unlock()
	}
	return nil
}

func (sp *StreamProcess) applyHotSwappableControls(
	ctx context.Context,
	cp *claudePipe,
	want streamLaunchFingerprint,
	curModel string,
	curPerm string,
	curEffort string,
) error {
	if want.Model != curModel {
		var modelVal any
		if want.Model != "" {
			modelVal = want.Model
		}
		if _, err := sp.controlOnPipe(ctx, cp, map[string]any{"subtype": "set_model", "model": modelVal}, 15*time.Second); err != nil {
			return err
		}
		sp.mu.Lock()
		if sp.pipe == cp {
			sp.model = want.Model
			cp.fingerprint.Model = want.Model
		}
		sp.mu.Unlock()
	}
	if !want.Bypass && want.PermissionMode != curPerm {
		if _, err := sp.controlOnPipe(ctx, cp, map[string]any{"subtype": "set_permission_mode", "mode": want.PermissionMode}, 15*time.Second); err != nil {
			return err
		}
		sp.mu.Lock()
		if sp.pipe == cp {
			sp.permissionMode = want.PermissionMode
			cp.fingerprint.PermissionMode = want.PermissionMode
		}
		sp.mu.Unlock()
	}
	if want.Effort != "" && want.Effort != curEffort {
		if _, err := sp.controlOnPipe(ctx, cp, map[string]any{
			"subtype":  "apply_flag_settings",
			"settings": map[string]any{"effortLevel": want.Effort},
		}, 15*time.Second); err != nil {
			return err
		}
		sp.mu.Lock()
		if sp.pipe == cp {
			sp.effort = want.Effort
			cp.fingerprint.Effort = want.Effort
		}
		sp.mu.Unlock()
	}
	return nil
}

func (sp *StreamProcess) waitForMCPReady(ctx context.Context, cp *claudePipe, servers []MCPServer) error {
	if len(servers) == 0 {
		return nil
	}
	expected := make(map[string]bool, len(servers))
	for _, s := range servers {
		if s.Name != "" {
			expected[s.Name] = true
		}
	}
	if len(expected) == 0 {
		return nil
	}

	sp.mu.Lock()
	totalTimeout := sp.mcpReadyTimeout
	rpcBudget := sp.mcpStatusRPC
	sp.mu.Unlock()
	if totalTimeout <= 0 {
		totalTimeout = defaultMCPReadyTimeout
	}
	if rpcBudget <= 0 {
		rpcBudget = defaultMCPStatusRPCTime
	}

	deadline := time.Now().Add(totalTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-cp.sp.Done():
			return proxysdk.ErrRuntimeUnavailable("Claude Code exited during MCP prewarm.", true)
		default:
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil
		}
		rpcTimeout := rpcBudget
		if rem < rpcTimeout {
			rpcTimeout = rem
		}
		resp, err := sp.controlOnPipe(ctx, cp, map[string]any{"subtype": "mcp_status"}, rpcTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-cp.sp.Done():
				return err
			default:
			}
			sp.mu.Lock()
			stillCurrent := sp.pipe == cp
			sp.mu.Unlock()
			if !stillCurrent {
				return err
			}
			// Older or minimal CLIs may not implement mcp_status; keep the
			// already-initialized subprocess warm without blocking.
			return nil
		}
		rawServers, ok := resp["mcpServers"].([]any)
		if !ok {
			return nil
		}
		seen := 0
		pending := false
		for _, item := range rawServers {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			if !expected[name] {
				continue
			}
			seen++
			status, _ := m["status"].(string)
			if status == "" || status == "pending" || status == "connecting" {
				pending = true
			}
		}
		if seen == len(expected) && !pending {
			return nil
		}

		wait := defaultMCPReadyPollDelay
		if rem := time.Until(deadline); rem <= 0 {
			return nil
		} else if rem < wait {
			wait = rem
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-cp.sp.Done():
			t.Stop()
			return proxysdk.ErrRuntimeUnavailable("Claude Code exited during MCP prewarm.", true)
		case <-t.C:
		}
	}
}

func (sp *StreamProcess) writeLoop(cp *claudePipe) {
	for {
		select {
		case <-cp.stopCh:
			return
		case frame := <-cp.writeCh:
			if cp.sp.Stdin == nil {
				return
			}
			if _, err := cp.sp.Stdin.Write(frame); err != nil {
				return
			}
		}
	}
}

// SendPrompt begins a turn by sending a text user frame with a fresh UUID.
func (sp *StreamProcess) SendPrompt(content string) error {
	return sp.SendPromptContent(content)
}

// SendPromptContent begins a turn by sending a string or Anthropic content-block
// array user frame with a fresh UUID.
func (sp *StreamProcess) SendPromptContent(content any) error {
	if err := sp.WaitPendingInterrupt(context.Background()); err != nil {
		return err
	}
	uuid := proxysdk.NewUUID()
	sp.mu.Lock()
	sp.clearIdleTimerLocked()
	cp := sp.pipe
	if cp == nil {
		sp.mu.Unlock()
		return proxysdk.ErrRuntimeUnavailable("Claude Code process is not running.", true)
	}
	cp.prewarmed = false
	sp.turn = &activeStreamTurn{
		openingUUID:        uuid,
		unconsumed:         map[string]bool{uuid: true},
		streamedMessages:   make(map[string]bool),
		emittedUnknownKeys: make(map[string]bool),
	}
	sp.mu.Unlock()

	return sp.writeUserFrame(cp, content, uuid)
}

// Steer sends an in-turn text user message on stdin.
func (sp *StreamProcess) Steer(content string) error {
	return sp.SteerContent(content)
}

// SteerContent sends an in-turn string or multimodal content-block array on stdin.
func (sp *StreamProcess) SteerContent(content any) error {
	uuid := proxysdk.NewUUID()
	sp.mu.Lock()
	cp := sp.pipe
	turn := sp.turn
	if cp == nil || turn == nil || turn.interrupted {
		sp.mu.Unlock()
		return proxysdk.ErrTurnNotFound("No active turn to steer.")
	}
	turn.unconsumed[uuid] = true
	sp.mu.Unlock()

	if err := sp.writeUserFrame(cp, content, uuid); err != nil {
		sp.mu.Lock()
		delete(turn.unconsumed, uuid)
		sp.mu.Unlock()
		return err
	}
	return nil
}

func (sp *StreamProcess) claimTurnFinalizeLocked(turn *activeStreamTurn) bool {
	if turn == nil || turn.finalized {
		return false
	}
	turn.finalized = true
	if sp.turn == turn {
		sp.turn = nil
		sp.permissions = make(map[string]pendingPermission)
		sp.armIdleTimerLocked()
	}
	return true
}

// Interrupt sends a `control_request` with `subtype: "interrupt"` and `cancel_queued: true`.
// If the graceful control request fails, the child process is terminated and
// the interrupted turn is finalized strictly once via claimTurnFinalizeLocked.
// While in flight, cp.pendingInterrupt acts as a barrier for any subsequent turn.start.
func (sp *StreamProcess) Interrupt(ctx context.Context) error {
	sp.mu.Lock()
	cp := sp.pipe
	turn := sp.turn
	if cp == nil || turn == nil {
		sp.mu.Unlock()
		return proxysdk.ErrTurnNotFound("No active turn to interrupt.")
	}
	turn.interrupted = true
	sp.permissions = make(map[string]pendingPermission)
	done := make(chan struct{})
	cp.pendingInterrupt = done
	sp.mu.Unlock()

	defer func() {
		sp.mu.Lock()
		if cp.pendingInterrupt == done {
			cp.pendingInterrupt = nil
		}
		sp.mu.Unlock()
		close(done)
	}()

	receipt, err := sp.Control(ctx, map[string]any{"subtype": "interrupt", "cancel_queued": true}, 10*time.Second)
	if err != nil {
		_ = sp.stopPipe(cp)
		sp.mu.Lock()
		won := sp.claimTurnFinalizeLocked(turn)
		sp.mu.Unlock()
		if won && sp.callbacks.OnTurnCompleted != nil {
			sp.callbacks.OnTurnCompleted("")
		}
		return err
	}
	if cancelled, ok := receipt["cancelled"].([]any); ok {
		for _, item := range cancelled {
			if s, ok := item.(string); ok && s == turn.openingUUID {
				sp.mu.Lock()
				won := !turn.live && sp.claimTurnFinalizeLocked(turn)
				sp.mu.Unlock()
				if won && sp.callbacks.OnTurnCompleted != nil {
					sp.callbacks.OnTurnCompleted("")
				}
				break
			}
		}
	}
	return nil
}

// RespondPermission replies to a pending `can_use_tool` control_request.
func (sp *StreamProcess) RespondPermission(reqID, behavior string, answers map[string]string, denyMsg string) error {
	return sp.RespondPermissionWithScope(reqID, behavior, false, answers, denyMsg)
}

// RespondPermissionWithScope replies to a pending `can_use_tool` control_request,
// optionally attaching session-scoped `updatedPermissions` when allowSession is true.
func (sp *StreamProcess) RespondPermissionWithScope(reqID, behavior string, allowSession bool, answers map[string]string, denyMsg string) error {
	sp.mu.Lock()
	pending, ok := sp.permissions[reqID]
	delete(sp.permissions, reqID)
	cp := sp.pipe
	sp.mu.Unlock()
	if !ok || cp == nil {
		return nil
	}
	var resp map[string]any
	if behavior == "allow" {
		updated := make(map[string]any, len(pending.input)+1)
		for k, v := range pending.input {
			updated[k] = v
		}
		if len(answers) > 0 {
			updated["answers"] = answers
		}
		resp = map[string]any{
			"behavior":     "allow",
			"updatedInput": updated,
		}
		if allowSession && !pending.managedRulesOnly {
			if perms := buildClaudeSessionPermissions(pending.toolName, pending.permissionSuggestions); len(perms) > 0 {
				resp["updatedPermissions"] = perms
			}
		}
	} else {
		if denyMsg == "" {
			denyMsg = "The user declined this action."
		}
		resp = map[string]any{
			"behavior": "deny",
			"message":  denyMsg,
		}
	}
	return sp.writeJSON(context.Background(), cp, map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": reqID,
			"response":   resp,
		},
	})
}

// Control sends an outbound control_request and awaits its matching control_response.
func (sp *StreamProcess) Control(ctx context.Context, req map[string]any, timeout time.Duration) (map[string]any, error) {
	return sp.controlOnPipe(ctx, nil, req, timeout)
}

func (sp *StreamProcess) controlOnPipe(ctx context.Context, target *claudePipe, req map[string]any, timeout time.Duration) (map[string]any, error) {
	id := fmt.Sprintf("gian-%d", sp.nextControlID.Add(1))
	pc := &pendingControl{ch: make(chan controlOutcome, 1)}

	sp.mu.Lock()
	cp := sp.pipe
	if cp == nil || (target != nil && cp != target) {
		sp.mu.Unlock()
		return nil, proxysdk.ErrRuntimeUnavailable("Claude Code process is not running.", true)
	}
	sp.controls[id] = pc
	sp.mu.Unlock()

	ctrlCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := sp.writeJSON(ctrlCtx, cp, map[string]any{
		"type":       "control_request",
		"request_id": id,
		"request":    req,
	}); err != nil {
		sp.mu.Lock()
		delete(sp.controls, id)
		sp.mu.Unlock()
		return nil, err
	}

	select {
	case out := <-pc.ch:
		return out.resp, out.err
	case <-ctrlCtx.Done():
		sp.mu.Lock()
		delete(sp.controls, id)
		sp.mu.Unlock()
		return nil, proxysdk.ErrRuntimeError(fmt.Sprintf("Claude Code did not answer %v in time.", req["subtype"]), true)
	}
}

// Stop terminates the supervised Claude process group and cleans up temp MCP files.
func (sp *StreamProcess) Stop() error {
	return sp.stopPipe(nil)
}

func (sp *StreamProcess) stopPipe(target *claudePipe) error {
	sp.mu.Lock()
	if target == nil {
		sp.stopEpoch++
	}
	cp := sp.pipe
	if target != nil && cp != target {
		sp.mu.Unlock()
		return nil
	}
	sp.clearIdleTimerLocked()
	sp.pipe = nil
	if cp != nil {
		cp.expectedStop.Store(true)
		cp.running = false
	}
	controls := sp.controls
	sp.controls = make(map[string]*pendingControl)
	sp.permissions = make(map[string]pendingPermission)
	sp.backgroundTasks = make(map[string]bool)
	sp.usageBaseline = nil
	sp.turn = nil
	sp.mu.Unlock()

	for _, pc := range controls {
		pc.ch <- controlOutcome{err: proxysdk.ErrCancelled("Claude Code process stopped.")}
	}
	if cp != nil {
		cp.closeWriter()
		err := cp.sp.Stop(3 * time.Second)
		cp.sp.CloseOutput()
		cp.loopWg.Wait()
		cp.removeMCPConfig()
		return err
	}
	return nil
}

func (sp *StreamProcess) writeUserFrame(cp *claudePipe, content any, uuid string) error {
	return sp.writeJSON(context.Background(), cp, map[string]any{
		"type":               "user",
		"session_id":         "",
		"parent_tool_use_id": nil,
		"uuid":               uuid,
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	})
}

func (sp *StreamProcess) writeJSON(ctx context.Context, cp *claudePipe, v any) error {
	raw, err := proxysdk.MarshalCompactJSON(v)
	if err != nil {
		return err
	}
	return cp.enqueue(ctx, append(raw, '\n'))
}

func (sp *StreamProcess) readLoop(cp *claudePipe) {
	cp.loopWg.Add(1)
	go func() {
		defer cp.loopWg.Done()
		cp.sp.ReapOnExit(time.Second)
	}()
	fr := proxysdk.NewFrameReader(cp.sp.Stdout, proxysdk.MaxNDJSONLineBytes)
	for {
		line, err := fr.ReadLine()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = cp.sp.Stop(1 * time.Second)
				cp.sp.CloseOutput()
				cp.stderrWg.Wait()
				sp.handleExit(cp, err)
				return
			}
			select {
			case <-cp.sp.Done():
				cp.sp.CloseOutput()
				cp.stderrWg.Wait()
				waitErr := cp.sp.Wait()
				sp.handleExit(cp, waitErr)
				return
			case <-time.After(3 * time.Second):
				_ = cp.sp.Stop(1 * time.Second)
				cp.sp.CloseOutput()
				cp.stderrWg.Wait()
				sp.handleExit(cp, errors.New("Claude Code closed stdout without exiting"))
				return
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		sp.handleLine(cp, line)
	}
}

func (sp *StreamProcess) handleExit(cp *claudePipe, waitErr error) {
	cp.closeWriter()
	cp.removeMCPConfig()

	sp.mu.Lock()
	isCurrent := sp.pipe == cp
	if !isCurrent {
		sp.mu.Unlock()
		return
	}
	sp.clearIdleTimerLocked()
	sp.pipe = nil
	cp.running = false
	controls := sp.controls
	sp.controls = make(map[string]*pendingControl)
	sp.backgroundTasks = make(map[string]bool)
	turn := sp.turn
	expected := cp.expectedStop.Load()
	var (
		wonFinalize bool
		interrupted bool
		resultErr   string
	)
	if !expected && turn != nil {
		interrupted = turn.interrupted
		resultErr = turn.resultError
		wonFinalize = sp.claimTurnFinalizeLocked(turn)
	} else {
		sp.turn = nil
		sp.permissions = make(map[string]pendingPermission)
	}
	sp.mu.Unlock()

	exitErr := errors.New("Claude Code process exited.")
	if waitErr != nil {
		exitErr = fmt.Errorf("Claude Code process exited: %w", waitErr)
	}
	for _, pc := range controls {
		pc.ch <- controlOutcome{err: exitErr}
	}
	if expected {
		return
	}
	if wonFinalize {
		if interrupted {
			if sp.callbacks.OnTurnCompleted != nil {
				sp.callbacks.OnTurnCompleted("")
			}
		} else {
			msg := exitErr.Error()
			retryable := true
			if resultErr != "" {
				msg = resultErr
				retryable = false
			}
			if sp.callbacks.OnTurnFailed != nil {
				sp.callbacks.OnTurnFailed(msg, retryable)
			}
		}
	}
	if sp.callbacks.OnProcessExit != nil {
		sp.callbacks.OnProcessExit(exitErr)
	}
}

func (sp *StreamProcess) handleLine(cp *claudePipe, line string) {
	sp.mu.Lock()
	isCurrent := sp.pipe == cp
	sp.mu.Unlock()
	if !isCurrent {
		return
	}
	var ev map[string]any
	if json.Unmarshal([]byte(line), &ev) != nil {
		return
	}
	evType, _ := ev["type"].(string)

	if evType == "control_response" {
		resp, _ := ev["response"].(map[string]any)
		if resp == nil {
			return
		}
		reqID, _ := resp["request_id"].(string)
		sp.mu.Lock()
		pc := sp.controls[reqID]
		delete(sp.controls, reqID)
		sp.mu.Unlock()
		if pc == nil {
			return
		}
		if resp["subtype"] == "success" {
			body, _ := resp["response"].(map[string]any)
			if body == nil {
				body = map[string]any{}
			}
			pc.ch <- controlOutcome{resp: body}
		} else {
			errMsg, _ := resp["error"].(string)
			if errMsg == "" {
				errMsg = "Claude Code rejected the control request."
			}
			pc.ch <- controlOutcome{err: proxysdk.ErrRuntimeError(errMsg, false)}
		}
		return
	}

	if evType == "control_request" {
		sp.handleControlRequest(cp, ev)
		return
	}

	if evType == "control_cancel_request" {
		if reqID, ok := ev["request_id"].(string); ok && reqID != "" {
			sp.mu.Lock()
			_, existed := sp.permissions[reqID]
			delete(sp.permissions, reqID)
			sp.mu.Unlock()
			if existed && sp.callbacks.OnPermissionCancelled != nil {
				sp.callbacks.OnPermissionCancelled(reqID)
			}
		}
		return
	}

	if evType == "system" && ev["subtype"] == "init" {
		sp.mu.Lock()
		cp.running = true
		sp.clearIdleTimerLocked()
		m, _ := ev["model"].(string)
		if m != "" {
			sp.detectedModel = m
		}
		sp.mu.Unlock()
		if sp.hostOnly && sp.callbacks.OnToolReport != nil {
			var tools []string
			raw, _ := json.Marshal(ev["tools"])
			if json.Unmarshal(raw, &tools) == nil && tools != nil {
				sp.callbacks.OnToolReport(&tools)
			} else {
				sp.callbacks.OnToolReport(nil)
			}
		}
		if m != "" && sp.callbacks.OnDetectedModel != nil {
			sp.callbacks.OnDetectedModel(m)
		}
		return
	}

	if evType == "system" && ev["subtype"] == "background_tasks_changed" {
		if tasks, ok := ev["tasks"].([]any); ok {
			next := make(map[string]bool)
			for _, rt := range tasks {
				if tm, ok := rt.(map[string]any); ok {
					if tid, ok := tm["task_id"].(string); ok && tid != "" {
						next[tid] = true
					}
				}
			}
			var debugMsg string
			sp.mu.Lock()
			wasBusy := len(sp.backgroundTasks) > 0
			sp.backgroundTasks = next
			if len(next) > 0 {
				sp.clearIdleTimerLocked()
				debugMsg = fmt.Sprintf("[runtime] %d background task(s) running", len(next))
			} else if wasBusy {
				sp.armIdleTimerLocked()
				debugMsg = "[runtime] Background tasks finished"
			}
			sp.mu.Unlock()
			if debugMsg != "" {
				sp.emitDebug(debugMsg)
			}
		}
		return
	}

	if evType == "user" {
		if isReplay, _ := ev["isReplay"].(bool); isReplay {
			sp.handleEcho(ev)
			return
		}
	}

	if evType == "result" {
		sp.mu.Lock()
		cp.running = false
		sp.mu.Unlock()
		sp.handleResult(ev)
		return
	}

	sp.mu.Lock()
	turn := sp.turn
	active := turn != nil && turn.live && !turn.interrupted && !turn.finalized
	sp.mu.Unlock()
	if !active {
		return
	}

	switch evType {
	case "stream_event":
		inner, _ := ev["event"].(map[string]any)
		if inner != nil {
			if parentToolUseID, _ := ev["parent_tool_use_id"].(string); parentToolUseID != "" {
				sp.handleSubagentPartial(cp, parentToolUseID, inner)
			} else {
				sp.handlePartial(turn, inner)
			}
		}
		return

	case "tool_progress":
		sp.handleToolProgress(ev)
		return

	case "system":
		subtype, _ := ev["subtype"].(string)
		switch subtype {
		case "task_started":
			taskID, _ := ev["task_id"].(string)
			toolUseID, _ := ev["tool_use_id"].(string)
			if taskID != "" && toolUseID != "" {
				desc, _ := ev["description"].(string)
				agentType, _ := ev["subagent_type"].(string)
				sp.mu.Lock()
				if cp.agentTasks == nil {
					cp.agentTasks = make(map[string]agentTaskMeta)
				}
				cp.agentTasks[taskID] = agentTaskMeta{
					toolUseID:   toolUseID,
					description: desc,
					agentType:   agentType,
				}
				sp.mu.Unlock()
				if sp.callbacks.OnAgentTask != nil {
					sp.callbacks.OnAgentTask(AgentTaskUpdate{
						TaskID:      taskID,
						ToolUseID:   toolUseID,
						Status:      "running",
						Description: desc,
						AgentType:   agentType,
					})
				}
			}
		case "task_progress":
			taskID, _ := ev["task_id"].(string)
			toolUseID, _ := ev["tool_use_id"].(string)
			desc, _ := ev["description"].(string)
			agentType, _ := ev["subagent_type"].(string)
			summary, _ := ev["summary"].(string)
			lastTool, _ := ev["last_tool_name"].(string)
			usageMap, _ := ev["usage"].(map[string]any)
			sp.mu.Lock()
			known := cp.agentTasks[taskID]
			if toolUseID == "" {
				toolUseID = known.toolUseID
			}
			if desc == "" {
				desc = known.description
			}
			if agentType == "" {
				agentType = known.agentType
			}
			if taskID != "" {
				if cp.agentTasks == nil {
					cp.agentTasks = make(map[string]agentTaskMeta)
				}
				cp.agentTasks[taskID] = agentTaskMeta{
					toolUseID:   toolUseID,
					description: desc,
					agentType:   agentType,
				}
			}
			sp.mu.Unlock()
			if taskID != "" && sp.callbacks.OnAgentTask != nil {
				sp.callbacks.OnAgentTask(AgentTaskUpdate{
					TaskID:       taskID,
					ToolUseID:    toolUseID,
					Status:       "running",
					Description:  desc,
					AgentType:    agentType,
					Summary:      summary,
					LastToolName: lastTool,
					Usage:        usageMap,
				})
			}
		case "task_notification":
			taskID, _ := ev["task_id"].(string)
			sp.mu.Lock()
			known := cp.agentTasks[taskID]
			sp.mu.Unlock()
			toolUseID, _ := ev["tool_use_id"].(string)
			if toolUseID == "" {
				toolUseID = known.toolUseID
			}
			if taskID != "" && toolUseID != "" {
				status := "error"
				if ev["status"] == "completed" {
					status = "done"
				}
				summary, _ := ev["summary"].(string)
				outputFile, _ := ev["output_file"].(string)
				if sp.callbacks.OnAgentTask != nil {
					sp.callbacks.OnAgentTask(AgentTaskUpdate{
						TaskID:      taskID,
						ToolUseID:   toolUseID,
						Status:      status,
						Description: known.description,
						AgentType:   known.agentType,
						Summary:     summary,
						OutputFile:  outputFile,
					})
				}
			}
		case "compact_boundary":
			sp.mu.Lock()
			turn.contextUsed = nil
			sp.mu.Unlock()
			if sp.callbacks.OnUsage != nil {
				sp.callbacks.OnUsage(proxysdk.UsageUpdatedData{HasContext: true, Context: nil})
			}
		case "auto_classifier_denied":
			sp.emitAutoClassifierDenied(ev)
		case "auto_circuit_breaker":
			sp.emitAutoCircuitBreaker(ev)
		}

	case "auto.classifier_denied":
		sp.emitAutoClassifierDenied(ev)

	case "auto.circuit_breaker":
		sp.emitAutoCircuitBreaker(ev)

	case "rate_limit_event":
		if classifyClaudeStreamEvent(ev) == "handled" && sp.callbacks.OnLimitEvent != nil {
			sp.callbacks.OnLimitEvent(ev)
		}

	case "assistant":
		if parentToolUseID, _ := ev["parent_tool_use_id"].(string); parentToolUseID != "" {
			sp.handleSubagentAssistant(cp, parentToolUseID, ev)
		} else {
			sp.handleAssistant(turn, ev)
		}

	case "user":
		if parentToolUseID, _ := ev["parent_tool_use_id"].(string); parentToolUseID != "" {
			return
		}
		toolUseResult := ev["tool_use_result"]
		msg, _ := ev["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		for _, rb := range blocks {
			b, _ := rb.(map[string]any)
			if b == nil || b["type"] != "tool_result" {
				continue
			}
			callID, _ := b["tool_use_id"].(string)
			if callID == "" {
				continue
			}
			isErr, _ := b["is_error"].(bool)
			if sp.callbacks.OnToolResultMeta != nil {
				sp.callbacks.OnToolResultMeta(callID, b["content"], isErr, toolUseResult)
			} else if sp.callbacks.OnToolResult != nil {
				sp.callbacks.OnToolResult(callID, b["content"], isErr)
			}
		}
	}

	if classifyClaudeStreamEvent(ev) == "unknown" {
		key := unknownClaudeEventKey(ev)
		sp.mu.Lock()
		if turn.emittedUnknownKeys == nil {
			turn.emittedUnknownKeys = make(map[string]bool)
		}
		first := !turn.emittedUnknownKeys[key]
		if first {
			turn.emittedUnknownKeys[key] = true
		}
		sp.mu.Unlock()
		if first && sp.callbacks.OnUnknownEvent != nil {
			sp.callbacks.OnUnknownEvent(ev)
		}
	}
}

func (sp *StreamProcess) emitAutoClassifierDenied(ev map[string]any) {
	if sp.callbacks.OnAutoClassifierDenied == nil {
		return
	}
	action, _ := ev["action"].(string)
	reason, _ := ev["reason"].(string)
	consecutive, _ := nonNegInt64(ev["consecutive"])
	total, _ := nonNegInt64(ev["total"])
	sp.callbacks.OnAutoClassifierDenied(action, reason, int(consecutive), int(total))
}

func (sp *StreamProcess) emitAutoCircuitBreaker(ev map[string]any) {
	if sp.callbacks.OnAutoCircuitBreaker == nil {
		return
	}
	trigger, _ := ev["trigger"].(string)
	consecutive, _ := nonNegInt64(ev["consecutive"])
	total, _ := nonNegInt64(ev["total"])
	sp.callbacks.OnAutoCircuitBreaker(trigger, int(consecutive), int(total))
}

var (
	handledStreamEventTypes = map[string]bool{
		"assistant":              true,
		"user":                   true,
		"result":                 true,
		"stream_event":           true,
		"tool_progress":          true,
		"control_request":        true,
		"control_response":       true,
		"control_cancel_request": true,
		"auto.classifier_denied": true,
		"auto.circuit_breaker":   true,
	}
	handledSystemSubtypes = map[string]bool{
		"init":                   true,
		"task_started":           true,
		"task_progress":          true,
		"task_notification":      true,
		"compact_boundary":       true,
		"auto_classifier_denied": true,
		"auto_circuit_breaker":   true,
	}
	ignoredStreamEventTypes = map[string]bool{
		"command_lifecycle": true, // a queued prompt's own bookkeeping
	}
	ignoredSystemSubtypes = map[string]bool{
		"thinking_tokens":          true,
		"task_updated":             true,
		"background_tasks_changed": true,
		"vcs_state_changed":        true,
		"status":                   true,
		"session_title_changed":    true,
		"session_state_changed":    true,
	}
)

func classifyClaudeStreamEvent(ev map[string]any) string {
	evType, _ := ev["type"].(string)
	if evType == "" {
		return "ignored"
	}
	if handledStreamEventTypes[evType] {
		return "handled"
	}
	if ignoredStreamEventTypes[evType] {
		return "ignored"
	}
	if evType == "rate_limit_event" {
		switch claudeLimitStatus(ev) {
		case "":
			return "unknown"
		case claudeLimitAllowed:
			return "ignored"
		}
		return "handled"
	}
	if evType == "system" {
		subtype, _ := ev["subtype"].(string)
		if handledSystemSubtypes[subtype] {
			return "handled"
		}
		if ignoredSystemSubtypes[subtype] {
			return "ignored"
		}
		return "unknown"
	}
	return "unknown"
}

func unknownClaudeEventKey(ev map[string]any) string {
	evType, _ := ev["type"].(string)
	if evType == "" {
		evType = "unknown"
	}
	subtype, _ := ev["subtype"].(string)
	if subtype != "" {
		return evType + ":" + subtype
	}
	return evType
}

// inferContextWindow infers a 1,000,000-token context window when the model ID
// carries an explicit `[1m]` capacity marker.
func inferContextWindow(modelID string) *int64 {
	if strings.Contains(modelID, "[1m]") {
		w := int64(1_000_000)
		return &w
	}
	return nil
}

func (sp *StreamProcess) handleControlRequest(cp *claudePipe, ev map[string]any) {
	reqID, _ := ev["request_id"].(string)
	if reqID == "" {
		return
	}
	req, _ := ev["request"].(map[string]any)
	subtype, _ := req["subtype"].(string)
	if subtype == "can_use_tool" {
		toolName, _ := req["tool_name"].(string)
		if toolName == "" {
			toolName = "unknown"
		}
		input, _ := req["input"].(map[string]any)
		if input == nil {
			input = map[string]any{}
		}
		desc, _ := req["description"].(string)
		if desc == "" {
			desc = fmt.Sprintf("Tool %s requires permission.", toolName)
		}
		suggestions, _ := req["permission_suggestions"].([]any)
		managedRulesOnly, _ := req["allow_managed_permission_rules_only"].(bool)

		sp.mu.Lock()
		active := sp.turn != nil && !sp.turn.interrupted
		if active {
			sp.permissions[reqID] = pendingPermission{
				toolName:              toolName,
				input:                 input,
				permissionSuggestions: suggestions,
				managedRulesOnly:      managedRulesOnly,
			}
		}
		sp.mu.Unlock()

		if !active {
			_ = sp.writeJSON(context.Background(), cp, map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": reqID,
					"response": map[string]any{
						"behavior": "deny",
						"message":  "There is no active Gian turn to approve this action.",
					},
				},
			})
			return
		}
		if sp.hostOnly {
			behavior := "deny"
			for _, srv := range sp.hostServers {
				if proxysdk.HostMCPName(toolName, srv.Name) {
					behavior = "allow"
					break
				}
			}
			_ = sp.RespondPermission(reqID, behavior, nil, "Only Host MCP tools are permitted.")
			return
		}
		if sp.callbacks.OnPermissionRequestMeta != nil {
			sp.callbacks.OnPermissionRequestMeta(reqID, toolName, desc, input, suggestions, managedRulesOnly)
		} else if sp.callbacks.OnPermissionRequest != nil {
			sp.callbacks.OnPermissionRequest(reqID, toolName, desc, input)
		}
		return
	}

	_ = sp.writeJSON(context.Background(), cp, map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "error",
			"request_id": reqID,
			"error":      fmt.Sprintf("Gian does not handle %s requests.", subtype),
		},
	})
}

func (sp *StreamProcess) handleEcho(ev map[string]any) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	turn := sp.turn
	if turn == nil {
		return
	}
	uuid, _ := ev["uuid"].(string)
	if uuid == "" {
		for k := range turn.unconsumed {
			uuid = k
			break
		}
	}
	if uuid == "" || !turn.unconsumed[uuid] {
		return
	}
	delete(turn.unconsumed, uuid)
	if uuid == turn.openingUUID {
		turn.live = true
	}
}

func (sp *StreamProcess) handleToolProgress(ev map[string]any) {
	if sp.callbacks.OnToolProgress == nil {
		return
	}
	toolUseID := firstNonEmptyString(ev, "tool_use_id", "tool_id")
	if toolUseID == "" {
		return
	}
	parentID, _ := ev["parent_tool_use_id"].(string)
	toolName := firstNonEmptyString(ev, "tool_name", "name")
	taskID, _ := ev["task_id"].(string)
	desc, _ := ev["description"].(string)
	text := firstNonEmptyString(ev, "content", "output", "delta", "message", "progress")
	elapsed, hasElapsed := nonNegInt64(ev["elapsed_time_seconds"])
	heartbeat, _ := ev["heartbeat"].(bool)
	sp.callbacks.OnToolProgress(ToolProgressUpdate{
		ToolUseID:          toolUseID,
		ParentToolUseID:    parentID,
		ToolName:           toolName,
		TaskID:             taskID,
		Description:        desc,
		Text:               text,
		ElapsedTimeSeconds: elapsed,
		HasElapsed:         hasElapsed,
		Heartbeat:          heartbeat,
	})
}

func (sp *StreamProcess) resolveSubagentTask(cp *claudePipe, parentToolUseID string) (string, agentTaskMeta) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for taskID, meta := range cp.agentTasks {
		if meta.toolUseID == parentToolUseID {
			return taskID, meta
		}
	}
	return parentToolUseID, agentTaskMeta{toolUseID: parentToolUseID}
}

func (sp *StreamProcess) handleSubagentPartial(cp *claudePipe, parentToolUseID string, inner map[string]any) {
	if sp.callbacks.OnAgentTask == nil {
		return
	}
	if itype, _ := inner["type"].(string); itype != "content_block_delta" {
		return
	}
	delta, _ := inner["delta"].(map[string]any)
	dtype, _ := delta["type"].(string)
	var text string
	switch dtype {
	case "text_delta":
		text, _ = delta["text"].(string)
	case "thinking_delta":
		text, _ = delta["thinking"].(string)
	}
	if strings.TrimSpace(text) == "" {
		return
	}
	taskID, meta := sp.resolveSubagentTask(cp, parentToolUseID)
	sp.callbacks.OnAgentTask(AgentTaskUpdate{
		TaskID:      taskID,
		ToolUseID:   parentToolUseID,
		Status:      "running",
		Description: meta.description,
		AgentType:   meta.agentType,
		Text:        text,
	})
}

func (sp *StreamProcess) handleSubagentAssistant(cp *claudePipe, parentToolUseID string, ev map[string]any) {
	if sp.callbacks.OnAgentTask == nil {
		return
	}
	msg, _ := ev["message"].(map[string]any)
	if msg == nil {
		return
	}
	blocks, _ := msg["content"].([]any)
	var textParts []string
	var lastTool string
	for _, rb := range blocks {
		b, _ := rb.(map[string]any)
		if b == nil {
			continue
		}
		switch b["type"] {
		case "text":
			if s, ok := b["text"].(string); ok && strings.TrimSpace(s) != "" {
				textParts = append(textParts, s)
			}
		case "thinking", "reasoning":
			s := firstNonEmptyString(b, "thinking", "text")
			if strings.TrimSpace(s) != "" {
				textParts = append(textParts, s)
			}
		case "tool_use":
			if name, ok := b["name"].(string); ok && name != "" {
				lastTool = name
			}
		}
	}
	if len(textParts) == 0 && lastTool == "" {
		return
	}
	taskID, meta := sp.resolveSubagentTask(cp, parentToolUseID)
	sp.callbacks.OnAgentTask(AgentTaskUpdate{
		TaskID:       taskID,
		ToolUseID:    parentToolUseID,
		Status:       "running",
		Description:  meta.description,
		AgentType:    meta.agentType,
		LastToolName: lastTool,
		Text:         strings.Join(textParts, "\n"),
	})
}

func (sp *StreamProcess) handlePartial(turn *activeStreamTurn, inner map[string]any) {
	itype, _ := inner["type"].(string)
	if itype == "message_start" {
		msg, _ := inner["message"].(map[string]any)
		mid, _ := msg["id"].(string)
		if mid == "" {
			mid = "msg_" + proxysdk.NewUUID()
		}
		sp.mu.Lock()
		turn.messageID = mid
		sp.mu.Unlock()
		return
	}
	if itype != "content_block_delta" {
		return
	}
	sp.mu.Lock()
	if turn.messageID == "" {
		turn.messageID = "msg_" + proxysdk.NewUUID()
	}
	mid := turn.messageID
	sp.mu.Unlock()

	idx := 0
	if f, ok := inner["index"].(float64); ok {
		idx = int(f)
	}
	itemID := fmt.Sprintf("%s_%d", mid, idx)
	delta, _ := inner["delta"].(map[string]any)
	dtype, _ := delta["type"].(string)
	switch dtype {
	case "text_delta":
		if text, ok := delta["text"].(string); ok && text != "" {
			sp.mu.Lock()
			turn.streamedMessages[mid] = true
			turn.streamedAnyText = true
			sp.mu.Unlock()
			if sp.callbacks.OnTextDelta != nil {
				sp.callbacks.OnTextDelta(itemID, text)
			}
		}
	case "thinking_delta":
		if text, ok := delta["thinking"].(string); ok && text != "" {
			sp.mu.Lock()
			turn.streamedMessages[mid] = true
			sp.mu.Unlock()
			if sp.callbacks.OnReasoningDelta != nil {
				sp.callbacks.OnReasoningDelta(itemID, text)
			}
		}
	}
}

func (sp *StreamProcess) handleAssistant(turn *activeStreamTurn, ev map[string]any) {
	msg, _ := ev["message"].(map[string]any)
	if msg == nil {
		return
	}
	if usage, ok := msg["usage"].(map[string]any); ok {
		if inTok, ok := nonNegInt64(usage["input_tokens"]); ok {
			cacheRead, _ := nonNegInt64(usage["cache_read_input_tokens"])
			cacheCreate, _ := nonNegInt64(usage["cache_creation_input_tokens"])
			used := inTok + cacheRead + cacheCreate
			sp.mu.Lock()
			turn.contextUsed = &used
			if m, ok := msg["model"].(string); ok && m != "" {
				turn.model = m
			}
			sp.mu.Unlock()
			if sp.callbacks.OnUsage != nil {
				sp.callbacks.OnUsage(proxysdk.UsageUpdatedData{
					HasContext: true,
					Context:    &proxysdk.ContextUsage{Used: used},
				})
			}
		}
	}

	mid, _ := msg["id"].(string)
	if mid == "" {
		mid = "msg_" + proxysdk.NewUUID()
	}
	sp.mu.Lock()
	alreadyStreamed := turn.streamedMessages[mid]
	sp.mu.Unlock()

	blocks, _ := msg["content"].([]any)
	for idx, rb := range blocks {
		b, _ := rb.(map[string]any)
		if b == nil {
			continue
		}
		itemID, _ := b["id"].(string)
		if itemID == "" {
			itemID = fmt.Sprintf("%s_%d", mid, idx)
		}
		btype, _ := b["type"].(string)
		switch btype {
		case "text":
			if alreadyStreamed {
				continue
			}
			if text, ok := b["text"].(string); ok && text != "" {
				sp.mu.Lock()
				turn.streamedAnyText = true
				sp.mu.Unlock()
				if sp.callbacks.OnTextDelta != nil {
					sp.callbacks.OnTextDelta(itemID, text)
				}
			}
		case "thinking", "reasoning":
			if alreadyStreamed {
				continue
			}
			text, _ := b["thinking"].(string)
			if text == "" {
				text, _ = b["text"].(string)
			}
			if text != "" && sp.callbacks.OnReasoningDelta != nil {
				sp.callbacks.OnReasoningDelta(itemID, text)
			}
		case "tool_use":
			name, _ := b["name"].(string)
			if name == "" {
				name = "unknown"
			}
			inp, _ := b["input"].(map[string]any)
			if inp == nil {
				inp = map[string]any{}
			}
			if sp.callbacks.OnToolUse != nil {
				sp.callbacks.OnToolUse(itemID, name, inp)
			}
		}
	}
}

func (sp *StreamProcess) handleResult(ev map[string]any) {
	subtype, _ := ev["subtype"].(string)
	resultText, _ := ev["result"].(string)
	termReason, _ := ev["terminal_reason"].(string)
	isErr, _ := ev["is_error"].(bool)
	failed := isErr || termReason == "api_error" || subtype != "success"
	errText := resultText
	if errText == "" {
		if termReason != "" {
			errText = fmt.Sprintf("Claude Code turn failed (%s).", termReason)
		} else {
			errText = "Claude Code turn failed."
		}
	}

	sp.mu.Lock()
	// `modelUsage` in streaming-input mode is a cumulative running total per
	// process (and continues from saved transcript totals on resume). Subtract
	// the previous baseline and advance it on every result, including runs
	// outside the active turn, so tokens are never double-counted.
	resultEv := ev
	if rawMU, ok := ev["modelUsage"].(map[string]any); ok {
		deltaMU := subtractClaudeModelUsage(rawMU, sp.usageBaseline)
		sp.usageBaseline = claudeModelUsageTotals(rawMU)
		copied := make(map[string]any, len(ev))
		for k, v := range ev {
			copied[k] = v
		}
		copied["modelUsage"] = deltaMU
		resultEv = copied
	}

	turn := sp.turn
	if turn == nil || !turn.live {
		if turn != nil && failed {
			turn.resultError = errText
		}
		if turn == nil {
			sp.armIdleTimerLocked()
		}
		sp.mu.Unlock()
		sp.emitDebug("[runtime] Result of a run outside the active turn")
		return
	}
	if turn.interrupted {
		won := sp.claimTurnFinalizeLocked(turn)
		sp.mu.Unlock()
		if won && sp.callbacks.OnTurnCompleted != nil {
			sp.callbacks.OnTurnCompleted("")
		}
		return
	}

	// Emit turn usage if present, keeping at most one conversation delta per turn.
	effectiveModel := turn.model
	if effectiveModel == "" {
		effectiveModel = sp.detectedModel
	}
	if effectiveModel == "" {
		effectiveModel = sp.model
	}
	usageData := parseResultUsage(resultEv, turn.contextUsed, effectiveModel)
	if usageData != nil && usageData.Conversation != nil && usageData.Conversation.Mode == "delta" {
		if turn.conversationDeltaEmitted {
			usageData.Conversation = nil
			if !usageData.HasContext && usageData.Context == nil {
				usageData = nil
			}
		} else {
			turn.conversationDeltaEmitted = true
		}
	}
	if failed {
		turn.resultError = errText
	} else {
		turn.resultError = ""
	}
	if len(turn.unconsumed) > 0 {
		sp.mu.Unlock()
		if usageData != nil && sp.callbacks.OnUsage != nil {
			sp.callbacks.OnUsage(*usageData)
		}
		return
	}
	finalErr := turn.resultError
	streamed := turn.streamedAnyText
	won := sp.claimTurnFinalizeLocked(turn)
	sp.mu.Unlock()

	if !won {
		return
	}

	if usageData != nil && sp.callbacks.OnUsage != nil {
		sp.callbacks.OnUsage(*usageData)
	}
	if finalErr != "" {
		if sp.callbacks.OnTurnFailed != nil {
			sp.callbacks.OnTurnFailed(finalErr, false)
		}
		return
	}
	if sp.callbacks.OnTurnCompleted != nil {
		if streamed {
			sp.callbacks.OnTurnCompleted("")
		} else {
			sp.callbacks.OnTurnCompleted(resultText)
		}
	}
}

func parseResultUsage(ev map[string]any, contextUsed *int64, currentModel string) *proxysdk.UsageUpdatedData {
	var ctxWindow *int64
	var conv *proxysdk.ConversationUsage

	if mu, ok := ev["modelUsage"].(map[string]any); ok {
		if selected, ok := mu[currentModel].(map[string]any); ok && currentModel != "" {
			if w, ok := nonNegInt64(firstNonNil(selected["contextWindow"], selected["context_window"])); ok && w > 0 {
				ctxWindow = &w
			}
		} else if len(mu) == 1 {
			for _, v := range mu {
				if m, ok := v.(map[string]any); ok {
					if w, ok := nonNegInt64(firstNonNil(m["contextWindow"], m["context_window"])); ok && w > 0 {
						ctxWindow = &w
					}
				}
			}
		}
		var inTot, outTot, cacheTot, writeTot int64
		var sawTokens bool
		for _, v := range mu {
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			inV, hasIn := nonNegInt64(firstNonNil(m["inputTokens"], m["input_tokens"]))
			outV, hasOut := nonNegInt64(firstNonNil(m["outputTokens"], m["output_tokens"]))
			if !hasIn || !hasOut {
				continue
			}
			cr, _ := nonNegInt64(firstNonNil(m["cacheReadInputTokens"], m["cache_read_input_tokens"]))
			cc, _ := nonNegInt64(firstNonNil(m["cacheCreationInputTokens"], m["cache_creation_input_tokens"]))
			cached := cr + cc
			inTot += inV + cached
			outTot += outV
			cacheTot += cr
			writeTot += cc
			sawTokens = true
		}
		if sawTokens {
			tot := inTot + outTot
			conv = &proxysdk.ConversationUsage{
				Mode:              "delta",
				InputTokens:       &inTot,
				OutputTokens:      &outTot,
				CachedInputTokens: &cacheTot,
				CacheWriteTokens:  &writeTot,
				TotalTokens:       &tot,
			}
		}
	}

	if conv == nil {
		if u, ok := ev["usage"].(map[string]any); ok {
			inV, hasIn := nonNegInt64(u["input_tokens"])
			outV, hasOut := nonNegInt64(u["output_tokens"])
			if hasIn && hasOut {
				cr, _ := nonNegInt64(u["cache_read_input_tokens"])
				cc, _ := nonNegInt64(u["cache_creation_input_tokens"])
				cached := cr + cc
				inTot := inV + cached
				tot := inTot + outV
				conv = &proxysdk.ConversationUsage{
					Mode:              "delta",
					InputTokens:       &inTot,
					OutputTokens:      &outV,
					CachedInputTokens: &cr,
					CacheWriteTokens:  &cc,
					TotalTokens:       &tot,
				}
			}
		}
	}

	if contextUsed == nil && conv == nil {
		return nil
	}
	if ctxWindow == nil && currentModel != "" {
		ctxWindow = inferContextWindow(currentModel)
	}
	out := &proxysdk.UsageUpdatedData{Conversation: conv}
	if contextUsed != nil {
		out.HasContext = true
		out.Context = &proxysdk.ContextUsage{Used: *contextUsed, Window: ctxWindow}
	}
	return out
}

func firstNonNil(a, b any) any {
	if a != nil {
		return a
	}
	return b
}

var modelUsageCounters = [][2]string{
	{"inputTokens", "input_tokens"},
	{"outputTokens", "output_tokens"},
	{"cacheReadInputTokens", "cache_read_input_tokens"},
	{"cacheCreationInputTokens", "cache_creation_input_tokens"},
}

func claudeModelUsageTotals(modelUsage map[string]any) map[string]map[string]int64 {
	totals := make(map[string]map[string]int64, len(modelUsage))
	for model, raw := range modelUsage {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		counters := make(map[string]int64, len(modelUsageCounters))
		for _, pair := range modelUsageCounters {
			if v, ok := nonNegInt64(firstNonNil(m[pair[0]], m[pair[1]])); ok {
				counters[pair[0]] = v
			}
		}
		totals[model] = counters
	}
	return totals
}

func subtractClaudeModelUsage(modelUsage map[string]any, baseline map[string]map[string]int64) map[string]any {
	delta := make(map[string]any, len(modelUsage))
	for model, raw := range modelUsage {
		m, ok := raw.(map[string]any)
		if !ok {
			delta[model] = raw
			continue
		}
		before := baseline[model]
		reset := false
		for _, pair := range modelUsageCounters {
			if now, ok := nonNegInt64(firstNonNil(m[pair[0]], m[pair[1]])); ok && now < before[pair[0]] {
				reset = true
				break
			}
		}
		entry := make(map[string]any, len(m))
		for k, v := range m {
			entry[k] = v
		}
		for _, pair := range modelUsageCounters {
			for _, key := range pair {
				if now, ok := nonNegInt64(m[key]); ok {
					if reset {
						entry[key] = now
					} else {
						entry[key] = now - before[pair[0]]
					}
				}
			}
		}
		delta[model] = entry
	}
	return delta
}

func nonNegInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n < 0 || n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return n, true
	case int:
		if n < 0 {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func mcpServersEqual(a, b []MCPServer) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].URL != b[i].URL || len(a[i].Headers) != len(b[i].Headers) {
			return false
		}
		for k, v := range a[i].Headers {
			if bv, ok := b[i].Headers[k]; !ok || bv != v {
				return false
			}
		}
	}
	return true
}

func hashLaunchEnv(env []string) string {
	sorted := slices.Clone(env)
	slices.Sort(sorted)
	h := sha256.New()
	for _, entry := range sorted {
		h.Write([]byte(entry))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeTempMCPConfig(servers []MCPServer) (string, error) {
	mcpMap := make(map[string]any, len(servers))
	for _, s := range servers {
		entry := map[string]any{
			"type": "http",
			"url":  s.URL,
		}
		if len(s.Headers) > 0 {
			entry["headers"] = s.Headers
		}
		mcpMap[s.Name] = entry
	}
	raw, err := proxysdk.MarshalCompactJSON(map[string]any{"mcpServers": mcpMap})
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "cc-proxy-mcp-*.json")
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
