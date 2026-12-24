package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	defaultStartupTimeout   = 30 * time.Second
	defaultRPCTimeout       = 60 * time.Second
	defaultHistoryTimeout   = 300 * time.Second
	defaultInterruptTimeout = 20 * time.Second
	defaultProbeTimeout     = 20 * time.Second
	defaultTerminateGrace   = 2 * time.Second
	defaultAutoReplyTimeout = 5 * time.Second
	maxStderrLines          = 40
	maxStderrBytes          = 8192
	writeQueueDepth         = 64
)

var (
	unsupportedStdio      = regexp.MustCompile(`(?i)(unexpected|unrecognized|unknown) (argument|option)[^\n]*--listen|(invalid|unsupported)[^\n]*stdio://`)
	threadStartedMethodRe = regexp.MustCompile(`"method"\s*:\s*"thread/started"`)
	threadStartedFieldRe  = regexp.MustCompile(`"thread"\s*:`)
)

// ServerRequest represents an incoming JSON-RPC request from codex app-server
// (e.g., command/file/permission approval or tool user input elicitation).
type ServerRequest struct {
	Gen    int64
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// AppServerNotification represents an incoming notification from codex app-server.
type AppServerNotification struct {
	Gen    int64
	Method string
	Params json.RawMessage
}

// AppServerOptions configures the Codex app-server stdio client.
type AppServerOptions struct {
	BinaryPath       string
	ExtraArgs        []string
	Env              []string
	ClientVersion    string
	StartupTimeout   time.Duration
	RPCTimeout       time.Duration
	ProbeTimeout     time.Duration
	TerminateGrace   time.Duration
	AutoReplyTimeout time.Duration
	OnNotification   func(n AppServerNotification)
	OnServerRequest  func(req ServerRequest)
	OnRuntimeFailure func(gen int64, err error)
}

type pendingRPC struct {
	ch chan rpcOutcome
}

type rpcOutcome struct {
	result json.RawMessage
	err    error
}

type writeJob struct {
	line      []byte
	err       chan error // nil for non-blocking auto-reply jobs (R10-P1-2)
	autoReply bool
	deadline  time.Time
	cancelled atomic.Bool
}

// procWriter serializes child stdin writes through a mutex+cond bounded queue
// so concurrent retirement/Stop NEVER panics on a closed channel, timed-out
// queued RPC jobs are cancelled before ever touching the child pipe (R2-P1-12),
// and automatic replies use bounded non-blocking enqueue with a single
// generation-scoped watchdog that retires the transport on backpressure or
// delivery timeout without spawning per-request goroutines (R10-P1-2).
type procWriter struct {
	mu               sync.Mutex
	cond             *sync.Cond
	w                io.WriteCloser
	queue            []*writeJob
	inFlightJob      *writeJob
	deadlineTimer    *time.Timer
	autoReplyTimeout time.Duration
	onBroken         func(error)
	brokenOnce       sync.Once
	closed           bool
	err              error
	done             chan struct{}
}

func startProcWriter(w io.WriteCloser) *procWriter {
	return startProcWriterWithOptions(w, defaultAutoReplyTimeout, nil)
}

func startProcWriterWithOptions(w io.WriteCloser, autoReplyTimeout time.Duration, onBroken func(error)) *procWriter {
	if autoReplyTimeout <= 0 {
		autoReplyTimeout = defaultAutoReplyTimeout
	}
	pw := &procWriter{
		w:                w,
		autoReplyTimeout: autoReplyTimeout,
		onBroken:         onBroken,
		done:             make(chan struct{}),
	}
	pw.cond = sync.NewCond(&pw.mu)
	go pw.loop()
	return pw
}

func (pw *procWriter) setOnBroken(fn func(error)) {
	pw.mu.Lock()
	pw.onBroken = fn
	pw.mu.Unlock()
}

func (pw *procWriter) earliestAutoDeadlineLocked() time.Time {
	var earliest time.Time
	if pw.inFlightJob != nil && pw.inFlightJob.autoReply && !pw.inFlightJob.deadline.IsZero() {
		earliest = pw.inFlightJob.deadline
	}
	for _, j := range pw.queue {
		if j != nil && j.autoReply && !j.deadline.IsZero() {
			if earliest.IsZero() || j.deadline.Before(earliest) {
				earliest = j.deadline
			}
		}
	}
	return earliest
}

func (pw *procWriter) refreshDeadlineTimerLocked() {
	if pw.deadlineTimer != nil {
		pw.deadlineTimer.Stop()
		pw.deadlineTimer = nil
	}
	if pw.closed {
		return
	}
	earliest := pw.earliestAutoDeadlineLocked()
	if earliest.IsZero() {
		return
	}
	wait := time.Until(earliest)
	if wait < 0 {
		wait = 0
	}
	pw.deadlineTimer = time.AfterFunc(wait, pw.onAutoDeadlineFired)
}

func (pw *procWriter) onAutoDeadlineFired() {
	pw.mu.Lock()
	if pw.closed {
		pw.mu.Unlock()
		return
	}
	earliest := pw.earliestAutoDeadlineLocked()
	if earliest.IsZero() || time.Now().Before(earliest) {
		pw.refreshDeadlineTimerLocked()
		pw.mu.Unlock()
		return
	}
	timeout := pw.autoReplyTimeout
	pw.mu.Unlock()
	pw.failAndClose(fmt.Errorf("automatic server-request reply timed out after %s under stdin backpressure", timeout))
}

func (pw *procWriter) failAndClose(err error) {
	if err == nil {
		err = errors.New("app-server stdin delivery failed")
	}
	pw.CloseWithError(err)
	pw.brokenOnce.Do(func() {
		pw.mu.Lock()
		cb := pw.onBroken
		pw.mu.Unlock()
		if cb != nil {
			go cb(err)
		}
	})
}

func (pw *procWriter) loop() {
	defer close(pw.done)
	for {
		pw.mu.Lock()
		for len(pw.queue) == 0 && !pw.closed {
			pw.cond.Wait()
		}
		if len(pw.queue) == 0 && pw.closed {
			pw.mu.Unlock()
			return
		}
		job := pw.queue[0]
		pw.queue[0] = nil
		pw.queue = pw.queue[1:]
		pw.cond.Broadcast()
		if pw.closed {
			err := pw.err
			if err == nil {
				err = errors.New("app-server stdin closed")
			}
			pw.mu.Unlock()
			if job.err != nil {
				job.err <- err
			}
			continue
		}
		pw.inFlightJob = job
		pw.refreshDeadlineTimerLocked()
		pw.mu.Unlock()

		// R2-P1-12: Never transmit a caller-cancelled RPC job.
		if job.cancelled.Load() {
			pw.mu.Lock()
			pw.inFlightJob = nil
			pw.refreshDeadlineTimerLocked()
			pw.mu.Unlock()
			if job.err != nil {
				job.err <- context.Canceled
			}
			continue
		}

		n, err := pw.w.Write(job.line)
		if err == nil && n != len(job.line) {
			err = io.ErrShortWrite
		}
		pw.mu.Lock()
		pw.inFlightJob = nil
		pw.refreshDeadlineTimerLocked()
		pw.mu.Unlock()
		if job.err != nil {
			job.err <- err
		}
		if err != nil {
			pw.failAndClose(err)
			return
		}
	}
}

func (pw *procWriter) CloseWithError(err error) {
	if err == nil {
		err = errors.New("app-server stdin closed")
	}
	pw.mu.Lock()
	if pw.closed {
		pw.mu.Unlock()
		return
	}
	pw.closed = true
	pw.err = err
	if pw.deadlineTimer != nil {
		pw.deadlineTimer.Stop()
		pw.deadlineTimer = nil
	}
	remaining := pw.queue
	pw.queue = nil
	pw.cond.Broadcast()
	w := pw.w
	pw.mu.Unlock()

	for _, job := range remaining {
		if job.err != nil {
			job.err <- err
		}
	}
	if w != nil {
		_ = w.Close()
	}
}

// enqueueAuto enqueues a generation-scoped automatic reply without blocking the
// reader loop and without spawning any per-request goroutine (R10-P1-2). If the
// bounded queue is full or the writer is closed, it immediately retires/closes
// the transport rather than silently dropping the reply.
func (pw *procWriter) enqueueAuto(line []byte) error {
	pw.mu.Lock()
	if pw.closed {
		err := pw.err
		if err == nil {
			err = errors.New("app-server stdin closed")
		}
		pw.mu.Unlock()
		return err
	}
	if len(pw.queue) >= writeQueueDepth {
		pw.mu.Unlock()
		err := fmt.Errorf("automatic server-request reply queue full (%d)", writeQueueDepth)
		pw.failAndClose(err)
		return err
	}
	job := &writeJob{
		line:      line,
		autoReply: true,
		deadline:  time.Now().Add(pw.autoReplyTimeout),
	}
	pw.queue = append(pw.queue, job)
	pw.refreshDeadlineTimerLocked()
	pw.cond.Broadcast()
	pw.mu.Unlock()
	return nil
}

func (pw *procWriter) write(ctx context.Context, line []byte) error {
	return pw.writeMode(ctx, line, false)
}

// writeFailClosed writes a frame that MUST NOT silently land after caller
// timeout/cancellation (explicit approval/elicitation replies; R11-P1-3).
// If ctx expires or cancels while waiting/queued/in-flight, it immediately
// closes the pipe and fires onBroken to retire the transport generation so the
// timed-out frame can never be delivered later!
func (pw *procWriter) writeFailClosed(ctx context.Context, line []byte) error {
	return pw.writeMode(ctx, line, true)
}

func (pw *procWriter) writeMode(ctx context.Context, line []byte, failClosedOnCancel bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	job := &writeJob{line: line, err: make(chan error, 1)}

	// Stop waiting on full queue if ctx cancels.
	stopWake := context.AfterFunc(ctx, func() {
		job.cancelled.Store(true)
		pw.mu.Lock()
		pw.cond.Broadcast()
		pw.mu.Unlock()
	})
	defer stopWake()

	pw.mu.Lock()
	for len(pw.queue) >= writeQueueDepth && !pw.closed && ctx.Err() == nil {
		pw.cond.Wait()
	}
	if pw.closed {
		err := pw.err
		if err == nil {
			err = errors.New("app-server stdin closed")
		}
		pw.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		job.cancelled.Store(true)
		pw.mu.Unlock()
		if failClosedOnCancel {
			pw.failAndClose(fmt.Errorf("explicit server-request reply failed: %w", err))
		}
		return err
	}
	pw.queue = append(pw.queue, job)
	pw.cond.Broadcast()
	pw.mu.Unlock()

	select {
	case err := <-job.err:
		if err != nil && failClosedOnCancel {
			pw.failAndClose(fmt.Errorf("explicit server-request reply failed: %w", err))
		}
		return err
	case <-pw.done:
		return errors.New("app-server stdin closed")
	case <-ctx.Done():
		job.cancelled.Store(true)
		// Best-effort remove from queue if still pending so it never lingers.
		pw.mu.Lock()
		for i, q := range pw.queue {
			if q == job {
				pw.queue = append(pw.queue[:i], pw.queue[i+1:]...)
				pw.cond.Broadcast()
				break
			}
		}
		pw.mu.Unlock()
		if failClosedOnCancel {
			// R11-P1-3: Close pipe and retire generation immediately so an in-flight
			// blocked Write cannot later land and contradict a retry!
			pw.failAndClose(fmt.Errorf("explicit server-request reply failed: %w", ctx.Err()))
		}
		return ctx.Err()
	}
}

// AppServerError wraps an error response returned by codex app-server.
type AppServerError struct {
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *AppServerError) Error() string {
	return fmt.Sprintf("codex app-server error (%d): %s", e.Code, e.Message)
}

// AppServerTimeoutError indicates an app-server RPC exceeded its deadline.
type AppServerTimeoutError struct {
	Method  string
	Timeout time.Duration
}

func (e *AppServerTimeoutError) Error() string {
	return fmt.Sprintf("codex app-server %s timed out after %s", e.Method, e.Timeout)
}

// AppServerClient supervises one shared `codex app-server --listen stdio://` process.
type AppServerClient struct {
	opts AppServerOptions

	mu          sync.Mutex
	proc        *proxysdk.SupervisedProcess
	writer      *procWriter
	started     bool
	starting    chan struct{}
	startErr    error
	generation  int64
	pending     map[string]*pendingRPC
	probingGen  int64
	stderrLines []string
	stderrBytes int
	nextID      atomic.Int64
	closed      bool
}

// NewAppServerClient constructs a lazy Codex app-server supervisor.
func NewAppServerClient(opts AppServerOptions) *AppServerClient {
	if opts.ClientVersion == "" {
		opts.ClientVersion = PluginVersion
	}
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.RPCTimeout <= 0 {
		opts.RPCTimeout = defaultRPCTimeout
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = defaultProbeTimeout
	}
	if opts.TerminateGrace <= 0 {
		opts.TerminateGrace = defaultTerminateGrace
	}
	if opts.AutoReplyTimeout <= 0 {
		opts.AutoReplyTimeout = defaultAutoReplyTimeout
	}
	return &AppServerClient{
		opts:    opts,
		pending: make(map[string]*pendingRPC),
	}
}

// Generation returns the current live app-server generation number.
func (c *AppServerClient) Generation() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// EnsureStarted lazily spawns `codex app-server --listen stdio://` and performs
// the initialize -> initialized handshake.
func (c *AppServerClient) EnsureStarted(ctx context.Context) error {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return proxysdk.ErrCancelled("Codex runtime is closed.")
		}
		if c.started && c.proc != nil {
			c.mu.Unlock()
			return nil
		}
		if c.starting != nil {
			waitCh := c.starting
			c.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		startCh := make(chan struct{})
		c.starting = startCh
		c.startErr = nil
		c.mu.Unlock()

		err := c.startOnce(ctx)

		c.mu.Lock()
		c.startErr = err
		c.starting = nil
		close(startCh)
		c.mu.Unlock()
		return err
	}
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

// BuildAppServerArgs constructs the exact `codex app-server` CLI argument list.
// User global flags precede the `app-server` subcommand.
func BuildAppServerArgs(extraArgs []string) []string {
	managed := []string{"-c", "check_for_update_on_startup=false", "app-server", "--listen", "stdio://"}
	if len(extraArgs) == 0 {
		return managed
	}
	out := make([]string, 0, len(extraArgs)+len(managed))
	out = append(out, extraArgs...)
	out = append(out, managed...)
	return out
}

func (c *AppServerClient) startOnce(ctx context.Context) error {
	args := BuildAppServerArgs(c.opts.ExtraArgs)
	env := c.opts.Env
	if env == nil {
		env = os.Environ()
	}

	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: c.opts.BinaryPath,
		Args:   args,
		Env:    env,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to spawn Codex CLI: %v", err), true)
	}
	pw := startProcWriterWithOptions(sp.Stdin, c.opts.AutoReplyTimeout, nil)

	c.mu.Lock()
	c.generation++
	gen := c.generation
	pw.setOnBroken(func(werr error) {
		c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("Codex app-server stdin delivery failed: %v", werr), true), true)
	})
	c.proc = sp
	c.writer = pw
	c.stderrLines = nil
	c.stderrBytes = 0
	c.mu.Unlock()

	go c.readStderr(gen, sp.Stderr)
	go c.readStdout(gen, sp)

	initCtx, cancel := context.WithTimeout(ctx, c.opts.StartupTimeout)
	defer cancel()

	_, err = c.callOnProc(initCtx, sp, pw, gen, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "codex-proxy",
			"version": c.opts.ClientVersion,
		},
		"capabilities": map[string]any{
			"experimentalApi":    true,
			"requestAttestation": false,
		},
	}, c.opts.StartupTimeout)
	if err != nil {
		c.retireGeneration(gen, err, false)
		return c.enrichError(err)
	}

	if err := c.sendRawOnProc(initCtx, pw, map[string]any{
		"method": "initialized",
	}); err != nil {
		c.retireGeneration(gen, err, false)
		return c.enrichError(err)
	}

	c.mu.Lock()
	if c.generation == gen && c.proc == sp {
		c.started = true
	}
	c.mu.Unlock()
	return nil
}

