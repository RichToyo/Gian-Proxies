package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	ACPProtocolVersion    = 1
	defaultStartupTimeout = 15 * time.Second
	defaultRequestTimeout = 60 * time.Second
	defaultGracefulStop   = 3 * time.Second
	agyToolNameMetaKey    = "gian.dev/agyToolName"
	acpWriteQueueDepth    = 64
)

// ACPInitializeResponse models the ACP v1 initialize result.
type ACPInitializeResponse struct {
	ProtocolVersion   int                   `json:"protocolVersion"`
	AgentInfo         *ACPAgentInfo         `json:"agentInfo,omitempty"`
	AgentCapabilities *ACPAgentCapabilities `json:"agentCapabilities,omitempty"`
	AuthMethods       []ACPAuthMethod       `json:"authMethods,omitempty"`
}

type ACPAgentInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

type ACPAuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

type ACPAgentCapabilities struct {
	LoadSession        bool `json:"loadSession"`
	PromptCapabilities *struct {
		Image bool `json:"image"`
	} `json:"promptCapabilities,omitempty"`
	MCPCapabilities *struct {
		HTTP bool `json:"http"`
	} `json:"mcpCapabilities,omitempty"`
	SessionCapabilities *struct {
		List   any `json:"list,omitempty"`
		Resume any `json:"resume,omitempty"`
		Fork   any `json:"fork,omitempty"`
		Close  any `json:"close,omitempty"`
	} `json:"sessionCapabilities,omitempty"`
}

// ACPConfigOption models an ACP session config option.
type ACPConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"`
	Type         string          `json:"type"`
	CurrentValue any             `json:"currentValue,omitempty"`
	Options      json.RawMessage `json:"options,omitempty"`
}

// ACPSessionNotification models a `session/update` notification payload.
type ACPSessionNotification struct {
	SessionID  string          `json:"sessionId"`
	Update     json.RawMessage `json:"update"`
	Generation int64           `json:"-"`
}

// ACPPermissionOption models one option in `session/request_permission`.
type ACPPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// ACPPermissionRequest models an incoming `session/request_permission` RPC.
type ACPPermissionRequest struct {
	SessionID string                `json:"sessionId"`
	ToolCall  map[string]any        `json:"toolCall"`
	Options   []ACPPermissionOption `json:"options"`
}

// ACPPermissionResponse models our reply to `session/request_permission`.
// Ack (non-serialized) receives the synchronous ACP writer outcome so the
// proxy only commits the approval ledger after confirmed delivery (R2-P1-7).
type ACPPermissionResponse struct {
	Outcome map[string]any `json:"outcome"`
	Ack     chan error     `json:"-"`
}

// ACPError models a JSON-RPC error returned by the ACP server.
type ACPError struct {
	Code    int
	Message string
}

func (e *ACPError) Error() string {
	return fmt.Sprintf("antigravity ACP error (%d): %s", e.Code, e.Message)
}

// ACPTimeoutError reports an ACP RPC deadline expiration.
type ACPTimeoutError struct {
	Method  string
	Timeout time.Duration
}

func (e *ACPTimeoutError) Error() string {
	return fmt.Sprintf("antigravity ACP %s timed out after %s", e.Method, e.Timeout)
}

// ACPClientOptions configures an Antigravity ACP child process client.
type ACPClientOptions struct {
	BinaryPath           string
	CWD                  string
	LaneRoot             string
	Launch               AgyLaunchProfile
	LaunchConfirmTimeout time.Duration
	Qualification        *QualificationConfig
	Env                  []string
	ExtraArgs            []string
	StartupTimeout       time.Duration
	RequestTimeout       time.Duration
	GracefulStop         time.Duration
	OnSessionUpdate      func(n ACPSessionNotification)
	PermissionHandler    func(req ACPPermissionRequest) ACPPermissionResponse
	OnRuntimeStopped     func(gen int64, err error)
	OnGenerationStopped  func(gen int64, err error)
}

type acpPending struct {
	ch           chan acpOutcome
	gen          int64
	mu           sync.Mutex
	timedOut     bool
	delivered    bool
	onLateResult func(int64, json.RawMessage, error)
}

