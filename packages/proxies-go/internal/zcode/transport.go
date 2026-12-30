package zcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// MaxInnerLineBytes enforces the 16 MiB inner NDJSON cap.
	MaxInnerLineBytes = proxysdk.MaxNDJSONLineBytes

	stderrTailMaxLines = 12
	stderrTailMaxChars = 1200

	defaultInnerRequestTimeout = 30 * time.Second
	defaultTransportStopGrace  = 3 * time.Second
)

// InnerErrorShape mirrors ZCode Protocol v1 error payloads.
type InnerErrorShape struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// InnerError is returned when the ZCode app-server returns an error, times out,
// or exits while a request is pending.
type InnerError struct {
	Code    int
	Message string
	Data    any
}

func (e *InnerError) Error() string {
	return e.Message
}

// ReverseAnswer is returned by a ReverseHandler.
type ReverseAnswer struct {
	Result any
	Error  *InnerErrorShape
	Defer  bool
}

// ReverseHandler handles server-initiated reverse requests from ZCode.
type ReverseHandler func(params map[string]any, transportID string) ReverseAnswer

// InnerNotification represents an inbound ZCode notification `{method, params}`.
type InnerNotification struct {
	Method string
	Params map[string]any
}

// InnerRuntimeFailure represents a bounded stderr ProviderBusinessError hint.
type InnerRuntimeFailure struct {
	Kind         string
	ProviderCode string
	DomainCode   string
	Message      string
	Retryable    bool
}