// EnsureStartedGen ensures the app-server process is started and returns the
// exact live runtime generation number so callers can bind turn/session state
// BEFORE transmitting RPCs (R12-P1-3).
func (c *AppServerClient) EnsureStartedGen(ctx context.Context) (int64, error) {
	if err := c.EnsureStarted(ctx); err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proc == nil || c.writer == nil || !c.started {
		return 0, proxysdk.ErrRuntimeUnavailable("Codex app-server is not running.", true)
	}
	return c.generation, nil
}

// Call invokes a JSON-RPC method on codex app-server with optional timeout.
// On non-startup timeout, triggers an asynchronous deduplicated `config/read`
// liveness probe matching codex-app-server-client.ts:830-845, retiring the
// generation only if the liveness probe itself times out.
func (c *AppServerClient) Call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	res, _, err := c.CallWithGen(ctx, method, params, timeout)
	return res, err
}

// CallWithGen invokes a JSON-RPC method and also returns the exact runtime
// generation on which the RPC was executed (R11-P1-1).
func (c *AppServerClient) CallWithGen(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, int64, error) {
	gen, err := c.EnsureStartedGen(ctx)
	if err != nil {
		return nil, 0, err
	}
	res, err := c.CallPinned(ctx, gen, method, params, timeout)
	return res, gen, err
}