func (p *acpPending) settle(out acpOutcome) {
	p.settleMode(out, true)
}

func (p *acpPending) settleSync(out acpOutcome) {
	p.settleMode(out, false)
}

func (p *acpPending) settleMode(out acpOutcome, asyncLate bool) {
	p.mu.Lock()
	if p.delivered {
		p.mu.Unlock()
		return
	}
	p.delivered = true
	if p.timedOut && p.onLateResult != nil {
		cb := p.onLateResult
		gen := p.gen
		p.mu.Unlock()
		if asyncLate {
			go cb(gen, out.result, out.err)
		} else {
			cb(gen, out.result, out.err)
		}
		return
	}
	p.mu.Unlock()
	p.ch <- out
}

type acpOutcome struct {
	result json.RawMessage
	err    error
}

type acpWriteJob struct {
	line              []byte
	err               chan error
	state             atomic.Int32 // 0=queued, 1=cancelled, 2=writing
	mu                sync.Mutex
	done              bool
	complete          bool
	writeErr          error
	onIncompleteWrite func(error)
}

// acpWriter serializes child stdin writes via a mutex+cond bounded queue so
// concurrent retirement/Stop NEVER panics on a closed channel and timed-out
// queued jobs are cancelled before transmission (R2-P1-12).
type acpWriter struct {
	mu       sync.Mutex
	cond     *sync.Cond
	w        io.WriteCloser
	queue    []*acpWriteJob
	closed   bool
	err      error
	done     chan struct{}
	onBroken func(error)
}

func startACPWriter(w io.WriteCloser) *acpWriter {
	aw := &acpWriter{
		w:    w,
		done: make(chan struct{}),
	}
	aw.cond = sync.NewCond(&aw.mu)
	go aw.loop()
	return aw
}

func (aw *acpWriter) setOnBroken(fn func(error)) {
	aw.mu.Lock()
	aw.onBroken = fn
	aw.mu.Unlock()
}

func (aw *acpWriter) loop() {
	defer close(aw.done)
	for {
		aw.mu.Lock()
		for len(aw.queue) == 0 && !aw.closed {
			aw.cond.Wait()
		}
		if len(aw.queue) == 0 && aw.closed {
			aw.mu.Unlock()
			return
		}
		job := aw.queue[0]
		aw.queue[0] = nil
		aw.queue = aw.queue[1:]
		aw.cond.Broadcast()
		if aw.closed {
			err := aw.err
			if err == nil {
				err = errors.New("antigravity ACP stdin closed")
			}
			aw.mu.Unlock()
			job.err <- err
			continue
		}
		aw.mu.Unlock()

		if !job.state.CompareAndSwap(0, 2) {
			job.err <- context.Canceled
			continue
		}

		n, err := aw.w.Write(job.line)
		complete := err == nil && n == len(job.line)
		if !complete && err == nil {
			err = io.ErrShortWrite
		}
		job.mu.Lock()
		job.done = true
		job.complete = complete
		job.writeErr = err
		failCB := job.onIncompleteWrite
		job.onIncompleteWrite = nil
		job.mu.Unlock()
		job.err <- err
		// R6-P1-1 & R7-P1-1: On ANY incomplete write (0 bytes OR partial frame),
		// transport framing is broken: close transport immediately, settle/remove
		// pending state, and retire the broken generation!
		if !complete {
			aw.mu.Lock()
			brokenCB := aw.onBroken
			aw.onBroken = nil
			aw.mu.Unlock()
			aw.CloseWithError(err)
			if failCB != nil {
				failCB(err)
			}
			if brokenCB != nil {
				go brokenCB(err)
			}
			return
		}
	}
}

func (aw *acpWriter) CloseWithError(err error) {
	if err == nil {
		err = errors.New("antigravity ACP stdin closed")
	}
	aw.mu.Lock()
	if aw.closed {
		aw.mu.Unlock()
		return
	}
	aw.closed = true
	aw.err = err
	remaining := aw.queue
	aw.queue = nil
	aw.cond.Broadcast()
	w := aw.w
	aw.mu.Unlock()

	for _, job := range remaining {
		job.err <- err
	}
	if w != nil {
		_ = w.Close()
	}
}