var (
	keptGianVariables = map[string]bool{
		proxysdk.PluginIDEnv:      true,
		proxysdk.PluginDataDirEnv: true,
	}
	droppedAppServerVariables = map[string]bool{
		"NODE_OPTIONS":                    true,
		"NODE_CHANNEL_FD":                 true,
		"NODE_CHANNEL_SERIALIZATION_MODE": true,
		"NODE_UNIQUE_ID":                  true,
		"ELECTRON_RUN_AS_NODE":            true,
		"ELECTRON_NO_ATTACH_CONSOLE":      true,
	}
	macosToolPaths = []string{
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}
	ansiEscapeRe            = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	providerBusinessErrorRe = regexp.MustCompile(`ProviderBusinessError:\s*\[([0-9A-Za-z_-]{1,64})\]`)
	uuidRe                  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

const credentialCiphertextMaxChars = (1048576/3+1)*4 + 128

// BuildAppServerEnvironment prepares the isolated child environment for the
// ZCode app-server process, matching packages/proxies/zcode-proxy/src/inner/transport.ts.
func BuildAppServerEnvironment(source []string, home, tmpdir string) map[string]string {
	env := make(map[string]string, len(source)+4)
	for _, kv := range source {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if strings.HasPrefix(k, "GIAN_") && !keptGianVariables[k] {
			continue
		}
		if droppedAppServerVariables[k] {
			continue
		}
		env[k] = v
	}

	seen := make(map[string]bool)
	var pathParts []string
	for _, entry := range strings.Split(env["PATH"], ":") {
		if entry != "" && !seen[entry] {
			seen[entry] = true
			pathParts = append(pathParts, entry)
		}
	}
	for _, p := range macosToolPaths {
		if !seen[p] {
			seen[p] = true
			pathParts = append(pathParts, p)
		}
	}
	env["PATH"] = strings.Join(pathParts, ":")
	env["HOME"] = home
	if env["TMPDIR"] == "" && tmpdir != "" {
		env["TMPDIR"] = tmpdir
	}
	if env["LANG"] == "" && env["LC_ALL"] == "" {
		env["LANG"] = "en_US.UTF-8"
	}
	return env
}

// ParseInnerRuntimeFailure parses a ZCode stderr ProviderBusinessError line.
func ParseInnerRuntimeFailure(line string) *InnerRuntimeFailure {
	m := providerBusinessErrorRe.FindStringSubmatch(line)
	if len(m) < 2 {
		return nil
	}
	code := m[1]
	msg := fmt.Sprintf("ZCode provider rejected the turn (code %s).", code)
	if code == "1113" {
		msg = "ZCode provider rejected the turn because the account has no available resource package."
	}
	return &InnerRuntimeFailure{
		Kind:         "provider-business-error",
		ProviderCode: code,
		DomainCode:   string(proxysdk.DomainRuntimeError),
		Message:      msg,
		Retryable:    false,
	}
}

// GianRuntimePreferences mirrors the frozen Gian runtime preference profile.
var (
	GianMaterializationPreferences = map[string]any{
		"nativeSearchEnhancementsEnabled":      false,
		"memoryEnabled":                        false,
		"askUserQuestionAutoResolutionEnabled": false,
		"modelContextBudgetStrategy":           "preflight-v1",
	}
	GianUserExecutionPreferences = map[string]any{
		"nativeSearchEnhancementsEnabled":      false,
		"memoryEnabled":                        false,
		"askUserQuestionAutoResolutionEnabled": false,
		"modelContextBudgetStrategy":           "preflight-v1",
		"integratedTerminalShell":              map[string]any{"mode": "auto"},
	}
)

// AnswerCredentialCipherRequest answers `interaction/requestCredentialCipher`
// exactly as upstream ZCode hosts do without touching the OS Keychain.
func AnswerCredentialCipherRequest(params map[string]any) ReverseAnswer {
	if len(params) != 3 {
		return ReverseAnswer{Error: &InnerErrorShape{Code: proxysdk.CodeInvalidParams, Message: "Credential cipher is unavailable"}}
	}
	reqID, ok1 := params["requestId"].(string)
	op, ok2 := params["operation"].(string)
	val, ok3 := params["value"].(string)
	if !ok1 || !uuidRe.MatchString(reqID) ||
		!ok2 || (op != "encrypt" && op != "decrypt") ||
		!ok3 || len(val) > credentialCiphertextMaxChars {
		return ReverseAnswer{Error: &InnerErrorShape{Code: proxysdk.CodeInvalidParams, Message: "Credential cipher is unavailable"}}
	}
	return ReverseAnswer{
		Result: map[string]any{
			"requestId": reqID,
			"result": map[string]any{
				"ok": false,
				"error": map[string]any{
					"code": "CREDENTIAL_SECURE_STORAGE_UNAVAILABLE",
					"message": "Gian does not hold the ZCode credential key; the ZCode Runtime reads its own system " +
						"credential store. Unlock the macOS Keychain and allow access when asked, then retry.",
				},
			},
		},
	}
}

// RegisterGianReverseHandlers installs the standard non-interactive reverse
// request handlers on transport before spawn.
func RegisterGianReverseHandlers(t *ZCodeTransport) {
	t.RegisterReverseHandler("session/requestRuntimePreferences", func(params map[string]any, _ string) ReverseAnswer {
		if params["scope"] == "user-execution" {
			return ReverseAnswer{Result: GianUserExecutionPreferences}
		}
		return ReverseAnswer{Result: GianMaterializationPreferences}
	})
	t.RegisterReverseHandler("interaction/requestOfficialMcpAuthHeaders", func(_ map[string]any, _ string) ReverseAnswer {
		return ReverseAnswer{
			Error: &InnerErrorShape{
				Code:    proxysdk.CodeInternalError,
				Data:    map[string]any{"reason": "official_auth_unavailable"},
				Message: "Gian does not provide official MCP auth headers.",
			},
		}
	})
	t.RegisterReverseHandler("interaction/requestCredentialCipher", func(params map[string]any, _ string) ReverseAnswer {
		return AnswerCredentialCipherRequest(params)
	})
}

// TransportOptions configures one ZCode Protocol v1 app-server subprocess.
type TransportOptions struct {
	RuntimeBin     string
	CWD            string
	NodeBin        string
	RequestTimeout time.Duration
	ExtraArgs      []string
	LaunchMode     string // "desktop-stdio" (default) | "legacy-cwd"
	Env            map[string]string
	Getenv         func(string) string
	OnNotification func(InnerNotification)
	OnStderr       func(line string)
	OnDiagnostic   func(info map[string]any)
	OnRuntimeFail  func(failure InnerRuntimeFailure)
	OnExit         func(code *int, signal *string)
	OnExitGen      func(generation uint64, code *int, signal *string)
	ExitFence      *sync.RWMutex
}

type innerPending struct {
	ch chan innerReply
}

type innerReply struct {
	result any
	err    error
}

const (
	writeStatePending   int32 = 0
	writeStateWriting   int32 = 1
	writeStateCancelled int32 = 2
)

type innerWriteReq struct {
	data     []byte
	ctx      context.Context
	deadline time.Time
	state    atomic.Int32
	done     chan error
}

// ZCodeTransport manages a single ZCode app-server process in its own POSIX
// process group, speaking ZCode Protocol v1 NDJSON (no "jsonrpc" key) with
// bidirectional reverse requests.
type ZCodeTransport struct {
	opts TransportOptions

	mu              sync.Mutex
	generation      uint64
	starting        bool
	cancelStart     bool
	proc            *proxysdk.SupervisedProcess
	ioDone          chan struct{}
	writeCh         chan *innerWriteReq
	writerStop      chan struct{}
	nextID          int
	pending         map[string]*innerPending
	lateResponses   map[string]bool
	reverseHandlers map[string]ReverseHandler
	stderrLines     []string
	lastFailLine    string
	lastFailAt      time.Time
	exited          bool
	exitCode        *int
	exitSignal      *string
}

// NewZCodeTransport constructs a ZCodeTransport (not yet started).
func NewZCodeTransport(opts TransportOptions) *ZCodeTransport {
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultInnerRequestTimeout
	}
	if opts.LaunchMode == "" {
		opts.LaunchMode = "desktop-stdio"
	}
	return &ZCodeTransport{
		opts:            opts,
		pending:         make(map[string]*innerPending),
		lateResponses:   make(map[string]bool),
		reverseHandlers: make(map[string]ReverseHandler),
	}
}

