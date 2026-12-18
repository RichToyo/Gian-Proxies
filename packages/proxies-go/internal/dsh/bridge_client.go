package dsh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// StderrTailBytes bounds the stderr tail carried into failure messages.
	StderrTailBytes = 4096
	// DeadlineFenceMs is the safety margin subtracted from request timeout
	// before sending deadlineAt to dsh-bridge.
	DeadlineFenceMs = 2000

	defaultStartTimeout   = 60 * time.Second
	defaultRequestTimeout = 30 * time.Second
	defaultStopGrace      = 1500 * time.Millisecond
)

// BridgeNotification represents an inbound notification from dsh-bridge.
type BridgeNotification struct {
	Method string
	Params map[string]any
}

// BridgeExitInfo describes the termination of the supervised DSH child process.
type BridgeExitInfo struct {
	Code       *int
	Signal     *string
	StderrTail string
}

// BridgeClientError preserves the wire JSON-RPC code, domain code, and
// retryability returned by dsh-bridge or transport supervision.
type BridgeClientError struct {
	Code       int
	Message    string
	DomainCode string
	Retryable  bool
}

func (e *BridgeClientError) Error() string {
	return e.Message
}

// BridgeTransport abstracts BridgeClient so tests can drive DshProxy with
// either a real subprocess BridgeClient or an in-process fake.
type BridgeTransport interface {
	Ready(ctx context.Context) (map[string]any, error)
	Request(ctx context.Context, method string, params map[string]any, timeout time.Duration) (map[string]any, error)
	OnNotification(fn func(BridgeNotification)) func()
	OnExit(fn func(BridgeExitInfo)) func()
	Stop() error
}

// StderrTail retains the last limit bytes of a text stream cut on a line boundary.
type StderrTail struct {
	mu    sync.Mutex
	limit int
	text  string
}

// NewStderrTail creates a bounded stderr tail buffer.
func NewStderrTail(limit int) *StderrTail {
	if limit <= 0 {
		limit = StderrTailBytes
	}
	return &StderrTail{limit: limit}
}

// Push appends chunk and trims excess buffered text.
func (s *StderrTail) Push(chunk string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text += chunk
	if len(s.text) > s.limit*2 {
		s.text = s.text[len(s.text)-s.limit:]
	}
}

// String returns the trimmed tail cut at a newline boundary when truncated.
func (s *StderrTail) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tail := s.text
	if len(tail) > s.limit {
		tail = tail[len(tail)-s.limit:]
		if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)-1 {
			tail = tail[nl+1:]
		}
	}
	return strings.TrimSpace(tail)
}

func withStderrTail(message, tail string) string {
	if tail == "" {
		return message
	}
	return message + " DSH stderr (last lines):\n" + tail
}

// BridgeClientOptions configures a gian.dsh.bridge/1.0 stdio client.
type BridgeClientOptions struct {
	Command        string
	Args           []string
	Env            map[string]string
	BaseEnv        []string
	Dir            string
	RequestTimeout time.Duration
	StartTimeout   time.Duration
	StderrSink     func(text string)
}

type bridgePending struct {
	method string
	ch     chan bridgeReply
}

type bridgeReply struct {
	result map[string]any
	err    error
}

const (
	bridgeWritePending   int32 = 0
	bridgeWriteWriting   int32 = 1
	bridgeWriteCancelled int32 = 2
)

type bridgeWriteReq struct {
	data     []byte
	ctx      context.Context
	deadline time.Time
	state    atomic.Int32
	done     chan error
}

// BridgeClient supervises a single shared DSH child process in its own POSIX
// process group and speaks gian.dsh.bridge/1.0 NDJSON JSON-RPC 2.0 over stdio.
type BridgeClient struct {
	opts BridgeClientOptions
	tail *StderrTail

	mu             sync.Mutex
	proc           *proxysdk.SupervisedProcess
	lastProc       *proxysdk.SupervisedProcess
	ioDone         chan struct{}
	writeCh        chan *bridgeWriteReq
	writerStop     chan struct{}
	nextID         int
	pending        map[string]*bridgePending
	notifSeq       int
	notifListeners map[int]func(BridgeNotification)
	exitSeq        int
	exitListeners  map[int]func(BridgeExitInfo)
	lastExit       *BridgeExitInfo

	startOnce   sync.Once
	startDone   chan struct{}
	startResult map[string]any
	startErr    error
	stopped     bool
}