func (aw *acpWriter) write(ctx context.Context, line []byte) error {
	_, err := aw.writeTracked(ctx, line, nil)
	return err
}

func (aw *acpWriter) writeTracked(ctx context.Context, line []byte, onIncompleteWrite func(error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	job := &acpWriteJob{line: line, err: make(chan error, 1)}

	stopWake := context.AfterFunc(ctx, func() {
		job.state.CompareAndSwap(0, 1)
		aw.mu.Lock()
		aw.cond.Broadcast()
		aw.mu.Unlock()
	})
	defer stopWake()

	aw.mu.Lock()
	for len(aw.queue) >= acpWriteQueueDepth && !aw.closed && ctx.Err() == nil {
		aw.cond.Wait()
	}
	if aw.closed {
		err := aw.err
		if err == nil {
			err = errors.New("antigravity ACP stdin closed")
		}
		aw.mu.Unlock()
		return false, err
	}
	if err := ctx.Err(); err != nil {
		job.state.CompareAndSwap(0, 1)
		aw.mu.Unlock()
		return false, err
	}
	aw.queue = append(aw.queue, job)
	aw.cond.Broadcast()
	aw.mu.Unlock()

	select {
	case err := <-job.err:
		job.mu.Lock()
		complete := job.complete
		job.mu.Unlock()
		return complete, err
	case <-aw.done:
		job.mu.Lock()
		complete := job.complete
		job.mu.Unlock()
		return complete, errors.New("antigravity ACP stdin closed")
	case <-ctx.Done():
		// R5-P1-1: Explicitly distinguish cancelled (state==1, possibly set by
		// context.AfterFunc) from writing (state==2).
		if job.state.CompareAndSwap(0, 1) || job.state.Load() == 1 {
			aw.mu.Lock()
			for i, q := range aw.queue {
				if q == job {
					aw.queue = append(aw.queue[:i], aw.queue[i+1:]...)
					aw.cond.Broadcast()
					break
				}
			}
			aw.mu.Unlock()
			return false, ctx.Err()
		}
		// R6-P1-1 & R7-P1-1: State==2 (writer loop claimed job). ONLY complete-frame
		// writes (n == len(line) && err == nil) count as transmitted; partial or 0-byte
		// failed writes trigger onIncompleteWrite to tear down & settle cleanly!
		job.mu.Lock()
		if job.done {
			complete := job.complete
			job.mu.Unlock()
			return complete, ctx.Err()
		}
		job.onIncompleteWrite = onIncompleteWrite
		job.mu.Unlock()
		return true, ctx.Err()
	}
}

// ACPClient manages one supervised `agy acp` process with generation-fenced
// fail-closed timeout retirement, non-blocking stdin writes, and strict 16 MiB framing.
type ACPClient struct {
	opts ACPClientOptions

	mu           sync.Mutex
	proc         *proxysdk.SupervisedProcess
	writer       *acpWriter
	prepared     *PreparedLaunch
	initResp     *ACPInitializeResponse
	starting     chan struct{}
	generation   int64
	pending      map[string]*acpPending
	nextID       atomic.Int64
	expectedStop bool
}

// NewACPClient creates a new Antigravity ACP client.
func NewACPClient(opts ACPClientOptions) *ACPClient {
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultRequestTimeout
	}
	if opts.GracefulStop <= 0 {
		opts.GracefulStop = defaultGracefulStop
	}
	return &ACPClient{
		opts:    opts,
		pending: make(map[string]*acpPending),
	}
}

// Negotiated returns the current generation's initialize response, if running.
func (c *ACPClient) Negotiated() *ACPInitializeResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initResp
}

// Generation returns the current runtime generation counter (0 if never started).
func (c *ACPClient) Generation() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// RunningGeneration returns the active generation ONLY when a live, initialized
// ACP child process is currently running (returns 0 if stopped/retiring; R6-P1-6).
func (c *ACPClient) RunningGeneration() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proc == nil || c.writer == nil || c.initResp == nil {
		return 0
	}
	return c.generation
}