// RegisterReverseHandler binds a handler for a server reverse request method.
func (t *ZCodeTransport) RegisterReverseHandler(method string, fn ReverseHandler) {
	t.mu.Lock()
	t.reverseHandlers[method] = fn
	t.mu.Unlock()
}

// Start spawns the ZCode app-server child process.
func (t *ZCodeTransport) Start() error {
	t.mu.Lock()
	if t.starting || (t.proc != nil && !t.exited) {
		t.mu.Unlock()
		return fmt.Errorf("ZCode transport already started")
	}
	t.starting = true
	t.cancelStart = false
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.starting = false
		t.mu.Unlock()
	}()

	var launchArgs []string
	if t.opts.LaunchMode == "legacy-cwd" {
		launchArgs = []string{"app-server", "--cwd", t.opts.CWD}
	} else {
		launchArgs = []string{"app-server", "--stdio", "--surface", "desktop"}
	}

	var bin string
	var args []string
	if t.opts.NodeBin != "" {
		bin = t.opts.NodeBin
		args = append(args, t.opts.ExtraArgs...)
		if t.opts.RuntimeBin != "" {
			args = append(args, t.opts.RuntimeBin)
		}
		args = append(args, launchArgs...)
	} else if isNodeScript(t.opts.RuntimeBin) {
		nodeBin, err := ResolveNodeBinary(t.opts.Getenv)
		if err != nil {
			return err
		}
		bin = nodeBin
		args = append(args, t.opts.ExtraArgs...)
		args = append(args, t.opts.RuntimeBin)
		args = append(args, launchArgs...)
	} else {
		bin = t.opts.RuntimeBin
		args = append(args, t.opts.ExtraArgs...)
		args = append(args, launchArgs...)
	}

	envMap := t.opts.Env
	if envMap == nil {
		home := ""
		if t.opts.Getenv != nil {
			home = t.opts.Getenv("HOME")
		} else {
			home = os.Getenv("HOME")
		}
		envMap = BuildAppServerEnvironment(os.Environ(), home, os.TempDir())
	}
	envSlice := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}

	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: bin,
		Args:   args,
		Dir:    t.opts.CWD,
		Env:    envSlice,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return runtimeUnhealthyError(fmt.Sprintf("Failed to spawn ZCode app-server: %v", err))
	}

	wch := make(chan *innerWriteReq, 64)
	wstop := make(chan struct{})
	ioDone := make(chan struct{})
	t.mu.Lock()
	if t.cancelStart {
		t.mu.Unlock()
		_ = sp.Stop(defaultTransportStopGrace)
		sp.CloseOutput()
		return fmt.Errorf("ZCode transport stopped during startup")
	}
	t.generation++
	t.proc = sp
	t.ioDone = ioDone
	t.writeCh = wch
	t.writerStop = wstop
	t.exited = false
	t.exitCode = nil
	t.exitSignal = nil
	t.stderrLines = nil
	t.mu.Unlock()

	go func(stdin io.WriteCloser, ch <-chan *innerWriteReq, stop <-chan struct{}) {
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
					req.state.CompareAndSwap(writeStatePending, writeStateCancelled)
					req.done <- req.ctx.Err()
					continue
				}
				if !req.deadline.IsZero() && time.Now().After(req.deadline) {
					req.state.CompareAndSwap(writeStatePending, writeStateCancelled)
					req.done <- errors.New("app-server stdin write timed out")
					continue
				}
				if !req.state.CompareAndSwap(writeStatePending, writeStateWriting) {
					req.done <- errors.New("app-server stdin write cancelled")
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
			if sp.Stdout != nil {
				_ = sp.Stdout.Close()
			}
			ioWg.Done()
		}()
		t.readStdout(sp, sp.Stdout)
		_ = sp.Stop(defaultTransportStopGrace)
	}()
	go func() {
		defer func() {
			if sp.Stderr != nil {
				_ = sp.Stderr.Close()
			}
			ioWg.Done()
		}()
		t.readStderr(sp.Stderr)
	}()
	go func() {
		waitErr := sp.Wait()
		// Reap any surviving descendants in the leader's process group before
		// awaiting pipe EOF so orphaned descendants cannot survive or wedge ioWg.
		_ = sp.Stop(defaultTransportStopGrace)
		ioWg.Wait()
		// Publish exited=true and drain pending replies strictly BEFORE closing
		// ioDone so Stop() -> Restart() (e.g. Park() -> ensureRunning()) never
		// observes stale exited=false.
		t.handleExit(sp, waitErr, ioDone)
	}()
	return nil
}

