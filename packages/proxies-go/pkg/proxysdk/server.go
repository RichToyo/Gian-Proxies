package proxysdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
)

// ParseWireRequest parses a single NDJSON line into a validated WireRequest.
// Valid JSON non-object values (such as JSON arrays or primitives) return
// INVALID_REQUEST (-32600), while malformed JSON returns PARSE_ERROR (-32700).
func ParseWireRequest(line string) (WireRequest, error) {
	var anyVal any
	if err := json.Unmarshal([]byte(line), &anyVal); err != nil {
		return WireRequest{}, &WireRequestError{Code: CodeParseError, Message: "Parse error."}
	}
	if _, isObj := anyVal.(map[string]any); !isObj {
		return WireRequest{}, &WireRequestError{Code: CodeInvalidRequest, Message: "Invalid Request."}
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil || raw == nil {
		return WireRequest{}, &WireRequestError{Code: CodeInvalidRequest, Message: "Invalid Request."}
	}

	var version string
	if v, ok := raw["jsonrpc"]; !ok || json.Unmarshal(v, &version) != nil || version != JSONRPCVersion {
		return WireRequest{}, &WireRequestError{Code: CodeInvalidRequest, Message: "Invalid Request."}
	}

	var id string
	if v, ok := raw["id"]; !ok || json.Unmarshal(v, &id) != nil || id == "" {
		return WireRequest{}, &WireRequestError{Code: CodeInvalidRequest, Message: "Invalid Request."}
	}

	var method string
	if v, ok := raw["method"]; !ok || json.Unmarshal(v, &method) != nil || method == "" {
		return WireRequest{}, &WireRequestError{Code: CodeInvalidRequest, Message: "Invalid Request."}
	}

	params := json.RawMessage(`{}`)
	if v, ok := raw["params"]; ok && len(v) > 0 {
		trimmed := strings.TrimSpace(string(v))
		if trimmed == "null" || !strings.HasPrefix(trimmed, "{") {
			return WireRequest{}, &WireRequestError{Code: CodeInvalidParams, Message: "Invalid params."}
		}
		params = v
	}

	return WireRequest{
		ID:         id,
		Method:     method,
		Params:     params,
		Extensions: raw["extensions"],
	}, nil
}

// RecoverRequestID extracts a best-effort string request id from a malformed line.
func RecoverRequestID(line string) *string {
	var partial struct {
		ID any `json:"id"`
	}
	if err := json.Unmarshal([]byte(line), &partial); err != nil {
		return nil
	}
	if s, ok := partial.ID.(string); ok && s != "" {
		return &s
	}
	return nil
}

// RespondFunc answers a single WireRequest once. Calling it multiple times is a no-op.
type RespondFunc func(result any, err error)

// Handler handles gian.proxy JSON-RPC requests and owns the runtime lifecycle.
type Handler interface {
	Dispatch(ctx context.Context, req WireRequest, respond RespondFunc) error
	Close() error
}

// MethodHandlerFunc is a typed RPC handler registered on a Router.
type MethodHandlerFunc func(ctx context.Context, req WireRequest) (any, error)

// Router dispatches canonical gian.proxy RPC methods to registered handlers.
type Router struct {
	mu       sync.RWMutex
	handlers map[string]MethodHandlerFunc
	onClose  func() error
}

// NewRouter creates a new RPC Router.
func NewRouter(onClose func() error) *Router {
	return &Router{
		handlers: make(map[string]MethodHandlerFunc),
		onClose:  onClose,
	}
}

// Handle registers a handler for a specific RPC method name.
func (r *Router) Handle(method string, fn MethodHandlerFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[method] = fn
}

// Dispatch routes req to the registered handler or returns METHOD_NOT_FOUND.
func (r *Router) Dispatch(ctx context.Context, req WireRequest, respond RespondFunc) error {
	r.mu.RLock()
	fn, ok := r.handlers[req.Method]
	r.mu.RUnlock()
	if !ok {
		respond(nil, &WireRequestError{
			Code:    CodeMethodNotFound,
			Message: fmt.Sprintf("Method %q not found.", req.Method),
		})
		return nil
	}
	res, err := fn(ctx, req)
	respond(res, err)
	return nil
}

// Close runs the router's close callback if set.
func (r *Router) Close() error {
	if r.onClose != nil {
		return r.onClose()
	}
	return nil
}

// ServerOptions configures a gian.proxy stdio JSON-RPC 2.0 server.
type ServerOptions struct {
	Tag              string
	ErrorMapper      ErrorMapper
	MaxLineBytes     int
	BarrierMethods   map[string]bool
	PipelinedMethods map[string]bool
	OvertakeMethods  map[string]bool
	LaneKey          func(req WireRequest) string
	InstallSignals   bool
	Input            io.Reader
	Output           io.Writer
	Stderr           io.Writer
	CreateHandler    func(emit NotificationSink, emitImmediate NotificationSink) (Handler, error)

	// Reject overlong NDJSON requests and resume at the next line boundary.
	RecoverOversizedLines bool
}

type heldNotification struct {
	method string
	params any
}

type sessionGateState struct {
	holders  int
	flushing bool
	held     []heldNotification
}

// notificationGate enforces per-session Response-before-Notification ordering
// with strict FIFO draining so slow requests on one session (or global
// quota/catalog probes) never stall unrelated sessions, and concurrent emits
// during a drain never overtake already-queued notifications.
type notificationGate struct {
	mu     sync.Mutex
	cond   *sync.Cond
	states map[string]*sessionGateState
	writer *FrameWriter
}

func newNotificationGate(writer *FrameWriter) *notificationGate {
	g := &notificationGate{
		states: make(map[string]*sessionGateState),
		writer: writer,
	}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *notificationGate) stateLocked(key string) *sessionGateState {
	st, ok := g.states[key]
	if !ok {
		st = &sessionGateState{}
		g.states[key] = st
	}
	return st
}

func (g *notificationGate) acquire(key string) {
	g.mu.Lock()
	g.stateLocked(key).holders++
	g.mu.Unlock()
}

func (g *notificationGate) release(key string) {
	g.mu.Lock()
	st := g.states[key]
	if st == nil {
		g.mu.Unlock()
		return
	}
	st.holders--
	if st.holders < 0 {
		st.holders = 0
	}
	if st.holders > 0 || st.flushing {
		g.mu.Unlock()
		return
	}
	if len(st.held) == 0 {
		delete(g.states, key)
		g.mu.Unlock()
		return
	}
	st.flushing = true
	g.drainLocked(key, st)
}

// flushForce unconditionally flushes all currently held notifications for key
// even when another concurrent holder exists on the same key (used by
// sidechat.close per Contract §10.5.4). Preserves strict FIFO ordering.
func (g *notificationGate) flushForce(key string) {
	g.mu.Lock()
	for {
		st := g.states[key]
		if st == nil || len(st.held) == 0 {
			if st != nil && st.flushing {
				g.cond.Wait()
				continue
			}
			g.mu.Unlock()
			return
		}
		if st.flushing {
			g.cond.Wait()
			continue
		}
		st.flushing = true
		batch := st.held
		st.held = nil
		g.mu.Unlock()

		for _, n := range batch {
			_ = g.writer.WriteNotification(n.method, n.params)
		}

		g.mu.Lock()
		st.flushing = false
		if st.holders == 0 && len(st.held) == 0 {
			delete(g.states, key)
		}
		g.cond.Broadcast()
		g.mu.Unlock()
		return
	}
}

// drainLocked drains st.held strictly FIFO while keeping st.flushing=true so
// any concurrent emit(key) appends to st.held instead of overtaking queued items.
func (g *notificationGate) drainLocked(key string, st *sessionGateState) {
	for {
		if st.holders > 0 || len(st.held) == 0 {
			st.flushing = false
			if st.holders == 0 && len(st.held) == 0 {
				delete(g.states, key)
			}
			g.cond.Broadcast()
			g.mu.Unlock()
			return
		}
		batch := st.held
		st.held = nil
		g.mu.Unlock()

		for _, n := range batch {
			_ = g.writer.WriteNotification(n.method, n.params)
		}

		g.mu.Lock()
	}
}

func notificationSessionKey(params any) string {
	switch p := params.(type) {
	case SessionNotificationParams:
		return p.SessionID
	case *SessionNotificationParams:
		if p != nil {
			return p.SessionID
		}
	case TurnNotificationParams:
		return p.SessionID
	case *TurnNotificationParams:
		if p != nil {
			return p.SessionID
		}
	case map[string]any:
		if s, ok := p["sessionId"].(string); ok {
			return s
		}
	}
	return ""
}

func (g *notificationGate) emit(method string, params any) {
	key := notificationSessionKey(params)
	g.mu.Lock()
	st := g.states[key]
	if st != nil && (st.holders > 0 || st.flushing) {
		st.held = append(st.held, heldNotification{method: method, params: params})
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	_ = g.writer.WriteNotification(method, params)
}

func (g *notificationGate) emitImmediate(method string, params any) {
	_ = g.writer.WriteNotification(method, params)
}

// taskScheduler implements barrier, pipelined/overtake, and per-lane
// serialization matching packages/proxy-kit/src/task-queue.ts. Barriers wait
// on ALL previously enqueued tasks (lanes, pipelined, overtake, and prior barriers).
type taskScheduler struct {
	mu       sync.Mutex
	lanes    map[string]chan struct{}
	active   map[chan struct{}]struct{}
	barrier  chan struct{}
	inFlight sync.WaitGroup
}

func newTaskScheduler() *taskScheduler {
	return &taskScheduler{
		lanes:  make(map[string]chan struct{}),
		active: make(map[chan struct{}]struct{}),
	}
}

func (ts *taskScheduler) trackLocked() chan struct{} {
	done := make(chan struct{})
	ts.active[done] = struct{}{}
	ts.inFlight.Add(1)
	return done
}

func (ts *taskScheduler) untrack(done chan struct{}) {
	ts.mu.Lock()
	delete(ts.active, done)
	ts.mu.Unlock()
	close(done)
	ts.inFlight.Done()
}

func (ts *taskScheduler) enqueueBarrier(fn func()) {
	ts.mu.Lock()
	prevBarrier := ts.barrier
	waitAll := make([]chan struct{}, 0, len(ts.active))
	for ch := range ts.active {
		waitAll = append(waitAll, ch)
	}
	nextBarrier := ts.trackLocked()
	ts.barrier = nextBarrier
	ts.mu.Unlock()

	go func() {
		defer ts.untrack(nextBarrier)
		if prevBarrier != nil {
			<-prevBarrier
		}
		for _, ch := range waitAll {
			<-ch
		}
		fn()
	}()
}

func (ts *taskScheduler) enqueuePipelined(fn func()) {
	ts.mu.Lock()
	b := ts.barrier
	done := ts.trackLocked()
	ts.mu.Unlock()

	go func() {
		defer ts.untrack(done)
		if b != nil {
			<-b
		}
		fn()
	}()
}

func (ts *taskScheduler) enqueueLane(key string, fn func()) {
	ts.mu.Lock()
	b := ts.barrier
	prev := ts.lanes[key]
	cur := ts.trackLocked()
	ts.lanes[key] = cur
	ts.mu.Unlock()

	go func() {
		defer func() {
			ts.mu.Lock()
			if ts.lanes[key] == cur {
				delete(ts.lanes, key)
			}
			ts.mu.Unlock()
			ts.untrack(cur)
		}()
		if b != nil {
			<-b
		}
		if prev != nil {
			<-prev
		}
		fn()
	}()
}

func (ts *taskScheduler) drain() {
	ts.inFlight.Wait()
}

// RunServer executes the gian.proxy/2.0-2.3 NDJSON request loop until shutdown,
// stdin EOF, SIGINT/SIGTERM, or a framing violation. Returns the desired process
// exit code (0 on clean shutdown, 1 on framing/cleanup failure).
func RunServer(ctx context.Context, opts ServerOptions) int {
	in := opts.Input
	if in == nil {
		in = os.Stdin
	}
	out := opts.Output
	if out == nil {
		out = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	maxBytes := opts.MaxLineBytes
	if maxBytes <= 0 {
		maxBytes = MaxNDJSONLineBytes
	}

	writer := NewFrameWriter(out, maxBytes, opts.ErrorMapper)
	gate := newNotificationGate(writer)

	handler, err := opts.CreateHandler(gate.emit, gate.emitImmediate)
	if err != nil {
		fmt.Fprintf(stderr, "[%s:init] %s\n", opts.Tag, RedactSensitiveText(err.Error()))
		return 1
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var (
		closeOnce sync.Once
		closeErr  error
	)
	closeHandler := func() error {
		closeOnce.Do(func() {
			if handler != nil {
				closeErr = handler.Close()
			}
		})
		return closeErr
	}

	scheduler := newTaskScheduler()

	var (
		stopMu       sync.Mutex
		stopReading  bool
		exitCode     = 0
		stopReadCh   = make(chan struct{})
		stopReadOnce sync.Once
	)
	requestGracefulStop := func(code int) {
		stopMu.Lock()
		stopReading = true
		if code != 0 {
			exitCode = code
		}
		stopMu.Unlock()
		stopReadOnce.Do(func() { close(stopReadCh) })
	}
	requestStop := func(code int) {
		requestGracefulStop(code)
		cancelRun()
	}

	if opts.InstallSignals {
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sigCh)
		go func() {
			select {
			case <-sigCh:
				requestStop(0)
			case <-runCtx.Done():
			}
		}()
	}

	dispatch := func(req WireRequest) {
		holding := !opts.PipelinedMethods[req.Method]
		gateKey := ExtractSessionLaneKey(req)
		if holding {
			gate.acquire(gateKey)
		}
		var releaseOnce sync.Once
		release := func() {
			if holding {
				releaseOnce.Do(func() { gate.release(gateKey) })
			}
		}

		var respondedOnce sync.Once
		responded := false
		respond := func(result any, rerr error) {
			respondedOnce.Do(func() {
				responded = true
				// Contract §10.5.4: successful sidechat.close and session.close ALWAYS flush
				// held notifications for their session BEFORE writing their Response,
				// even when another concurrent holder exists on the same key.
				if (req.Method == MethodSidechatClose || req.Method == MethodSessionClose) && rerr == nil {
					release()
					gate.flushForce(gateKey)
				}
				if rerr != nil {
					_ = writer.WriteError(&req.ID, rerr)
				} else {
					_ = writer.WriteResult(req.ID, result)
				}
				release()
			})
		}

		defer func() {
			if rec := recover(); rec != nil {
				respond(nil, ErrInternal(fmt.Sprintf("panic handling %s: %v", req.Method, rec)))
				requestStop(1)
			}
			release()
			if req.Method == MethodShutdown {
				// Stop reading new frames and let scheduler.drain() finish concurrent
				// in-flight handlers before cancelling runCtx (SDK-P2-3).
				requestGracefulStop(0)
			}
		}()

		derr := handler.Dispatch(runCtx, req, respond)
		if derr != nil {
			respond(nil, derr)
		} else if !responded {
			respond(nil, ErrInternal(fmt.Sprintf("%s settled without a Response.", req.Method)))
		}
	}

	type readEvent struct {
		line        string
		err         error
		recoverable bool
	}
	lineCh := make(chan readEvent, 16)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(lineCh)
		reader := NewFrameReader(in, maxBytes)
		reader.recoverOversize = opts.RecoverOversizedLines
		for {
			line, rerr := reader.ReadLine()
			wireErr, ok := rerr.(*WireRequestError)
			recoverable := opts.RecoverOversizedLines && ok && !wireErr.Fatal
			select {
			case lineCh <- readEvent{line: line, err: rerr, recoverable: recoverable}:
			case <-runCtx.Done():
				return
			}
			if rerr != nil && !recoverable {
				return
			}
		}
	}()

	// If context is cancelled while reader is blocked on a closable non-stdin
	// stream (e.g. socketpair/pipe), close it so the reader goroutine exits cleanly.
	go func() {
		<-runCtx.Done()
		if in != os.Stdin {
			if closer, ok := in.(io.Closer); ok {
				_ = closer.Close()
			}
		}
	}()

readLoop:
	for {
		stopMu.Lock()
		stopped := stopReading
		stopMu.Unlock()
		if stopped {
			break
		}

		select {
		case <-stopReadCh:
			break readLoop
		case <-runCtx.Done():
			break readLoop
		case ev, ok := <-lineCh:
			if !ok {
				break readLoop
			}
			if ev.err != nil {
				if errors.Is(ev.err, io.EOF) {
					break readLoop
				}
				_ = writer.WriteError(nil, ev.err)
				if ev.recoverable {
					continue
				}
				requestStop(1)
				break readLoop
			}
			if strings.TrimSpace(ev.line) == "" {
				continue
			}
			req, perr := ParseWireRequest(ev.line)
			if perr != nil {
				id := RecoverRequestID(ev.line)
				_ = writer.WriteError(id, perr)
				continue
			}

			r := req
			switch {
			case opts.BarrierMethods[r.Method]:
				scheduler.enqueueBarrier(func() { dispatch(r) })
			case opts.PipelinedMethods[r.Method] || opts.OvertakeMethods[r.Method]:
				scheduler.enqueuePipelined(func() { dispatch(r) })
			default:
				key := ""
				if opts.LaneKey != nil {
					key = opts.LaneKey(r)
				}
				scheduler.enqueueLane(key, func() { dispatch(r) })
			}
		}
	}

	scheduler.drain()
	cancelRun()
	if in != os.Stdin {
		if closer, ok := in.(io.Closer); ok {
			_ = closer.Close()
			<-readerDone
		}
	}
	if cerr := closeHandler(); cerr != nil {
		fmt.Fprintf(stderr, "[%s:shutdown] cleanup failed: %s\n", opts.Tag, RedactSensitiveText(cerr.Error()))
		return 1
	}

	stopMu.Lock()
	code := exitCode
	stopMu.Unlock()
	return code
}

// ExtractSessionLaneKey extracts params.sessionId or params.sidechatId for lane routing.
func ExtractSessionLaneKey(req WireRequest) string {
	var p struct {
		SessionID  string `json:"sessionId"`
		SidechatID string `json:"sidechatId"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return ""
	}
	if p.SessionID != "" {
		return p.SessionID
	}
	return p.SidechatID
}