// CallPinned executes an RPC strictly on expectedGen WITHOUT ever spawning a
// replacement process if expectedGen is dead, retiring, or mismatched. Used for
// turn/start, turn/steer, turn/interrupt, and all turn-scoped RPCs (R12-P1-3, R12-P1-4).
func (c *AppServerClient) CallPinned(ctx context.Context, expectedGen int64, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = c.opts.RPCTimeout
	}
	c.mu.Lock()
	if expectedGen == 0 || c.generation != expectedGen || c.proc == nil || c.writer == nil || !c.started {
		c.mu.Unlock()
		return nil, proxysdk.ErrRuntimeUnavailable("Codex app-server generation is no longer active.", true)
	}
	sp := c.proc
	pw := c.writer
	c.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := c.callOnProc(callCtx, sp, pw, expectedGen, method, params, timeout)
	if err != nil {
		var toErr *AppServerTimeoutError
		if errors.As(err, &toErr) {
			c.triggerLivenessProbe(expectedGen, sp, pw, toErr)
		}
		return nil, err
	}
	return res, nil
}

func (c *AppServerClient) triggerLivenessProbe(gen int64, sp *proxysdk.SupervisedProcess, pw *procWriter, cause *AppServerTimeoutError) {
	c.mu.Lock()
	if c.generation != gen || c.proc != sp || c.probingGen == gen {
		c.mu.Unlock()
		return
	}
	c.probingGen = gen
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			if c.probingGen == gen {
				c.probingGen = 0
			}
			c.mu.Unlock()
		}()
		probeCtx, cancel := context.WithTimeout(context.Background(), c.opts.ProbeTimeout)
		defer cancel()
		_, err := c.callOnProc(probeCtx, sp, pw, gen, "config/read", map[string]any{"includeLayers": false}, c.opts.ProbeTimeout)
		// Retire ONLY when the liveness probe itself times out (TS parity).
		var probeTimeout *AppServerTimeoutError
		if errors.As(err, &probeTimeout) {
			c.retireGeneration(gen, fmt.Errorf("Codex app-server stopped answering: %s A liveness probe got no reply within %s.", cause.Error(), c.opts.ProbeTimeout), true)
		}
	}()
}