// EnsureStarted starts the ACP process if not running and runs `initialize`.
func (c *ACPClient) EnsureStarted(ctx context.Context) (*ACPInitializeResponse, error) {
	for {
		c.mu.Lock()
		if c.proc != nil && c.initResp != nil {
			resp := c.initResp
			c.mu.Unlock()
			return resp, nil
		}
		if c.starting != nil {
			ch := c.starting
			c.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		c.starting = ch
		c.expectedStop = false
		c.mu.Unlock()

		resp, err := c.startOnce(ctx)

		c.mu.Lock()
		c.starting = nil
		close(ch)
		c.mu.Unlock()
		return resp, err
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func (c *ACPClient) startOnce(ctx context.Context) (*ACPInitializeResponse, error) {
	baseEnv := c.opts.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	envMap := envSliceToMap(baseEnv)
	home := envMap["HOME"]
	if home == "" || !filepath.IsAbs(home) {
		home, _ = os.UserHomeDir()
	}

	overrides := map[string]*string{
		"GEMINI_HOME":              nil,
		"ANTIGRAVITY_HARNESS_PATH": nil,
		envVarCustomArgs:           nil,
	}
	if IsCLIBinary(c.opts.BinaryPath) {
		overrides[DisableAutoUpdateEnv] = proxysdk.StrPtr("true")
	} else {
		harness, err := pairedHarness(c.opts.BinaryPath)
		if err != nil {
			return nil, proxysdk.ErrRuntimeUnavailable(err.Error(), false)
		}
		gemini, err := legacyGeminiHome(home, envMap[proxysdk.AgentHomeEnv], envMap["GEMINI_HOME"])
		if err != nil {
			return nil, proxysdk.ErrConfigValueInvalid(err.Error())
		}
		overrides["ANTIGRAVITY_HARNESS_PATH"] = &harness
		if gemini != "" {
			overrides["GEMINI_HOME"] = &gemini
		}
	}
	if envMap["GIAN_AGY_SUBSCRIPTION_ONLY"] == "1" && len(c.opts.ExtraArgs) > 0 {
		return nil, proxysdk.ErrRuntimeError("custom launch arguments are not supported in subscription-only mode", false)
	}
	prepared, err := PrepareLaunch(c.opts.BinaryPath, c.opts.Launch, home, c.opts.LaneRoot, envMap, c.opts.Qualification)
	if err != nil {
		return nil, proxysdk.ErrRuntimeError(err.Error(), false)
	}
	args := BuildACPArgs(prepared.Args, c.opts.ExtraArgs)

	env := proxysdk.EnvSlice(baseEnv, overrides)

	prepared.SnapshotLogs()
	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: c.opts.BinaryPath,
		Args:   args,
		Dir:    c.opts.CWD,
		Env:    env,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		prepared.Cleanup()
		return nil, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to spawn Antigravity ACP: %v", err), true)
	}
	aw := startACPWriter(sp.Stdin)

	c.mu.Lock()
	c.generation++
	gen := c.generation
	aw.setOnBroken(func(werr error) {
		c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("Antigravity ACP stdin broken: %v", werr), true), true)
	})
	c.proc = sp
	c.writer = aw
	c.prepared = prepared
	c.initResp = nil
	c.mu.Unlock()

	go func(rc io.ReadCloser) {
		defer func() { _ = rc.Close() }()
		_, _ = io.Copy(io.Discard, rc)
	}(sp.Stderr)
	go c.readLoop(gen, sp, aw)

	initCtx, cancel := context.WithTimeout(ctx, c.opts.StartupTimeout)
	defer cancel()

	raw, err := c.callOnProc(initCtx, sp, aw, gen, "initialize", map[string]any{
		"protocolVersion": ACPProtocolVersion,
		"clientInfo": map[string]any{
			"name":    "gian-antigravity-proxy",
			"title":   "Gian Antigravity Proxy",
			"version": PluginVersion,
		},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}, c.opts.StartupTimeout)
	if err != nil {
		c.retireGeneration(gen, err, false)
		return nil, err
	}

	var resp ACPInitializeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		c.retireGeneration(gen, err, false)
		return nil, proxysdk.ErrRuntimeError("Invalid Antigravity ACP initialize response.", false)
	}
	if resp.ProtocolVersion != ACPProtocolVersion {
		err := proxysdk.ErrRuntimeError(fmt.Sprintf("Unsupported Antigravity ACP protocol version %d.", resp.ProtocolVersion), false)
		c.retireGeneration(gen, err, false)
		return nil, err
	}

	// R2-P0-2: Verify agy actually adopted `--cli_dir_name` settings via PID log file!
	if prepared != nil && prepared.LaneDir != "" {
		if verr := prepared.Verify(initCtx, sp.PID(), c.opts.LaunchConfirmTimeout); verr != nil {
			rerr := proxysdk.ErrRuntimeError(verr.Error(), false)
			c.retireGeneration(gen, rerr, false)
			return nil, rerr
		}
	}

	c.mu.Lock()
	if c.generation == gen && c.proc == sp {
		c.initResp = &resp
	}
	c.mu.Unlock()
	return &resp, nil
}