// NewBridgeClient creates a BridgeClient without starting the subprocess yet.
func NewBridgeClient(opts BridgeClientOptions) *BridgeClient {
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultRequestTimeout
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = defaultStartTimeout
	}
	return &BridgeClient{
		opts:           opts,
		tail:           NewStderrTail(StderrTailBytes),
		pending:        make(map[string]*bridgePending),
		notifListeners: make(map[int]func(BridgeNotification)),
		exitListeners:  make(map[int]func(BridgeExitInfo)),
		startDone:      make(chan struct{}),
	}
}

// StartAsync begins booting the DSH subprocess and its bridge initialize
// handshake in the background. Ready waits for the shared result.
func (c *BridgeClient) StartAsync() {
	c.startOnce.Do(func() {
		go c.launch()
	})
}

// Ready starts the subprocess if not already started and waits for the
// gian.dsh.bridge/1.0 initialize handshake to settle.
func (c *BridgeClient) Ready(ctx context.Context) (map[string]any, error) {
	c.StartAsync()
	select {
	case <-c.startDone:
		return c.startResult, c.startErr
	case <-ctx.Done():
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    "Bridge startup cancelled.",
			DomainCode: string(proxysdk.DomainCancelled),
		}
	}
}

// StderrTail returns the current bounded stderr tail.
func (c *BridgeClient) StderrTail() string {
	return c.tail.String()
}

// OnNotification registers a listener for inbound bridge notifications.
func (c *BridgeClient) OnNotification(fn func(BridgeNotification)) func() {
	c.mu.Lock()
	c.notifSeq++
	id := c.notifSeq
	c.notifListeners[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.notifListeners, id)
		c.mu.Unlock()
	}
}

// OnExit registers a listener invoked when the shared DSH child exits.
func (c *BridgeClient) OnExit(fn func(BridgeExitInfo)) func() {
	c.mu.Lock()
	c.exitSeq++
	id := c.exitSeq
	c.exitListeners[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.exitListeners, id)
		c.mu.Unlock()
	}
}