func (c *AppServerClient) callOnProc(
	ctx context.Context,
	sp *proxysdk.SupervisedProcess,
	pw *procWriter,
	gen int64,
	method string,
	params any,
	timeout time.Duration,
) (json.RawMessage, error) {
	idNum := c.nextID.Add(1)
	idKey := fmt.Sprintf("n:%d", idNum)
	p := &pendingRPC{ch: make(chan rpcOutcome, 1)}

	c.mu.Lock()
	if c.generation != gen || c.proc != sp {
		c.mu.Unlock()
		return nil, proxysdk.ErrRuntimeUnavailable("Codex app-server generation ended.", true)
	}
	c.pending[idKey] = p
	c.mu.Unlock()

	payload := map[string]any{
		"id":     idNum,
		"method": method,
	}
	if params != nil {
		payload["params"] = params
	}
	if err := c.sendRawOnProc(ctx, pw, payload); err != nil {
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &AppServerTimeoutError{Method: method, Timeout: timeout}
		}
		if errors.Is(err, context.Canceled) {
			return nil, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
		}
		return nil, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("write %s failed: %v", method, err), true)
	}

	select {
	case out := <-p.ch:
		return out.result, out.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &AppServerTimeoutError{Method: method, Timeout: timeout}
		}
		return nil, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
	}
}