// Notify sends a JSON-RPC 2.0 notification (NO id, NO response expected).
// Required by ACP v1 for `session/cancel` (P1-2).
func (c *ACPClient) Notify(ctx context.Context, method string, params any) error {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return err
	}
	return c.notifyOnGeneration(ctx, 0, method, params)
}

func (c *ACPClient) notifyOnGeneration(ctx context.Context, gen int64, method string, params any) error {
	c.mu.Lock()
	aw := c.writer
	if gen != 0 && c.generation != gen {
		aw = nil
	}
	c.mu.Unlock()
	if aw == nil {
		return proxysdk.ErrRuntimeUnavailable("Antigravity ACP is not running.", true)
	}
	return c.writeJSON(ctx, aw, map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

// CallBoundedWithLateCleanup sends an ACP JSON-RPC request strictly bounded by ctx.
// It returns (result, latePending, generation, err). latePending is true ONLY when
// the request actually reached the child wire AND a late-settlement callback was
// registered (guaranteed to fire once on late reply or generation retirement; R4-P1-3).
func (c *ACPClient) CallBoundedWithLateCleanup(
	ctx context.Context,
	method string,
	params any,
	onLateResult func(int64, json.RawMessage, error),
) (json.RawMessage, bool, int64, error) {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return nil, false, 0, err
	}
	c.mu.Lock()
	sp := c.proc
	aw := c.writer
	gen := c.generation
	c.mu.Unlock()
	if sp == nil || aw == nil {
		return nil, false, gen, proxysdk.ErrRuntimeUnavailable("Antigravity ACP is not running.", true)
	}
	timeout := c.opts.RequestTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	return c.callOnProcWithLate(ctx, sp, aw, gen, method, params, timeout, onLateResult)
}

// CallBounded sends an ACP JSON-RPC request strictly bounded by ctx (without
// retiring the healthy lane when only a tight caller budget expires; R2-P1-2).
func (c *ACPClient) CallBounded(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, _, _, err := c.CallBoundedWithLateCleanup(ctx, method, params, nil)
	return raw, err
}

// Call sends an ACP JSON-RPC request bounded by timeout (default 60s).
// On transport/RPC timeout (not caller ctx cancellation), the generation is retired fail-closed.
func (c *ACPClient) Call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = c.opts.RequestTimeout
	}

	c.mu.Lock()
	sp := c.proc
	aw := c.writer
	gen := c.generation
	c.mu.Unlock()
	if sp == nil || aw == nil {
		return nil, proxysdk.ErrRuntimeUnavailable("Antigravity ACP is not running.", true)
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	raw, err := c.callOnProc(callCtx, sp, aw, gen, method, params, timeout)
	if err != nil {
		var toErr *ACPTimeoutError
		if errors.As(err, &toErr) && ctx.Err() == nil {
			c.retireGeneration(gen, err, true)
		}
		return nil, err
	}
	return raw, nil
}

// Prompt sends `session/prompt` without the ordinary 60s RPC timeout.
func (c *ACPClient) Prompt(ctx context.Context, params map[string]any) (json.RawMessage, error) {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	sp := c.proc
	aw := c.writer
	gen := c.generation
	c.mu.Unlock()
	if sp == nil || aw == nil {
		return nil, proxysdk.ErrRuntimeUnavailable("Antigravity ACP is not running.", true)
	}
	return c.callOnProc(ctx, sp, aw, gen, "session/prompt", params, 0)
}