// Restart spawns a fresh app-server after an idle stop while preserving
// reverse handlers and callbacks.
func (t *ZCodeTransport) Restart() error {
	t.mu.Lock()
	if t.starting || (t.proc != nil && !t.exited) {
		t.mu.Unlock()
		return fmt.Errorf("ZCode transport is still running")
	}
	t.proc = nil
	t.exited = false
	t.exitCode = nil
	t.exitSignal = nil
	t.stderrLines = nil
	t.mu.Unlock()
	return t.Start()
}

// IsExited reports whether the current app-server child has exited.
func (t *ZCodeTransport) IsExited() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exited
}

// IsProcessDead reports whether the transport has already exited OR its
// underlying OS process has already terminated (non-blocking check on sp.Done).
func (t *ZCodeTransport) IsProcessDead() bool {
	t.mu.Lock()
	exited := t.exited
	sp := t.proc
	t.mu.Unlock()
	if exited {
		return true
	}
	if sp == nil {
		return false
	}
	select {
	case <-sp.Done():
		return true
	default:
		return false
	}
}

// Generation returns the monotonic process generation of the transport.
func (t *ZCodeTransport) Generation() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.generation
}

// IsGenerationExited reports whether gen is STILL the active transport generation
// and has exited (returns false once a newer generation has started).
func (t *ZCodeTransport) IsGenerationExited(gen uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.generation == gen && t.exited
}

// StderrTail returns the redacted bounded tail of child stderr.
func (t *ZCodeTransport) StderrTail() string {
	t.mu.Lock()
	joined := strings.Join(t.stderrLines, " | ")
	t.mu.Unlock()
	if len(joined) > stderrTailMaxChars {
		return "..." + proxysdk.TruncateUTF8TailBytes(joined, stderrTailMaxChars)
	}
	return joined
}