// ActiveGeneration returns the currently running runtime generation, or 0 if no
// active writer/transport is live (R10-P1-1, R10-P1-2).
func (c *AppServerClient) ActiveGeneration() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writer == nil {
		return 0
	}
	return c.generation
}

// ReadyGeneration returns the active generation ONLY once initialization has
// completed (c.started == true && c.proc != nil && c.writer != nil). Returns 0
// while stopped, retiring, or still initializing so concurrent cold starts wait
// on EnsureStartedGen instead of calling CallPinned prematurely (R13-P1-3).
func (c *AppServerClient) ReadyGeneration() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proc == nil || c.writer == nil || !c.started {
		return 0
	}
	return c.generation
}

// hasUnpairedJSONSurrogate checks a validated JSON string literal (`"..."`) for
// unpaired UTF-16 surrogate escapes (\uD800-\uDFFF) that encoding/json would
// silently replace with U+FFFD (R13-P2-1).
func hasUnpairedJSONSurrogate(raw []byte) bool {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return false
	}
	parseHex4 := func(b []byte) (uint16, bool) {
		if len(b) != 4 {
			return 0, false
		}
		v, err := strconv.ParseUint(string(b), 16, 16)
		if err != nil {
			return 0, false
		}
		return uint16(v), true
	}
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw)-1 {
			return true
		}
		if raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return true
		}
		code, ok := parseHex4(raw[i+1 : i+5])
		if !ok {
			return true
		}
		i += 4
		if code >= 0xD800 && code <= 0xDBFF {
			// High surrogate MUST be immediately followed by \uDC00-\uDFFF low surrogate.
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return true
			}
			low, ok2 := parseHex4(raw[i+3 : i+7])
			if !ok2 || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 6
		} else if code >= 0xDC00 && code <= 0xDFFF {
			// Lone low surrogate.
			return true
		}
	}
	return false
}