func (c *BridgeClient) launch() {
	defer close(c.startDone)

	baseEnv := c.opts.BaseEnv
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	overrides := make(map[string]*string, len(c.opts.Env))
	for k, v := range c.opts.Env {
		val := v
		overrides[k] = &val
	}
	env := proxysdk.EnvSlice(baseEnv, overrides)

	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: c.opts.Command,
		Args:   c.opts.Args,
		Dir:    c.opts.Dir,
		Env:    env,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		c.startErr = &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Cannot start DSH: %v", err),
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
		}
		return
	}

	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		_ = sp.Stop(defaultStopGrace)
		c.startErr = &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    "DSH bridge stopped before initialization completed.",
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
		}
		return
	}
	wch := make(chan *bridgeWriteReq, 64)
	wstop := make(chan struct{})
	ioDone := make(chan struct{})
	c.proc = sp
	c.lastProc = sp
	c.ioDone = ioDone
	c.writeCh = wch
	c.writerStop = wstop
	c.mu.Unlock()

	go func(stdin io.WriteCloser, ch <-chan *bridgeWriteReq, stop <-chan struct{}) {
		defer func() {
			if stdin != nil {
				_ = stdin.Close()
			}
		}()
		for {
			select {
			case <-stop:
				return
			case req := <-ch:
				if req == nil {
					continue
				}
				if req.ctx.Err() != nil {
					req.state.CompareAndSwap(bridgeWritePending, bridgeWriteCancelled)
					req.done <- req.ctx.Err()
					continue
				}
				if !req.deadline.IsZero() && time.Now().After(req.deadline) {
					req.state.CompareAndSwap(bridgeWritePending, bridgeWriteCancelled)
					req.done <- errors.New("DSH stdin write timed out")
					continue
				}
				if !req.state.CompareAndSwap(bridgeWritePending, bridgeWriteWriting) {
					req.done <- errors.New("DSH stdin write cancelled")
					continue
				}
				_, werr := stdin.Write(req.data)
				req.done <- werr
			}
		}
	}(sp.Stdin, wch, wstop)

	var ioWg sync.WaitGroup
	ioWg.Add(2)
	go func() {
		defer func() {
			if sp.Stderr != nil {
				_ = sp.Stderr.Close()
			}
			ioWg.Done()
		}()
		c.readStderr(sp.Stderr)
	}()
	go func() {
		defer func() {
			if sp.Stdout != nil {
				_ = sp.Stdout.Close()
			}
			ioWg.Done()
		}()
		c.readStdout(sp.Stdout)
	}()

	go func() {
		waitErr := sp.Wait()
		// Reap any surviving descendants in the bridge's process group before
		// awaiting pipe EOF so orphaned descendants cannot survive or wedge ioWg.
		_ = sp.Stop(defaultStopGrace)
		ioWg.Wait()
		close(ioDone)
		c.handleProcessExit(sp, waitErr)
	}()

	initCtx, cancel := context.WithTimeout(context.Background(), c.opts.StartTimeout)
	defer cancel()

	res, rerr := c.Request(initCtx, "initialize", map[string]any{
		"protocol": map[string]any{
			"versions": []string{"1.0"},
		},
	}, c.opts.StartTimeout)
	if rerr != nil {
		var bErr *BridgeClientError
		if errors.As(rerr, &bErr) {
			if strings.Contains(bErr.Message, "exceeded") {
				bErr = &BridgeClientError{
					Code:       proxysdk.CodeDomainError,
					Message:    withStderrTail(fmt.Sprintf("DSH did not answer the Bridge handshake within %d ms.", c.opts.StartTimeout.Milliseconds()), c.tail.String()),
					DomainCode: string(proxysdk.DomainRuntimeUnavailable),
				}
			}
			c.startErr = bErr
		} else {
			c.startErr = &BridgeClientError{
				Code:       proxysdk.CodeDomainError,
				Message:    withStderrTail(rerr.Error(), c.tail.String()),
				DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			}
		}
		_ = c.Stop()
		return
	}
	c.startResult = res
}

