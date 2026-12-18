package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// ProtocolVersion is ACP v1.
	ProtocolVersion = 1

	defaultStartupTimeout = 15 * time.Second
	defaultRequestTimeout = 60 * time.Second
	defaultGracefulStop   = 3 * time.Second
	defaultStderrLimit    = 4096
	writeQueueCapacity    = 256
)

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

// ErrGenerationRetired indicates an RPC targeted a retired/stopped ACP generation.
var ErrGenerationRetired = errors.New("ACP runtime generation is retired")

// ClientInfo identifies the proxy in ACP initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// InitializeResponse models the ACP v1 initialize result.
type InitializeResponse struct {
	ProtocolVersion   int                `json:"protocolVersion"`
	AgentInfo         *AgentInfo         `json:"agentInfo,omitempty"`
	AgentCapabilities *AgentCapabilities `json:"agentCapabilities,omitempty"`
	AuthMethods       []AuthMethod       `json:"authMethods,omitempty"`
	Meta              map[string]any     `json:"_meta,omitempty"`
}

// AgentInfo describes the ACP agent binary.
type AgentInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// AuthMethod models an advertised ACP authentication method.
type AuthMethod struct {
	ID          string         `json:"id"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

// AgentCapabilities describes negotiated ACP capabilities.
type AgentCapabilities struct {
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

// ConfigOption models an ACP session config option.
type ConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"`
	Type         string          `json:"type"`
	CurrentValue any             `json:"currentValue,omitempty"`
	Options      json.RawMessage `json:"options,omitempty"`
}

// SessionNotification models a `session/update` notification payload.
type SessionNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