// parseCanonicalJSONRPCID strictly validates a JSON-RPC 2.0 id (valid UTF-8
// string without malformed bytes/unpaired surrogates, or finite JSON number,
// with zero trailing tokens) and returns BOTH:
//   - a type-preserving canonical key ("s:"+str vs "n:"+numStr) so string "1"
//     and numeric 1 can NEVER conflate (R12-P2-2), and
//   - the exact lossless raw JSON bytes preserving >2^53 integers verbatim
//     without float64 rounding (R11-P2-1, R12-P2-1, R13-P2-1).
func parseCanonicalJSONRPCID(id json.RawMessage) (canonicalKey string, exactRaw json.RawMessage, err error) {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 {
		return "", nil, errors.New("empty JSON-RPC id")
	}
	// R13-P2-1: Reject malformed UTF-8 bytes (e.g. 0xFF, 0xFE) BEFORE json decoding
	// so encoding/json never normalizes distinct invalid IDs into U+FFFD collisions!
	if !utf8.Valid(trimmed) {
		return "", nil, errors.New("JSON-RPC id contains invalid UTF-8")
	}
	if trimmed[0] == '"' && hasUnpairedJSONSurrogate(trimmed) {
		return "", nil, errors.New("JSON-RPC string id contains unpaired UTF-16 surrogate")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var tok any
	if err := dec.Decode(&tok); err != nil {
		return "", nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", nil, errors.New("trailing tokens in JSON-RPC id")
	}
	switch v := tok.(type) {
	case string:
		return "s:" + v, append(json.RawMessage(nil), trimmed...), nil
	case json.Number:
		numStr := v.String()
		f, ferr := strconv.ParseFloat(numStr, 64)
		if ferr != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", nil, errors.New("JSON-RPC numeric id is not finite")
		}
		return "n:" + numStr, append(json.RawMessage(nil), trimmed...), nil
	default:
		return "", nil, errors.New("JSON-RPC id must be a string or finite number")
	}
}

func validateJSONRPCID(id json.RawMessage) (json.RawMessage, error) {
	_, exact, err := parseCanonicalJSONRPCID(id)
	return exact, err
}

func buildServerReplyPayload(id json.RawMessage, result any, rpcErr *AppServerError) ([]byte, error) {
	exactID, err := validateJSONRPCID(id)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"id": exactID}
	if rpcErr != nil {
		payload["error"] = map[string]any{
			"code":    rpcErr.Code,
			"message": rpcErr.Message,
		}
	} else {
		payload["result"] = result
	}
	raw, err := proxysdk.MarshalCompactJSON(payload)
	if err != nil {
		return nil, err
	}
	if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
		return nil, proxysdk.ErrRuntimeError("Outbound app-server frame exceeds 16 MiB limit.", false)
	}
	return append(raw, '\n'), nil
}

// ReplyServerRequest sends a JSON-RPC response back to a server-initiated request
// on the current generation. Prefer ReplyServerRequestForGenerationContext when
// the originating generation and caller context are known (R10-P1-1, R11-P1-3).
func (c *AppServerClient) ReplyServerRequest(id json.RawMessage, result any, rpcErr *AppServerError) error {
	c.mu.Lock()
	gen := c.generation
	c.mu.Unlock()
	return c.ReplyServerRequestForGenerationContext(context.Background(), gen, id, result, rpcErr)
}

// ReplyServerRequestForGeneration atomically verifies that gen still matches the
// active runtime generation before writing a reply (R10-P1-1, R11-P1-3).
func (c *AppServerClient) ReplyServerRequestForGeneration(gen int64, id json.RawMessage, result any, rpcErr *AppServerError) error {
	return c.ReplyServerRequestForGenerationContext(context.Background(), gen, id, result, rpcErr)
}

// ReplyServerRequestForGenerationContext writes an explicit approval/elicitation
// reply with fail-closed timeout handling: if delivery fails or times out, the
// transport pipe is immediately closed and the exact generation is retired
// synchronously (with asynchronous failure notification) so the timed-out frame
// can never land later and no contradictory retry can proceed on that generation
// (R10-P1-1, R11-P1-3).
func (c *AppServerClient) ReplyServerRequestForGenerationContext(ctx context.Context, gen int64, id json.RawMessage, result any, rpcErr *AppServerError) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if gen == 0 || c.generation != gen || c.writer == nil {
		c.mu.Unlock()
		return proxysdk.ErrRuntimeUnavailable("Codex app-server generation is no longer active.", true)
	}
	pw := c.writer
	timeout := c.opts.AutoReplyTimeout
	c.mu.Unlock()

	line, err := buildServerReplyPayload(id, result, rpcErr)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := pw.writeFailClosed(writeCtx, line); err != nil {
		// Retire generation synchronously (clearing c.writer & closing pw) while
		// delivering OnRuntimeFailure asynchronously so handleInteractionRespond
		// can release inflightRespond before finishTurnFailed waits on it!
		c.retireGenerationImpl(gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("explicit server-request reply failed: %v", err), true), true, true)
		return err
	}
	return nil
}