func (c *BridgeClient) readStderr(r io.Reader) {
	if r == nil {
		return
	}
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := string(buf[:n])
			c.tail.Push(chunk)
			lines := strings.Split(chunk, "\n")
			var b strings.Builder
			for _, line := range lines {
				if line != "" {
					b.WriteString("[dsh] ")
					b.WriteString(line)
					b.WriteByte('\n')
				}
			}
			if mirrored := b.String(); mirrored != "" {
				if c.opts.StderrSink != nil {
					c.opts.StderrSink(mirrored)
				} else {
					_, _ = os.Stderr.WriteString(mirrored)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *BridgeClient) readStdout(r io.Reader) {
	if r == nil {
		return
	}
	fr := proxysdk.NewFrameReader(r, proxysdk.MaxNDJSONLineBytes)
	for {
		line, err := fr.ReadLine()
		if err != nil {
			return
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if uerr := json.Unmarshal([]byte(line), &record); uerr != nil || record == nil {
			continue
		}
		c.handleLine(record)
	}
}

func (c *BridgeClient) handleLine(record map[string]any) {
	if v, _ := record["jsonrpc"].(string); v != "2.0" {
		return
	}
	if id, ok := record["id"].(string); ok && id != "" {
		c.mu.Lock()
		pending := c.pending[id]
		if pending != nil {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if pending == nil {
			return
		}
		if rawErr, hasErr := record["error"]; hasErr && rawErr != nil {
			errMap, _ := rawErr.(map[string]any)
			code := proxysdk.CodeInternalError
			if fc, ok := errMap["code"].(float64); ok {
				code = int(fc)
			}
			msg, _ := errMap["message"].(string)
			if msg == "" {
				msg = "bridge error"
			}
			var domainCode string
			var retryable bool
			if dataMap, ok := errMap["data"].(map[string]any); ok {
				domainCode, _ = dataMap["domainCode"].(string)
				retryable, _ = dataMap["retryable"].(bool)
			}
			pending.ch <- bridgeReply{
				err: &BridgeClientError{
					Code:       code,
					Message:    msg,
					DomainCode: domainCode,
					Retryable:  retryable,
				},
			}
			return
		}
		resMap, _ := record["result"].(map[string]any)
		if resMap == nil {
			resMap = map[string]any{}
		}
		pending.ch <- bridgeReply{result: resMap}
		return
	}

	if method, ok := record["method"].(string); ok && method != "" {
		params, _ := record["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}
		notif := BridgeNotification{Method: method, Params: params}
		c.mu.Lock()
		listeners := make([]func(BridgeNotification), 0, len(c.notifListeners))
		for _, fn := range c.notifListeners {
			listeners = append(listeners, fn)
		}
		c.mu.Unlock()
		for _, fn := range listeners {
			fn(notif)
		}
	}
}

func (c *BridgeClient) handleProcessExit(sp *proxysdk.SupervisedProcess, waitErr error) {
	info := BridgeExitInfo{
		StderrTail: c.tail.String(),
	}
	if waitErr == nil {
		code := 0
		info.Code = &code
	} else {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				sigName := status.Signal().String()
				info.Signal = &sigName
			} else {
				code := exitErr.ExitCode()
				info.Code = &code
			}
		} else {
			code := -1
			info.Code = &code
		}
	}

	codeStr := "null"
	if info.Code != nil {
		codeStr = fmt.Sprintf("%d", *info.Code)
	}
	sigStr := "null"
	if info.Signal != nil {
		sigStr = *info.Signal
	}
	reason := withStderrTail(fmt.Sprintf("DSH exited (code=%s, signal=%s).", codeStr, sigStr), info.StderrTail)

	c.mu.Lock()
	c.lastExit = &info
	if c.proc == sp {
		c.proc = nil
		if c.writerStop != nil {
			close(c.writerStop)
			c.writerStop = nil
		}
		c.writeCh = nil
	}
	pendingMap := c.pending
	c.pending = make(map[string]*bridgePending)
	exitListeners := make([]func(BridgeExitInfo), 0, len(c.exitListeners))
	for _, fn := range c.exitListeners {
		exitListeners = append(exitListeners, fn)
	}
	c.mu.Unlock()

	for _, p := range pendingMap {
		p.ch <- bridgeReply{
			err: &BridgeClientError{
				Code:       proxysdk.CodeDomainError,
				Message:    fmt.Sprintf("Bridge request %s failed: %s", p.method, reason),
				DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			},
		}
	}
	for _, fn := range exitListeners {
		fn(info)
	}
}

// Request sends one gian.dsh.bridge/1.0 JSON-RPC request carrying `deadlineAt`.
func (c *BridgeClient) Request(ctx context.Context, method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = c.opts.RequestTimeout
	}
	if params == nil {
		params = map[string]any{}
	}

	c.mu.Lock()
	sp := c.proc
	wch := c.writeCh
	wstop := c.writerStop
	lastExit := c.lastExit
	if sp == nil || sp.Stdin == nil || wch == nil {
		c.mu.Unlock()
		if lastExit == nil {
			return nil, &BridgeClientError{
				Code:       proxysdk.CodeDomainError,
				Message:    "DSH is not running.",
				DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			}
		}
		codeStr := "null"
		if lastExit.Code != nil {
			codeStr = fmt.Sprintf("%d", *lastExit.Code)
		}
		sigStr := "null"
		if lastExit.Signal != nil {
			sigStr = *lastExit.Signal
		}
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    withStderrTail(fmt.Sprintf("DSH is not running (exited code=%s, signal=%s).", codeStr, sigStr), lastExit.StderrTail),
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
		}
	}
	c.nextID++
	id := fmt.Sprintf("dsh-%d", c.nextID)
	p := &bridgePending{
		method: method,
		ch:     make(chan bridgeReply, 1),
	}
	c.pending[id] = p
	c.mu.Unlock()

	timeoutMs := timeout.Milliseconds()
	fence := int64(DeadlineFenceMs)
	if quarter := timeoutMs / 4; quarter < fence {
		fence = quarter
	}
	deadlineAt := time.Now().UnixMilli() + timeoutMs - fence

	frame, err := proxysdk.MarshalCompactJSON(map[string]any{
		"jsonrpc":    "2.0",
		"id":         id,
		"method":     method,
		"params":     params,
		"deadlineAt": deadlineAt,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	writeDone := make(chan error, 1)
	wreq := &bridgeWriteReq{
		data:     append(frame, '\n'),
		ctx:      ctx,
		deadline: deadline,
		done:     writeDone,
	}

	// Non-blocking enqueue + bounded write wait so a wedged non-reading child
	// process can never defeat RPC timeouts or context cancellation.
	select {
	case wch <- wreq:
	case <-wstop:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Failed to write bridge request %s: stdin closed", method),
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
		}
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Bridge request %s exceeded %d ms; DSH stdin is blocked.", method, timeoutMs),
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			Retryable:  true,
		}
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Bridge request %s cancelled.", method),
			DomainCode: string(proxysdk.DomainCancelled),
		}
	}

	select {
	case werr := <-writeDone:
		if werr != nil {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			return nil, &BridgeClientError{
				Code:       proxysdk.CodeDomainError,
				Message:    fmt.Sprintf("Failed to write bridge request %s: %v", method, werr),
				DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			}
		}
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if !wreq.state.CompareAndSwap(bridgeWritePending, bridgeWriteCancelled) {
			c.invalidateAmbiguousGeneration(sp)
		}
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Bridge request %s exceeded %d ms; DSH stdin is blocked.", method, timeoutMs),
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			Retryable:  true,
		}
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if !wreq.state.CompareAndSwap(bridgeWritePending, bridgeWriteCancelled) {
			c.invalidateAmbiguousGeneration(sp)
		}
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Bridge request %s cancelled.", method),
			DomainCode: string(proxysdk.DomainCancelled),
		}
	}

	select {
	case reply := <-p.ch:
		return reply.result, reply.err
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Bridge request %s exceeded %d ms; DSH does not run it after its deadline.", method, timeoutMs),
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			Retryable:  true,
		}
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &BridgeClientError{
			Code:       proxysdk.CodeDomainError,
			Message:    fmt.Sprintf("Bridge request %s cancelled.", method),
			DomainCode: string(proxysdk.DomainCancelled),
		}
	}
}