// PromptOnGeneration sends `session/prompt` strictly bound to expectedGen so a
// prompt is NEVER sent to a different ACP generation that never opened/resumed
// the native session (R6-P1-6).
func (c *ACPClient) PromptOnGeneration(ctx context.Context, expectedGen int64, params map[string]any) (json.RawMessage, error) {
	return c.promptOnGeneration(ctx, expectedGen, params, nil)
}

func (c *ACPClient) promptOnGeneration(ctx context.Context, expectedGen int64, params map[string]any, sent chan struct{}) (json.RawMessage, error) {
	c.mu.Lock()
	sp := c.proc
	aw := c.writer
	gen := c.generation
	ready := c.initResp != nil
	c.mu.Unlock()
	if sp == nil || aw == nil || !ready || gen != expectedGen {
		if sent != nil {
			close(sent)
		}
		return nil, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation changed before prompt.", true)
	}
	raw, _, _, err := c.callTracked(ctx, sp, aw, expectedGen, "session/prompt", params, 0, nil, sent)
	return raw, err
}

func (c *ACPClient) callOnProc(
	ctx context.Context,
	sp *proxysdk.SupervisedProcess,
	aw *acpWriter,
	gen int64,
	method string,
	params any,
	timeout time.Duration,
) (json.RawMessage, error) {
	raw, _, _, err := c.callOnProcWithLate(ctx, sp, aw, gen, method, params, timeout, nil)
	return raw, err
}

func (c *ACPClient) callOnProcWithLate(
	ctx context.Context,
	sp *proxysdk.SupervisedProcess,
	aw *acpWriter,
	gen int64,
	method string,
	params any,
	timeout time.Duration,
	onLateResult func(int64, json.RawMessage, error),
) (json.RawMessage, bool, int64, error) {
	return c.callTracked(ctx, sp, aw, gen, method, params, timeout, onLateResult, nil)
}

func (c *ACPClient) callTracked(
	ctx context.Context, sp *proxysdk.SupervisedProcess, aw *acpWriter, gen int64,
	method string, params any, timeout time.Duration,
	onLateResult func(int64, json.RawMessage, error), sent chan struct{},
) (json.RawMessage, bool, int64, error) {
	// Release successors on early errors too, never waiting for a prompt reply.
	if sent != nil {
		defer func() {
			if sent != nil {
				close(sent)
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, false, gen, &ACPTimeoutError{Method: method, Timeout: timeout}
		}
		return nil, false, gen, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
	}

	idNum := c.nextID.Add(1)
	idKey := fmt.Sprintf("%d", idNum)
	p := &acpPending{ch: make(chan acpOutcome, 1), gen: gen}

	c.mu.Lock()
	if c.generation != gen || c.proc != sp {
		c.mu.Unlock()
		return nil, false, gen, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended.", true)
	}
	c.pending[idKey] = p
	c.mu.Unlock()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      idNum,
		"method":  method,
		"params":  params,
	}
	// R6-P1-1 & R7-P1-1: If Write is still blocked when caller cancels and later fails
	// with 0 OR partial bytes written, immediately remove pending entry and settle once!
	onIncompleteWrite := func(werr error) {
		c.mu.Lock()
		if c.pending[idKey] == p {
			delete(c.pending, idKey)
		}
		c.mu.Unlock()
		p.settleSync(acpOutcome{err: proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("write %s failed: %v", method, werr), true)})
	}
	wroteToWire, err := c.writeJSONTracked(ctx, aw, req, onIncompleteWrite)
	if sent != nil {
		close(sent)
		sent = nil
	}
	if err != nil {
		if wroteToWire && onLateResult != nil {
			p.mu.Lock()
			alreadyDelivered := p.delivered
			if !alreadyDelivered {
				p.timedOut = true
				p.onLateResult = onLateResult
			}
			p.mu.Unlock()
			if alreadyDelivered {
				out := <-p.ch
				// R6-P1-1: If already settled with a write error / empty result (e.g. 0-byte Write failure),
				// do NOT register latePending=true so caller cleans up synchronously!
				if out.err != nil || len(out.result) == 0 {
					c.mu.Lock()
					if c.pending[idKey] == p {
						delete(c.pending, idKey)
					}
					c.mu.Unlock()
					if errors.Is(err, context.DeadlineExceeded) {
						return nil, false, gen, &ACPTimeoutError{Method: method, Timeout: timeout}
					}
					if errors.Is(err, context.Canceled) {
						return nil, false, gen, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
					}
					return nil, false, gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("write %s failed: %v", method, err), true)
				}
				go onLateResult(gen, out.result, out.err)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, true, gen, &ACPTimeoutError{Method: method, Timeout: timeout}
			}
			if errors.Is(err, context.Canceled) {
				return nil, true, gen, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
			}
			return nil, true, gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("write %s failed: %v", method, err), true)
		}
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, false, gen, &ACPTimeoutError{Method: method, Timeout: timeout}
		}
		if errors.Is(err, context.Canceled) {
			return nil, false, gen, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
		}
		return nil, false, gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("write %s failed: %v", method, err), true)
	}

	select {
	case out := <-p.ch:
		return out.result, false, gen, out.err
	case <-ctx.Done():
		p.mu.Lock()
		alreadyDelivered := p.delivered
		lateRegistered := false
		if !alreadyDelivered && onLateResult != nil {
			p.timedOut = true
			p.onLateResult = onLateResult
			lateRegistered = true
		}
		p.mu.Unlock()

		if alreadyDelivered {
			out := <-p.ch
			if onLateResult != nil {
				lateRegistered = true
				go onLateResult(gen, out.result, out.err)
			}
		} else if onLateResult == nil {
			c.mu.Lock()
			delete(c.pending, idKey)
			c.mu.Unlock()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, lateRegistered, gen, &ACPTimeoutError{Method: method, Timeout: timeout}
		}
		return nil, lateRegistered, gen, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
	}
}