// EnqueueAutoReplyForGeneration atomically verifies gen matches the active
// runtime generation and enqueues an automatic server-request reply into that
// exact generation's bounded writer queue without spawning per-request goroutines.
// Stale-generation replies are dropped cleanly; delivery backpressure or timeout
// retires the affected generation rather than silently dropping replies (R10-P1-1, R10-P1-2).
func (c *AppServerClient) EnqueueAutoReplyForGeneration(gen int64, id json.RawMessage, result any, rpcErr *AppServerError) error {
	c.mu.Lock()
	if gen == 0 || c.generation != gen || c.writer == nil {
		c.mu.Unlock()
		return nil
	}
	pw := c.writer
	c.mu.Unlock()

	line, err := buildServerReplyPayload(id, result, rpcErr)
	if err != nil {
		return err
	}
	return pw.enqueueAuto(line)
}

func (c *AppServerClient) sendRawOnProc(ctx context.Context, pw *procWriter, payload any) error {
	raw, err := proxysdk.MarshalCompactJSON(payload)
	if err != nil {
		return err
	}
	if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
		return proxysdk.ErrRuntimeError("Outbound app-server frame exceeds 16 MiB limit.", false)
	}
	return pw.write(ctx, append(raw, '\n'))
}

func (c *AppServerClient) readStdout(gen int64, sp *proxysdk.SupervisedProcess) {
	defer func() { _ = sp.Stdout.Close() }()
	reader := bufio.NewReaderSize(sp.Stdout, 64*1024)
	for {
		line, oversized, err := readAppServerLine(reader, proxysdk.MaxNDJSONLineBytes)
		if oversized {
			if isThreadStartedPreview(line) {
				continue
			}
			c.retireGeneration(gen, proxysdk.ErrRuntimeError("Codex app-server frame exceeded 16 MiB.", true), true)
			return
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				waitErr := sp.Wait()
				msg := "Codex app-server exited unexpectedly."
				if waitErr != nil {
					msg = fmt.Sprintf("Codex app-server exited: %v", waitErr)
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
		// R11-P1-2: Drop frames at the reader boundary once this generation is retired.
		if c.ActiveGeneration() != gen {
			return
		}
		c.handleIncomingLine(gen, line)
	}
}

func readAppServerLine(r *bufio.Reader, maxBytes int) (string, bool, error) {
	var buf []byte
	oversized := false
	for {
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if !oversized {
				if len(buf)+len(frag) > maxBytes+1 {
					if len(buf) < 16*1024 {
						need := 16*1024 - len(buf)
						if need > len(frag) {
							need = len(frag)
						}
						buf = append(buf, frag[:need]...)
					}
					oversized = true
				} else {
					buf = append(buf, frag...)
				}
			}
		}
		if err == nil {
			if oversized {
				return string(buf), true, nil
			}
			line := buf[:len(buf)-1]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) > maxBytes {
				return string(line[:min(len(line), 16*1024)]), true, nil
			}
			return string(line), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return "", false, io.EOF
			}
			if oversized {
				return string(buf), true, nil
			}
			return string(buf), false, nil
		}
		return "", false, err
	}
}

// isThreadStartedPreview performs whitespace-tolerant detection of oversized
// thread/started frames matching TS codex-app-server-client.ts.
func isThreadStartedPreview(prefix string) bool {
	return threadStartedMethodRe.MatchString(prefix) && threadStartedFieldRe.MatchString(prefix)
}

func (c *AppServerClient) handleIncomingLine(gen int64, line string) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return
	}

	trimmedID := bytes.TrimSpace(msg.ID)
	hasIDField := len(trimmedID) > 0
	if hasIDField && msg.Method == "" {
		// R12-P2-2: Require strictly valid, type-preserving canonical ID key so
		// string "1" never consumes pending numeric 1 and trailing tokens fail!
		idKey, _, err := parseCanonicalJSONRPCID(trimmedID)
		if err != nil {
			return
		}
		c.mu.Lock()
		p := c.pending[idKey]
		delete(c.pending, idKey)
		c.mu.Unlock()
		if p == nil {
			return
		}
		if msg.Error != nil {
			p.ch <- rpcOutcome{err: &AppServerError{
				Code:    msg.Error.Code,
				Message: msg.Error.Message,
				Data:    msg.Error.Data,
			}}
		} else {
			p.ch <- rpcOutcome{result: msg.Result}
		}
		return
	}

	// R11-P1-2: Require a live, non-zero matching generation (c.writer != nil)
	// so retired generations NEVER emit approvals or turn.completed during the
	// ActiveGeneration()==0 shutdown gap!
	c.mu.Lock()
	active := gen != 0 && c.generation == gen && c.writer != nil
	c.mu.Unlock()
	if !active {
		return
	}

	if hasIDField && msg.Method != "" {
		// R12-P2-1: Strictly validate inbound server-request id (string or finite
		// number only — reject object, array, boolean, null, malformed tokens)
		// BEFORE dispatching or creating any pending interaction!
		_, exactID, err := parseCanonicalJSONRPCID(trimmedID)
		if err != nil {
			return
		}
		if c.opts.OnServerRequest != nil {
			// R9-P1-1 & R10-P1-1: Dispatch server requests synchronously in strict
			// wire arrival order alongside notifications, carrying originating gen.
			c.opts.OnServerRequest(ServerRequest{
				Gen:    gen,
				ID:     exactID,
				Method: msg.Method,
				Params: msg.Params,
			})
		}
		return
	}

	if msg.Method != "" && c.opts.OnNotification != nil {
		c.opts.OnNotification(AppServerNotification{
			Gen:    gen,
			Method: msg.Method,
			Params: msg.Params,
		})
	}
}