// Stop terminates the app-server process group cleanly and ensures all
// parent-owned pipe descriptors are deterministically closed.
func (t *ZCodeTransport) Stop() error {
	t.mu.Lock()
	t.cancelStart = true
	sp := t.proc
	ioDone := t.ioDone
	if t.writerStop != nil {
		close(t.writerStop)
		t.writerStop = nil
	}
	t.writeCh = nil
	t.mu.Unlock()
	if sp == nil {
		return nil
	}
	err := sp.Stop(defaultTransportStopGrace)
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

func (t *ZCodeTransport) readStderr(r io.Reader) {
	if r == nil {
		return
	}
	buf := make([]byte, 4096)
	var acc string
	for {
		n, err := r.Read(buf)
		if n > 0 {
			acc += string(buf[:n])
			for {
				idx := strings.IndexByte(acc, '\n')
				if idx < 0 {
					if len(acc) > 8000 {
						t.handleStderrLine(acc)
						acc = ""
					}
					break
				}
				line := acc[:idx]
				acc = acc[idx+1:]
				t.handleStderrLine(line)
			}
		}
		if err != nil {
			if acc != "" {
				t.handleStderrLine(acc)
			}
			return
		}
	}
}

func (t *ZCodeTransport) handleStderrLine(raw string) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	clipped := proxysdk.TruncateUTF8Bytes(line, 4000)
	redacted := proxysdk.RedactSensitiveText(clipped)
	clean := ansiEscapeRe.ReplaceAllString(redacted, "")
	clean = proxysdk.TruncateUTF8Bytes(clean, 400)

	t.mu.Lock()
	t.stderrLines = append(t.stderrLines, clean)
	if len(t.stderrLines) > stderrTailMaxLines {
		t.stderrLines = t.stderrLines[len(t.stderrLines)-stderrTailMaxLines:]
	}
	t.mu.Unlock()

	if t.opts.OnStderr != nil {
		t.opts.OnStderr(redacted)
	}

	if failure := ParseInnerRuntimeFailure(line); failure != nil {
		now := time.Now()
		t.mu.Lock()
		dup := t.lastFailLine == line && now.Sub(t.lastFailAt) < time.Second
		if !dup {
			t.lastFailLine = line
			t.lastFailAt = now
		}
		t.mu.Unlock()
		if !dup && t.opts.OnRuntimeFail != nil {
			t.opts.OnRuntimeFail(*failure)
		}
	}
}