func (c *ACPClient) writeJSON(ctx context.Context, aw *acpWriter, v any) error {
	_, err := c.writeJSONTracked(ctx, aw, v, nil)
	return err
}

func (c *ACPClient) writeJSONTracked(ctx context.Context, aw *acpWriter, v any, onZeroFailed func(error)) (bool, error) {
	raw, err := proxysdk.MarshalCompactJSON(v)
	if err != nil {
		return false, err
	}
	if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
		return false, proxysdk.ErrRuntimeError("Outbound ACP frame exceeds 16 MiB limit.", false)
	}
	return aw.writeTracked(ctx, append(raw, '\n'), onZeroFailed)
}

func (c *ACPClient) readLoop(gen int64, sp *proxysdk.SupervisedProcess, aw *acpWriter) {
	defer func() { _ = sp.Stdout.Close() }()
	fr := proxysdk.NewFrameReader(sp.Stdout, proxysdk.MaxNDJSONLineBytes)
	for {
		line, err := fr.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				waitErr := sp.Wait()
				msg := "Antigravity ACP exited."
				if waitErr != nil {
					msg = fmt.Sprintf("Antigravity ACP exited: %v", waitErr)
				}
				c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable(msg, true), true)
				return
			}
			c.retireGeneration(gen, proxysdk.ErrRuntimeError(err.Error(), true), true)
			return
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		c.handleLine(gen, sp, aw, line)
	}
}

func (c *ACPClient) handleLine(gen int64, sp *proxysdk.SupervisedProcess, aw *acpWriter, line string) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return
	}

	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	if hasID && msg.Method == "" {
		idKey := normalizeACPID(msg.ID)
		c.mu.Lock()
		p := c.pending[idKey]
		delete(c.pending, idKey)
		c.mu.Unlock()
		if p == nil {
			return
		}
		if msg.Error != nil {
			p.settle(acpOutcome{err: &ACPError{Code: msg.Error.Code, Message: msg.Error.Message}})
		} else {
			p.settle(acpOutcome{result: msg.Result})
		}
		return
	}

	c.mu.Lock()
	active := c.generation == gen && c.proc == sp
	c.mu.Unlock()
	if !active {
		return
	}

	if msg.Method == "session/update" && c.opts.OnSessionUpdate != nil {
		var notif ACPSessionNotification
		if err := json.Unmarshal(msg.Params, &notif); err == nil {
			notif.Generation = gen
			c.opts.OnSessionUpdate(notif)
		}
		return
	}

	if hasID && msg.Method == "session/request_permission" {
		go c.handlePermissionRequest(gen, sp, aw, msg.ID, msg.Params)
		return
	}

	if hasID && msg.Method != "" {
		var parsedID any
		_ = json.Unmarshal(msg.ID, &parsedID)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.writeJSON(ctx, aw, map[string]any{
			"jsonrpc": "2.0",
			"id":      parsedID,
			"error": map[string]any{
				"code":    proxysdk.CodeMethodNotFound,
				"message": "Unsupported client callback method.",
			},
		})
	}
}