// normalizeJSONID returns the type-preserving canonical JSON-RPC ID key
// ("s:<string>" or "n:<number>") and ok=true, or ("", false) on invalid IDs
// (objects, arrays, booleans, null, non-finite numbers, or trailing tokens; R12-P2-2).
func normalizeJSONID(raw json.RawMessage) (string, bool) {
	key, _, err := parseCanonicalJSONRPCID(raw)
	if err != nil {
		return "", false
	}
	return key, true
}

func (c *AppServerClient) readStderr(gen int64, r io.ReadCloser) {
	defer func() { _ = r.Close() }()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 64*1024)
	for scanner.Scan() {
		line := proxysdk.RedactSensitiveText(scanner.Text())
		c.mu.Lock()
		if c.generation == gen {
			c.stderrLines = append(c.stderrLines, line)
			c.stderrBytes += len(line) + 1
			for len(c.stderrLines) > maxStderrLines || c.stderrBytes > maxStderrBytes {
				c.stderrBytes -= len(c.stderrLines[0]) + 1
				c.stderrLines = c.stderrLines[1:]
			}
		}
		c.mu.Unlock()
	}
}

func (c *AppServerClient) enrichError(err error) error {
	c.mu.Lock()
	tail := strings.Join(c.stderrLines, "\n")
	c.mu.Unlock()
	if tail == "" {
		return err
	}
	if unsupportedStdio.MatchString(tail) {
		return fmt.Errorf("installed Codex CLI does not support app-server stdio transport; upgrade to Codex CLI 0.100.0 or newer: %w", err)
	}
	if len(tail) > 2048 {
		tail = proxysdk.TruncateUTF8TailBytes(tail, 2048)
	}
	return fmt.Errorf("%w (stderr: %s)", err, tail)
}

func (c *AppServerClient) retireGeneration(gen int64, cause error, notify bool) {
	c.retireGenerationImpl(gen, cause, notify, false)
}

func (c *AppServerClient) retireGenerationImpl(gen int64, cause error, notify bool, asyncTeardown bool) {
	c.mu.Lock()
	if gen == 0 || c.generation != gen || (c.proc == nil && c.writer == nil) {
		c.mu.Unlock()
		return
	}
	sp := c.proc
	pw := c.writer
	c.proc = nil
	c.writer = nil
	c.started = false
	pending := c.pending
	c.pending = make(map[string]*pendingRPC)
	closed := c.closed
	c.mu.Unlock()

	for _, p := range pending {
		p.ch <- rpcOutcome{err: cause}
	}
	if pw != nil {
		pw.CloseWithError(cause)
	}

	finish := func() {
		if sp != nil {
			_ = sp.Stop(c.opts.TerminateGrace)
		}
		if notify && !closed && c.opts.OnRuntimeFailure != nil {
			// R11-P1-1: Pass the exact retired generation so Proxy fails ONLY turns
			// bound to that retired generation and never touches healthy gen-2 turns!
			c.opts.OnRuntimeFailure(gen, cause)
		}
	}
	if asyncTeardown {
		go finish()
		return
	}
	finish()
}

// Stop terminates the supervised app-server process group cleanly.
func (c *AppServerClient) Stop() error {
	c.mu.Lock()
	c.closed = true
	sp := c.proc
	pw := c.writer
	c.proc = nil
	c.writer = nil
	c.started = false
	pending := c.pending
	c.pending = make(map[string]*pendingRPC)
	c.mu.Unlock()

	for _, p := range pending {
		p.ch <- rpcOutcome{err: proxysdk.ErrCancelled("Codex proxy shutting down.")}
	}
	if pw != nil {
		pw.CloseWithError(proxysdk.ErrCancelled("Codex proxy shutting down."))
	}
	if sp != nil {
		return sp.Stop(c.opts.TerminateGrace)
	}
	return nil
}