// PermissionOption models one option in `session/request_permission`.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// PermissionRequest models an incoming `session/request_permission` RPC.
type PermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  map[string]any     `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// PermissionResponse models our reply to `session/request_permission`.
type PermissionResponse struct {
	Outcome map[string]any `json:"outcome"`
}

// RPCError models a JSON-RPC error returned by the ACP server.
type RPCError struct {
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("ACP error (%d): %s", e.Code, e.Message)
}

// TimeoutError reports an ACP RPC deadline expiration.
type TimeoutError struct {
	Method  string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("ACP %s timed out after %s", e.Method, e.Timeout)
}

// CallOutcome carries the async result of a dispatched long-running ACP call.
type CallOutcome struct {
	Result json.RawMessage
	Err    error
}

// ClientOptions configures a supervised ACP v1 stdio child process client.
type ClientOptions struct {
	BinaryPath         string
	Args               []string
	CWD                string
	Env                []string
	ClientInfo         ClientInfo
	ClientCapabilities map[string]any
	InitMeta           map[string]any
	StartupTimeout     time.Duration
	RequestTimeout     time.Duration
	WriteTimeout       time.Duration
	GracefulStop       time.Duration
	StderrLimit        int

	OnSessionUpdate   func(n SessionNotification)
	OnNotification    func(method string, params json.RawMessage)
	PermissionHandler func(req PermissionRequest) PermissionResponse
	RequestHandler    func(method string, params json.RawMessage) (any, error)
	OnRuntimeStopped  func(err error, stderrTail string)
}

type pendingCall struct {
	ch chan CallOutcome
}

type procPipe struct {
	sp           *proxysdk.SupervisedProcess
	writeCh      chan []byte
	stopCh       chan struct{}
	stopOnce     sync.Once
	stderrDone   chan struct{}
	stderrWg     sync.WaitGroup
	writeTimeout time.Duration
}

func (pp *procPipe) closeWriter() {
	pp.stopOnce.Do(func() {
		close(pp.stopCh)
	})
}

func (pp *procPipe) enqueue(ctx context.Context, frame []byte) error {
	select {
	case <-pp.stopCh:
		return errors.New("ACP writer closed")
	default:
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := pp.writeTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	// Always enforce the earlier of WriteTimeout and ctx.Deadline() (P2-C).
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case pp.writeCh <- frame:
		return nil
	case <-pp.stopCh:
		return errors.New("ACP writer closed")
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("ACP stdin write queue full")
	}
}

type stderrTail struct {
	mu    sync.Mutex
	limit int
	text  string
}

func newStderrTail(limit int) *stderrTail {
	if limit <= 0 {
		limit = defaultStderrLimit
	}
	return &stderrTail{limit: limit}
}

func (st *stderrTail) Push(chunk string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.text += chunk
	if len(st.text) > st.limit*2 {
		st.text = proxysdk.TruncateUTF8TailBytes(st.text, st.limit)
	}
}

func (st *stderrTail) Read() string {
	st.mu.Lock()
	raw := st.text
	limit := st.limit
	st.mu.Unlock()
	if len(raw) > limit {
		raw = proxysdk.TruncateUTF8TailBytes(raw, limit)
	}
	cleaned := ansiEscapeRe.ReplaceAllString(strings.TrimSpace(raw), "")
	return proxysdk.RedactSensitiveText(cleaned)
}

// Client manages one PGID-supervised ACP v1 stdio process with bounded 16 MiB
// NDJSON framing, non-blocking ordered stdin writes, generation fencing,
// permission and reverse-RPC callbacks, and clean process-group teardown.
type Client struct {
	opts ClientOptions

	mu           sync.Mutex
	pipe         *procPipe
	initResp     *InitializeResponse
	starting     chan struct{}
	generation   int64
	pending      map[string]*pendingCall
	nextID       atomic.Int64
	expectedStop bool
	tail         *stderrTail
}

// NewClient constructs a new ACP v1 stdio client.
func NewClient(opts ClientOptions) *Client {
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultRequestTimeout
	}
	if opts.GracefulStop <= 0 {
		opts.GracefulStop = defaultGracefulStop
	}
	if opts.ClientInfo.Name == "" {
		opts.ClientInfo.Name = "gian-acp-proxy"
	}
	if opts.ClientInfo.Version == "" {
		opts.ClientInfo.Version = "0.0.0"
	}
	return &Client{
		opts:    opts,
		pending: make(map[string]*pendingCall),
		tail:    newStderrTail(opts.StderrLimit),
	}
}

// Negotiated returns the current generation's initialize response, if running.
func (c *Client) Negotiated() *InitializeResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initResp
}

// Running reports whether a started, initialized child process is currently attached.
func (c *Client) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pipe != nil && c.initResp != nil
}

// Generation returns the monotonically increasing child generation counter.
func (c *Client) Generation() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// StderrTail returns the bounded, redacted stderr tail of the active or last child.
func (c *Client) StderrTail() string {
	return c.tail.Read()
}

// EnsureStarted spawns the ACP child if not running and completes the ACP v1
// `initialize` handshake. Concurrent callers coalesce onto the same startup.
func (c *Client) EnsureStarted(ctx context.Context) (*InitializeResponse, error) {
	for {
		c.mu.Lock()
		if c.pipe != nil && c.initResp != nil {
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

func (c *Client) startOnce(ctx context.Context) (*InitializeResponse, error) {
	env := c.opts.Env
	if env == nil {
		env = os.Environ()
	}

	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: c.opts.BinaryPath,
		Args:   c.opts.Args,
		Dir:    c.opts.CWD,
		Env:    env,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return nil, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to spawn ACP runtime: %v", err), true)
	}

	pp := &procPipe{
		sp:           sp,
		writeCh:      make(chan []byte, writeQueueCapacity),
		stopCh:       make(chan struct{}),
		stderrDone:   make(chan struct{}),
		writeTimeout: c.opts.WriteTimeout,
	}

	c.mu.Lock()
	c.generation++
	gen := c.generation
	c.pipe = pp
	c.initResp = nil
	c.tail = newStderrTail(c.opts.StderrLimit)
	tail := c.tail
	c.mu.Unlock()

	pp.stderrWg.Add(1)
	go func() {
		defer close(pp.stderrDone)
		defer pp.stderrWg.Done()
		c.drainStderr(sp.Stderr, tail)
	}()
	// Guard against leader exiting while a descendant keeps stdout/stderr open (P1-H).
	go func() {
		select {
		case <-pp.sp.Done():
			win := c.opts.GracefulStop
			if win <= 0 {
				win = defaultGracefulStop
			}
			if win > 100*time.Millisecond {
				win = 100 * time.Millisecond
			}
			select {
			case <-pp.stopCh:
				return
			case <-time.After(win):
				waitErr := pp.sp.Wait()
				msg := "ACP runtime exited."
				if waitErr != nil {
					msg = fmt.Sprintf("ACP runtime exited: %v", waitErr)
				}
				if t := tail.Read(); t != "" {
					msg += " Reported: " + t
				}
				c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable(msg, true), true)
			}
		case <-pp.stopCh:
		}
	}()
	go c.writeLoop(gen, pp)
	go c.readLoop(gen, pp)

	initCtx, cancel := context.WithTimeout(ctx, c.opts.StartupTimeout)
	defer cancel()

	caps := c.opts.ClientCapabilities
	if caps == nil {
		caps = map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		}
	}
	initParams := map[string]any{
		"protocolVersion":    ProtocolVersion,
		"clientInfo":         c.opts.ClientInfo,
		"clientCapabilities": caps,
	}
	if len(c.opts.InitMeta) > 0 {
		initParams["_meta"] = c.opts.InitMeta
	}

	raw, err := c.callOnProc(initCtx, pp, gen, "initialize", initParams, c.opts.StartupTimeout)
	if err != nil {
		c.retireGeneration(gen, err, false)
		return nil, err
	}

	var resp InitializeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		c.retireGeneration(gen, err, false)
		return nil, proxysdk.ErrRuntimeError("Invalid ACP initialize response.", false)
	}
	if resp.ProtocolVersion != ProtocolVersion {
		perr := proxysdk.ErrRuntimeError(fmt.Sprintf("Unsupported ACP protocol version %d.", resp.ProtocolVersion), false)
		c.retireGeneration(gen, perr, false)
		return nil, perr
	}

	c.mu.Lock()
	if c.generation == gen && c.pipe == pp {
		c.initResp = &resp
	}
	c.mu.Unlock()
	return &resp, nil
}

func (c *Client) writeLoop(gen int64, pp *procPipe) {
	for {
		select {
		case <-pp.stopCh:
			return
		case frame := <-pp.writeCh:
			if pp.sp.Stdin == nil {
				c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable("ACP stdin closed.", true), true)
				return
			}
			if _, err := pp.sp.Stdin.Write(frame); err != nil {
				c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("ACP stdin write failed: %v", err), true), true)
				return
			}
		}
	}
}

func (c *Client) drainStderr(r io.Reader, tail *stderrTail) {
	if r == nil {
		return
	}
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			tail.Push(string(buf[:n]))
		}
		if err != nil {
			return
		}
	}
}

// Call sends a bounded ACP JSON-RPC request. If timeout <= 0, RequestTimeout
// is used. On timeout, the child generation is retired fail-closed.
func (c *Client) Call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = c.opts.RequestTimeout
	}

	c.mu.Lock()
	pp := c.pipe
	gen := c.generation
	c.mu.Unlock()
	if pp == nil {
		return nil, proxysdk.ErrRuntimeUnavailable("ACP runtime is not running.", true)
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	raw, err := c.callOnProc(callCtx, pp, gen, method, params, timeout)
	if err != nil {
		var toErr *TimeoutError
		if errors.As(err, &toErr) {
			c.retireGeneration(gen, err, true)
		}
		return nil, err
	}
	return raw, nil
}

// ActiveGeneration returns the active initialized child generation, or 0 if
// stopped, retired, or still completing its initial `initialize` handshake.
func (c *Client) ActiveGeneration() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pipe == nil || c.initResp == nil {
		return 0
	}
	return c.generation
}

// CallOnGeneration sends a JSON-RPC request strictly on the specified live,
// initialized generation without ever implicitly respawning a stopped child.
func (c *Client) CallOnGeneration(ctx context.Context, gen int64, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = c.opts.RequestTimeout
	}
	c.mu.Lock()
	pp := c.pipe
	curGen := c.generation
	ready := c.initResp != nil
	c.mu.Unlock()
	if gen <= 0 || pp == nil || !ready || curGen != gen {
		return nil, ErrGenerationRetired
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	raw, err := c.callOnProc(callCtx, pp, gen, method, params, timeout)
	if err != nil {
		var toErr *TimeoutError
		if errors.As(err, &toErr) {
			c.retireGeneration(gen, err, true)
		}
		return nil, err
	}
	return raw, nil
}

// DispatchLongOnGeneration registers and queues a long-running ACP JSON-RPC
// request strictly on the specified live, initialized generation without ever
// implicitly respawning a stopped child.
func (c *Client) DispatchLongOnGeneration(ctx context.Context, gen int64, method string, params any) (<-chan CallOutcome, error) {
	c.mu.Lock()
	pp := c.pipe
	curGen := c.generation
	ready := c.initResp != nil
	c.mu.Unlock()
	if gen <= 0 || pp == nil || !ready || curGen != gen {
		return nil, ErrGenerationRetired
	}
	p, _, err := c.dispatchOnProc(ctx, pp, gen, method, params)
	if err != nil {
		return nil, err
	}
	return p.ch, nil
}

// NotifyOnGeneration sends a JSON-RPC notification strictly on the specified
// live, initialized generation without ever implicitly respawning a stopped child.
func (c *Client) NotifyOnGeneration(gen int64, method string, params any) error {
	c.mu.Lock()
	pp := c.pipe
	curGen := c.generation
	ready := c.initResp != nil
	c.mu.Unlock()
	if gen <= 0 || pp == nil || !ready || curGen != gen {
		return ErrGenerationRetired
	}
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	return c.enqueueJSON(context.Background(), pp, msg)
}

// DispatchLong registers and queues a long-running ACP JSON-RPC request (such as
// `session/prompt`) before returning its outcome channel. This guarantees that
// any subsequent `Notify("session/cancel", ...)` is strictly ordered AFTER the
// prompt frame on stdin.
func (c *Client) DispatchLong(ctx context.Context, method string, params any) (<-chan CallOutcome, error) {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	pp := c.pipe
	gen := c.generation
	c.mu.Unlock()
	if pp == nil {
		return nil, proxysdk.ErrRuntimeUnavailable("ACP runtime is not running.", true)
	}
	p, idKey, err := c.dispatchOnProc(ctx, pp, gen, method, params)
	if err != nil {
		return nil, err
	}
	_ = idKey
	return p.ch, nil
}

// CallLong sends a long-running ACP JSON-RPC request (such as `session/prompt`)
// without imposing RequestTimeout; cancellation still flows from ctx.
func (c *Client) CallLong(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if _, err := c.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	pp := c.pipe
	gen := c.generation
	c.mu.Unlock()
	if pp == nil {
		return nil, proxysdk.ErrRuntimeUnavailable("ACP runtime is not running.", true)
	}
	return c.callOnProc(ctx, pp, gen, method, params, 0)
}

// Notify sends a JSON-RPC 2.0 notification (strictly no `id` field, no reply awaited)
// to the active child. Used for `session/cancel` and extension notifications.
func (c *Client) Notify(method string, params any) error {
	c.mu.Lock()
	pp := c.pipe
	c.mu.Unlock()
	if pp == nil {
		return proxysdk.ErrRuntimeUnavailable("ACP runtime is not running.", true)
	}
	frame := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		frame["params"] = params
	}
	return c.enqueueJSON(context.Background(), pp, frame)
}

func (c *Client) dispatchOnProc(
	ctx context.Context,
	pp *procPipe,
	gen int64,
	method string,
	params any,
) (*pendingCall, string, error) {
	idNum := c.nextID.Add(1)
	idKey := fmt.Sprintf("%d", idNum)
	p := &pendingCall{ch: make(chan CallOutcome, 1)}

	c.mu.Lock()
	if c.generation != gen || c.pipe != pp {
		c.mu.Unlock()
		return nil, "", proxysdk.ErrRuntimeUnavailable("ACP generation ended.", true)
	}
	c.pending[idKey] = p
	c.mu.Unlock()

	if params == nil {
		params = map[string]any{}
	}
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      idNum,
		"method":  method,
		"params":  params,
	}
	if err := c.enqueueJSON(ctx, pp, req); err != nil {
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "", &TimeoutError{Method: method, Timeout: c.opts.RequestTimeout}
		}
		if errors.Is(err, context.Canceled) {
			return nil, "", proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
		}
		return nil, "", proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("write %s failed: %v", method, err), true)
	}
	return p, idKey, nil
}

func (c *Client) callOnProc(
	ctx context.Context,
	pp *procPipe,
	gen int64,
	method string,
	params any,
	timeout time.Duration,
) (json.RawMessage, error) {
	p, idKey, err := c.dispatchOnProc(ctx, pp, gen, method, params)
	if err != nil {
		return nil, err
	}
	select {
	case out := <-p.ch:
		return out.Result, out.Err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, idKey)
		c.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &TimeoutError{Method: method, Timeout: timeout}
		}
		return nil, proxysdk.ErrCancelled(fmt.Sprintf("%s cancelled", method))
	}
}

func (c *Client) enqueueJSON(ctx context.Context, pp *procPipe, v any) error {
	raw, err := proxysdk.MarshalCompactJSON(v)
	if err != nil {
		return err
	}
	if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
		return proxysdk.ErrRuntimeError("Outbound ACP frame exceeds 16 MiB limit.", false)
	}
	return pp.enqueue(ctx, append(raw, '\n'))
}

func (c *Client) readLoop(gen int64, pp *procPipe) {
	fr := proxysdk.NewFrameReader(pp.sp.Stdout, proxysdk.MaxNDJSONLineBytes)
	for {
		line, err := fr.ReadLine()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// Framing error on a potentially still-running child: retire/kill
				// the process group FIRST so stderr hits EOF instead of deadlocking.
				c.retireGeneration(gen, proxysdk.ErrRuntimeError(err.Error(), true), true)
				pp.stderrWg.Wait()
				return
			}
			// Stdout hit EOF. Wait briefly for child exit; if it stays alive
			// holding stderr open, retire/kill it so stderr draining cannot hang.
			grace := c.opts.GracefulStop
			if grace <= 0 {
				grace = defaultGracefulStop
			}
			select {
			case <-pp.sp.Done():
				// Wait only briefly for stderr EOF before retiring the PGID so a
				// descendant retaining stderr cannot stall callers past grace (P1-H).
				brief := grace / 4
				if brief <= 0 {
					brief = 10 * time.Millisecond
				}
				if brief > 25*time.Millisecond {
					brief = 25 * time.Millisecond
				}
				select {
				case <-pp.stderrDone:
				case <-time.After(brief):
				}
				waitErr := pp.sp.Wait()
				msg := "ACP runtime exited."
				if waitErr != nil {
					msg = fmt.Sprintf("ACP runtime exited: %v", waitErr)
				}
				if tail := c.tail.Read(); tail != "" {
					msg += " Reported: " + tail
				}
				c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable(msg, true), true)
				pp.stderrWg.Wait()
				return
			case <-time.After(grace):
				c.retireGeneration(gen, proxysdk.ErrRuntimeUnavailable("ACP runtime closed stdout without exiting.", true), true)
				pp.stderrWg.Wait()
				return
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		c.handleLine(gen, pp, line)
	}
}

func (c *Client) handleLine(gen int64, pp *procPipe, line string) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data,omitempty"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return
	}

	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	if hasID && msg.Method == "" {
		idKey := normalizeID(msg.ID)
		c.mu.Lock()
		p := c.pending[idKey]
		delete(c.pending, idKey)
		c.mu.Unlock()
		if p == nil {
			return
		}
		if msg.Error != nil {
			p.ch <- CallOutcome{Err: &RPCError{Code: msg.Error.Code, Message: msg.Error.Message, Data: msg.Error.Data}}
		} else {
			p.ch <- CallOutcome{Result: msg.Result}
		}
		return
	}

	c.mu.Lock()
	active := c.generation == gen && c.pipe == pp
	c.mu.Unlock()
	if !active {
		return
	}

	if !hasID && msg.Method != "" {
		if msg.Method == "session/update" && c.opts.OnSessionUpdate != nil {
			var notif SessionNotification
			if err := json.Unmarshal(msg.Params, &notif); err == nil {
				c.opts.OnSessionUpdate(notif)
			}
			return
		}
		if c.opts.OnNotification != nil {
			c.opts.OnNotification(msg.Method, msg.Params)
		}
		return
	}

	if hasID && msg.Method == "session/request_permission" {
		go c.handlePermissionRequest(gen, pp, msg.ID, msg.Params)
		return
	}

	if hasID && msg.Method != "" {
		go c.handleReverseRequest(gen, pp, msg.ID, msg.Method, msg.Params)
	}
}

func (c *Client) handlePermissionRequest(gen int64, pp *procPipe, rawID, rawParams json.RawMessage) {
	var req PermissionRequest
	if err := json.Unmarshal(rawParams, &req); err != nil {
		c.replyError(gen, pp, rawID, proxysdk.CodeInvalidParams, "Invalid permission request.")
		return
	}
	resp := PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	if c.opts.PermissionHandler != nil {
		resp = c.opts.PermissionHandler(req)
	}
	c.replyResult(gen, pp, rawID, resp)
}

func (c *Client) handleReverseRequest(gen int64, pp *procPipe, rawID json.RawMessage, method string, rawParams json.RawMessage) {
	if c.opts.RequestHandler == nil {
		c.replyError(gen, pp, rawID, proxysdk.CodeMethodNotFound, fmt.Sprintf("Unsupported client callback method %q.", method))
		return
	}
	res, err := c.opts.RequestHandler(method, rawParams)
	if err != nil {
		code := proxysdk.CodeInternalError
		msg := err.Error()
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			code = rpcErr.Code
			msg = rpcErr.Message
		}
		c.replyError(gen, pp, rawID, code, msg)
		return
	}
	c.replyResult(gen, pp, rawID, res)
}

func (c *Client) replyResult(gen int64, pp *procPipe, rawID json.RawMessage, result any) {
	c.mu.Lock()
	stillCurrent := c.generation == gen && c.pipe == pp
	c.mu.Unlock()
	if !stillCurrent {
		return
	}
	var parsedID any
	_ = json.Unmarshal(rawID, &parsedID)
	_ = c.enqueueJSON(context.Background(), pp, map[string]any{
		"jsonrpc": "2.0",
		"id":      parsedID,
		"result":  result,
	})
}

func (c *Client) replyError(gen int64, pp *procPipe, rawID json.RawMessage, code int, message string) {
	c.mu.Lock()
	stillCurrent := c.generation == gen && c.pipe == pp
	c.mu.Unlock()
	if !stillCurrent {
		return
	}
	var parsedID any
	_ = json.Unmarshal(rawID, &parsedID)
	_ = c.enqueueJSON(context.Background(), pp, map[string]any{
		"jsonrpc": "2.0",
		"id":      parsedID,
		"error": map[string]any{
			"code":    code,
			"message": proxysdk.RedactSensitiveText(message),
		},
	})
}

func (c *Client) retireGeneration(gen int64, cause error, notify bool) {
	c.mu.Lock()
	if c.generation != gen || c.pipe == nil {
		c.mu.Unlock()
		return
	}
	wasInitialized := c.initResp != nil
	startCh := c.starting
	pp := c.pipe
	c.pipe = nil
	c.initResp = nil
	pending := c.pending
	c.pending = make(map[string]*pendingCall)
	expected := c.expectedStop
	tail := c.tail.Read()
	c.mu.Unlock()

	pp.closeWriter()
	if wasInitialized {
		// P0-1: Notify generation retirement BEFORE releasing pending RPC waiters so
		// callers observing RPC failure / turn.failed always see the attachment already
		// invalidated and can never race into an unverified respawn.
		if notify && !expected && c.opts.OnRuntimeStopped != nil {
			c.opts.OnRuntimeStopped(cause, tail)
		}
		for _, p := range pending {
			p.ch <- CallOutcome{Err: cause}
		}
	} else {
		// P2-4: Child exited during `initialize` before startup completed.
		// Release pending `initialize` waiters first so EnsureStarted clears `c.starting`
		// before OnRuntimeStopped runs, preventing synchronous EnsureStarted re-entry
		// from stalling on the failing startup channel.
		for _, p := range pending {
			p.ch <- CallOutcome{Err: cause}
		}
		if notify && !expected && c.opts.OnRuntimeStopped != nil {
			cb := c.opts.OnRuntimeStopped
			go func() {
				if startCh != nil {
					<-startCh
				}
				cb(cause, tail)
			}()
		}
	}
	_ = pp.sp.Stop(c.opts.GracefulStop)
}

// Stop retires the active generation and reaps its entire process group.
func (c *Client) Stop() error {
	c.mu.Lock()
	c.expectedStop = true
	pp := c.pipe
	c.pipe = nil
	c.initResp = nil
	pending := c.pending
	c.pending = make(map[string]*pendingCall)
	c.mu.Unlock()

	for _, p := range pending {
		p.ch <- CallOutcome{Err: proxysdk.ErrCancelled("ACP runtime stopped.")}
	}
	if pp != nil {
		pp.closeWriter()
		return pp.sp.Stop(c.opts.GracefulStop)
	}
	return nil
}

func normalizeID(raw json.RawMessage) string {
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