func (c *ACPClient) handlePermissionRequest(gen int64, sp *proxysdk.SupervisedProcess, aw *acpWriter, rawID, rawParams json.RawMessage) {
	var req ACPPermissionRequest
	if err := json.Unmarshal(rawParams, &req); err != nil {
		return
	}
	if req.ToolCall != nil {
		meta, _ := req.ToolCall["_meta"].(map[string]any)
		if meta != nil {
			delete(meta, agyToolNameMetaKey)
		}
		if name, ok := req.ToolCall["name"].(string); ok && name != "" {
			if meta == nil {
				meta = make(map[string]any)
				req.ToolCall["_meta"] = meta
			}
			meta[agyToolNameMetaKey] = name
		}
	}

	resp := ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	if c.opts.PermissionHandler != nil {
		resp = c.opts.PermissionHandler(req)
	}

	c.mu.Lock()
	stillCurrent := c.generation == gen && c.proc == sp
	c.mu.Unlock()
	if !stillCurrent {
		if resp.Ack != nil {
			resp.Ack <- proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended before permission reply.", true)
		}
		return
	}

	var parsedID any
	_ = json.Unmarshal(rawID, &parsedID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	writeErr := c.writeJSON(ctx, aw, map[string]any{
		"jsonrpc": "2.0",
		"id":      parsedID,
		"result":  resp,
	})
	if resp.Ack != nil {
		resp.Ack <- writeErr
	}
}

func (c *ACPClient) retireGeneration(gen int64, cause error, notify bool) {
	c.mu.Lock()
	if c.generation != gen || c.proc == nil {
		c.mu.Unlock()
		return
	}
	sp := c.proc
	aw := c.writer
	prep := c.prepared
	c.proc = nil
	c.writer = nil
	c.prepared = nil
	c.initResp = nil
	pending := c.pending
	c.pending = make(map[string]*acpPending)
	expected := c.expectedStop
	c.mu.Unlock()

	for _, p := range pending {
		p.settle(acpOutcome{err: cause})
	}
	if aw != nil {
		aw.CloseWithError(cause)
	}
	_ = sp.Stop(c.opts.GracefulStop)
	prep.Cleanup()

	if c.opts.OnGenerationStopped != nil {
		c.opts.OnGenerationStopped(gen, cause)
	}
	if notify && !expected && c.opts.OnRuntimeStopped != nil {
		c.opts.OnRuntimeStopped(gen, cause)
	}
}

// Stop retires the active generation and reaps its entire process group.
func (c *ACPClient) Stop() error {
	c.mu.Lock()
	c.expectedStop = true
	gen := c.generation
	sp := c.proc
	aw := c.writer
	prep := c.prepared
	c.proc = nil
	c.writer = nil
	c.prepared = nil
	c.initResp = nil
	pending := c.pending
	c.pending = make(map[string]*acpPending)
	c.mu.Unlock()

	stopErr := proxysdk.ErrCancelled("Antigravity ACP stopped.")
	for _, p := range pending {
		p.settle(acpOutcome{err: stopErr})
	}
	if aw != nil {
		aw.CloseWithError(stopErr)
	}
	var err error
	if sp != nil {
		err = sp.Stop(c.opts.GracefulStop)
	}
	prep.Cleanup()
	if gen > 0 && c.opts.OnGenerationStopped != nil {
		c.opts.OnGenerationStopped(gen, stopErr)
	}
	return err
}

func normalizeACPID(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return fmt.Sprintf("%d", n)
	}
	return strings.TrimSpace(string(raw))
}