func (c *BridgeClient) invalidateAmbiguousGeneration(sp *proxysdk.SupervisedProcess) {
	c.mu.Lock()
	if c.proc == sp {
		c.proc = nil
		if c.writerStop != nil {
			close(c.writerStop)
			c.writerStop = nil
		}
		c.writeCh = nil
	}
	c.mu.Unlock()
	if sp != nil {
		go func() {
			_ = sp.Stop(defaultStopGrace)
		}()
	}
}

// Stop terminates the supervised DSH child process group cleanly and ensures
// all parent-owned pipe descriptors are deterministically closed. Idempotent.
func (c *BridgeClient) Stop() error {
	c.mu.Lock()
	c.stopped = true
	sp := c.proc
	if sp == nil {
		sp = c.lastProc
	}
	ioDone := c.ioDone
	c.proc = nil
	if c.writerStop != nil {
		close(c.writerStop)
		c.writerStop = nil
	}
	c.writeCh = nil
	c.mu.Unlock()
	if sp == nil {
		return nil
	}
	err := sp.Stop(defaultStopGrace)
	if ioDone != nil {
		select {
		case <-ioDone:
		case <-time.After(500 * time.Millisecond):
			if sp.Stdout != nil {
				_ = sp.Stdout.Close()
			}
			if sp.Stderr != nil {
				_ = sp.Stderr.Close()
			}
		}
	}
	if sp.Stdin != nil {
		_ = sp.Stdin.Close()
	}
	return err
}