func (t *ZCodeTransport) readStdout(sp *proxysdk.SupervisedProcess, r io.Reader) {
	if r == nil {
		return
	}
	fr := proxysdk.NewFrameReader(r, MaxInnerLineBytes)
	for {
		line, err := fr.ReadLine()
		if err != nil {
			var wireErr *proxysdk.WireRequestError
			if errors.As(err, &wireErr) && wireErr.Fatal {
				if t.opts.OnDiagnostic != nil {
					t.opts.OnDiagnostic(map[string]any{"kind": "line-limit-exceeded"})
				}
				_ = sp.Stop(time.Second)
			}
			return
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var record map[string]any
		if uerr := json.Unmarshal([]byte(trimmed), &record); uerr != nil || record == nil {
			if t.opts.OnDiagnostic != nil {
				t.opts.OnDiagnostic(map[string]any{"kind": "unparseable-line"})
			}
			continue
		}
		t.handleEnvelopeWithRaw(record, []byte(trimmed))
	}
}

func (t *ZCodeTransport) handleEnvelopeWithRaw(record map[string]any, rawLine []byte) {
	method, hasMethod := record["method"].(string)
	id, hasID := record["id"].(string)

	// Server reverse request: { id, method, params }
	if hasMethod && method != "" && hasID && id != "" {
		params, _ := record["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}
		if method == "interaction/requestUserInput" && len(rawLine) > 0 {
			if order := extractMCPElicitationPropertyOrderFromEnvelope(rawLine); len(order) > 0 {
				if schema, ok := params["schema"].(map[string]any); ok && schema != nil {
					schema[mcpPropertyOrderKey] = order
				}
			}
		}
		t.handleReverseRequest(id, method, params)
		return
	}

	// Notification: { method, params }
	if hasMethod && method != "" && !hasID {
		params, _ := record["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}
		if t.opts.OnNotification != nil {
			t.opts.OnNotification(InnerNotification{Method: method, Params: params})
		}
		return
	}

	// Response: { id, result | error }
	if hasID && id != "" {
		t.mu.Lock()
		pending := t.pending[id]
		if pending == nil {
			t.lateResponses[id] = true
			if len(t.lateResponses) > 1000 {
				t.lateResponses = make(map[string]bool)
			}
			t.mu.Unlock()
			if t.opts.OnDiagnostic != nil {
				t.opts.OnDiagnostic(map[string]any{"kind": "late-response", "id": id})
			}
			return
		}
		delete(t.pending, id)
		t.mu.Unlock()

		if rawErr, exists := record["error"]; exists && rawErr != nil {
			em, _ := rawErr.(map[string]any)
			code := proxysdk.CodeInternalError
			if fc, ok := em["code"].(float64); ok {
				code = int(fc)
			}
			msg, _ := em["message"].(string)
			if msg == "" {
				msg = "inner error"
			}
			pending.ch <- innerReply{
				err: &InnerError{
					Code:    code,
					Message: proxysdk.RedactSensitiveText(msg),
					Data:    proxysdk.RedactSensitiveValue(em["data"]),
				},
			}
			return
		}
		pending.ch <- innerReply{result: record["result"]}
		return
	}

	if t.opts.OnDiagnostic != nil {
		t.opts.OnDiagnostic(map[string]any{"kind": "unroutable-envelope"})
	}
}

func (t *ZCodeTransport) handleReverseRequest(id, method string, params map[string]any) {
	t.mu.Lock()
	handler := t.reverseHandlers[method]
	t.mu.Unlock()

	if handler == nil {
		_ = t.writeEnvelope(map[string]any{
			"id": id,
			"error": InnerErrorShape{
				Code:    proxysdk.CodeMethodNotFound,
				Message: "Method not supported by client: " + method,
			},
		})
		return
	}
	ans := handler(params, id)
	if ans.Defer {
		return
	}
	if ans.Error != nil {
		_ = t.writeEnvelope(map[string]any{"id": id, "error": ans.Error})
		return
	}
	res := ans.Result
	if res == nil {
		res = map[string]any{}
	}
	_ = t.writeEnvelope(map[string]any{"id": id, "result": res})
}

func (t *ZCodeTransport) handleExit(sp *proxysdk.SupervisedProcess, waitErr error, ioDone chan struct{}) {
	var code *int
	var sig *string
	if waitErr == nil {
		c := 0
		code = &c
	} else {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			if st, ok := ee.Sys().(syscall.WaitStatus); ok && st.Signaled() {
				s := st.Signal().String()
				sig = &s
			} else {
				c := ee.ExitCode()
				code = &c
			}
		} else {
			c := -1
			code = &c
		}
	}

	tail := t.StderrTail()
	codeText := "none"
	if code != nil {
		codeText = fmt.Sprintf("%d", *code)
	}
	sigText := "none"
	if sig != nil {
		sigText = *sig
	}
	msg := fmt.Sprintf("ZCode app-server exited (code %s, signal %s)", codeText, sigText)
	if tail != "" {
		msg += ": " + tail
	} else {
		msg += "."
	}
	data := map[string]any{
		"reason":   "app_server_exited",
		"exitCode": code,
		"signal":   sig,
	}
	if tail != "" {
		data["stderrTail"] = tail
	}
	exitErr := &InnerError{
		Code:    proxysdk.CodeInternalError,
		Message: proxysdk.RedactSensitiveText(msg),
		Data:    data,
	}

	if t.opts.ExitFence != nil {
		t.opts.ExitFence.Lock()
		defer t.opts.ExitFence.Unlock()
	}

	t.mu.Lock()
	// Only process exit for the current process generation.
	if t.proc != sp {
		t.mu.Unlock()
		if ioDone != nil {
			close(ioDone)
		}
		return
	}
	gen := t.generation
	t.exited = true
	t.exitCode = code
	t.exitSignal = sig
	if t.writerStop != nil {
		close(t.writerStop)
		t.writerStop = nil
	}
	t.writeCh = nil
	pendingMap := t.pending
	t.pending = make(map[string]*innerPending)
	t.mu.Unlock()

	if ioDone != nil {
		close(ioDone)
	}

	for _, p := range pendingMap {
		p.ch <- innerReply{err: exitErr}
	}
	if t.opts.OnExitGen != nil {
		t.opts.OnExitGen(gen, code, sig)
	}
	if t.opts.OnExit != nil {
		t.opts.OnExit(code, sig)
	}
}

func (t *ZCodeTransport) invalidateAmbiguousGeneration(sp *proxysdk.SupervisedProcess) {
	if t.opts.ExitFence != nil {
		t.opts.ExitFence.Lock()
	}
	t.mu.Lock()
	if t.proc == sp {
		t.exited = true
		if t.writerStop != nil {
			close(t.writerStop)
			t.writerStop = nil
		}
		t.writeCh = nil
	}
	t.mu.Unlock()
	if t.opts.ExitFence != nil {
		t.opts.ExitFence.Unlock()
	}
	if sp != nil {
		go func() {
			_ = sp.Stop(time.Second)
		}()
	}
}

func (t *ZCodeTransport) writeEnvelopeCtx(ctx context.Context, env map[string]any, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return &InnerError{Code: proxysdk.CodeInternalError, Message: "app-server stdin write cancelled."}
	}
	t.mu.Lock()
	sp := t.proc
	exited := t.exited
	wch := t.writeCh
	wstop := t.writerStop
	t.mu.Unlock()
	if sp == nil || exited || sp.Stdin == nil || wch == nil {
		return staleRuntime()
	}
	frame, err := proxysdk.MarshalCompactJSON(env)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	done := make(chan error, 1)
	req := &innerWriteReq{
		data:     append(frame, '\n'),
		ctx:      ctx,
		deadline: deadline,
		done:     done,
	}
	select {
	case wch <- req:
	case <-wstop:
		return staleRuntime()
	case <-timer.C:
		return &InnerError{Code: proxysdk.CodeInternalError, Message: "app-server stdin write timed out."}
	case <-ctx.Done():
		return &InnerError{Code: proxysdk.CodeInternalError, Message: "app-server stdin write cancelled."}
	}
	select {
	case werr := <-done:
		if errors.Is(werr, syscall.EPIPE) || errors.Is(werr, os.ErrClosed) || errors.Is(werr, io.ErrClosedPipe) {
			return staleRuntime()
		}
		if werr != nil {
			return &InnerError{Code: proxysdk.CodeInternalError, Message: werr.Error()}
		}
		return nil
	case <-timer.C:
		if !req.state.CompareAndSwap(writeStatePending, writeStateCancelled) {
			t.invalidateAmbiguousGeneration(sp)
		}
		return &InnerError{Code: proxysdk.CodeInternalError, Message: "app-server stdin write timed out."}
	case <-ctx.Done():
		if !req.state.CompareAndSwap(writeStatePending, writeStateCancelled) {
			t.invalidateAmbiguousGeneration(sp)
		}
		return &InnerError{Code: proxysdk.CodeInternalError, Message: "app-server stdin write cancelled."}
	}
}

func (t *ZCodeTransport) writeEnvelope(env map[string]any) error {
	return t.writeEnvelopeCtx(context.Background(), env, 5*time.Second)
}

// RespondToServer answers a deferred server reverse request by its transport id.
func (t *ZCodeTransport) RespondToServer(serverRequestID string, result any, errObj *InnerErrorShape) error {
	if errObj != nil {
		return t.writeEnvelope(map[string]any{"id": serverRequestID, "error": errObj})
	}
	if result == nil {
		result = map[string]any{}
	}
	return t.writeEnvelope(map[string]any{"id": serverRequestID, "result": result})
}

func staleRuntime() error {
	return &ServiceError{DomainCode: string(proxysdk.DomainSessionStale), Message: "ZCode app-server has exited. Reconnect the session."}
}

// Request sends one ZCode Protocol v1 request (omitting "jsonrpc") and awaits its reply.
func (t *ZCodeTransport) Request(ctx context.Context, method string, params map[string]any, timeout time.Duration) (any, error) {
	if timeout <= 0 {
		timeout = t.opts.RequestTimeout
	}
	if params == nil {
		params = map[string]any{}
	}

	t.mu.Lock()
	if t.exited || t.proc == nil {
		t.mu.Unlock()
		return nil, staleRuntime()
	}
	select {
	case <-t.proc.Done():
		t.mu.Unlock()
		return nil, staleRuntime()
	default:
	}
	t.nextID++
	id := fmt.Sprintf("g%d", t.nextID)
	p := &innerPending{ch: make(chan innerReply, 1)}
	t.pending[id] = p
	t.mu.Unlock()

	if err := t.writeEnvelopeCtx(ctx, map[string]any{"id": id, "method": method, "params": params}, timeout); err != nil {
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case rep := <-p.ch:
		// A completed write may already have delivered a prompt. Never
		// retry an ambiguous send. Settings can safely be reapplied.
		if rep.err != nil && (method == "session/setMode" || method == "session/setModel") && t.IsProcessDead() {
			return nil, staleRuntime()
		}
		return rep.result, rep.err
	case <-timer.C:
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, &InnerError{
			Code:    proxysdk.CodeInternalError,
			Message: fmt.Sprintf("Inner request %s timed out after %dms.", method, timeout.Milliseconds()),
		}
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, &InnerError{
			Code:    proxysdk.CodeInternalError,
			Message: fmt.Sprintf("Inner request %s cancelled.", method),
		}
	}
}
