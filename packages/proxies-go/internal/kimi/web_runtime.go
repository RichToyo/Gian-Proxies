package kimi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// APIError models a non-zero business error envelope from `kimi web`.
type APIError struct {
	Code       int
	Message    string
	HTTPStatus int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("Kimi server error %d (HTTP %d): %s", e.Code, e.HTTPStatus, e.Message)
}

// ToDomainError maps Kimi server business codes to canonical gian.proxy DomainErrors.
func (e *APIError) ToDomainError() *proxysdk.DomainError {
	details := map[string]any{"nativeCode": e.Code}
	if e.HTTPStatus > 0 {
		details["httpStatus"] = e.HTTPStatus
	}
	switch e.Code {
	case 40001, 40002, 40409, 41301:
		return proxysdk.NewDomainError(proxysdk.DomainConfigValueInvalid, e.Message, false, details)
	case 40401:
		return proxysdk.NewDomainError(proxysdk.DomainSessionNotFound, e.Message, false, details)
	case 40931, 40901:
		return proxysdk.NewDomainError(proxysdk.DomainSessionBusy, e.Message, false, details)
	case 40402:
		return proxysdk.NewDomainError(proxysdk.DomainTurnNotFound, e.Message, false, details)
	case 40404, 40405, 40902, 40909, 41001, 41002:
		return proxysdk.NewDomainError(proxysdk.DomainInteractionNotFound, e.Message, false, details)
	case 40932, 40927:
		return proxysdk.NewDomainError(proxysdk.DomainConflict, e.Message, false, details)
	case 40110, 40111, 40112, 40113:
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeAuthRequired, e.Message, false, details)
	case 40926:
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeError, e.Message, true, details)
	default:
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeError, e.Message, false, details)
	}
}

var dismissPathRe = regexp.MustCompile(`^/api/v1/sessions/[^/]+/questions/[^/:]+:dismiss$`)

// WebEndpoint holds the loopback HTTP origin and bearer token for `kimi web`.
type WebEndpoint struct {
	BaseURL string
	Token   string
}

// ParseReadyLine parses the single JSON ready line emitted by `kimi web --json`.
func ParseReadyLine(line string) (WebEndpoint, error) {
	var raw struct {
		Origin string `json:"origin"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return WebEndpoint{}, errors.New("Kimi server ready line is not JSON.")
	}
	if raw.Origin == "" || raw.Token == "" {
		return WebEndpoint{}, errors.New("Kimi server ready line has no origin or token.")
	}
	u, err := url.Parse(raw.Origin)
	if err != nil || u.Scheme != "http" {
		return WebEndpoint{}, errors.New("Kimi server ready line names a non-loopback origin.")
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return WebEndpoint{}, errors.New("Kimi server ready line names a non-loopback origin.")
	}
	return WebEndpoint{BaseURL: fmt.Sprintf("%s://%s", u.Scheme, u.Host), Token: raw.Token}, nil
}

// WebRuntime supervises `kimi web --json` + loopback HTTP REST + `/api/v1/ws`.
type WebRuntime struct {
	kimiBin        string
	env            []string
	getenv         func(string) string
	onFrame        func(frame map[string]any)
	onDisconnected func()
	onDown         func()
	httpCli        *http.Client

	mu           sync.Mutex
	proc         *proxysdk.SupervisedProcess
	endpoint     *WebEndpoint
	ws           *wsClient
	subs         map[string]bool
	subWait      map[string]chan int
	reqSeq       atomic.Int64
	stopped      bool
	starting     chan struct{}
	cancelStart  context.CancelFunc
	reconnecting chan struct{}
}

// NewWebRuntime creates a lazily started Kimi web supervisor.
func NewWebRuntime(
	kimiBin string,
	env []string,
	getenv func(string) string,
	onFrame func(map[string]any),
	onDisconnected func(),
	onDown func(),
) *WebRuntime {
	return &WebRuntime{
		kimiBin:        kimiBin,
		env:            env,
		getenv:         getenv,
		onFrame:        onFrame,
		onDisconnected: onDisconnected,
		onDown:         onDown,
		httpCli: &http.Client{
			Transport: &http.Transport{DisableKeepAlives: true},
			// Only the original loopback server may receive authenticated requests.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		subs:    make(map[string]bool),
		subWait: make(map[string]chan int),
	}
}

// EnsureStarted verifies kimi version, spawns `kimi web --json`, checks healthz,
// and opens the `/api/v1/ws` conversation feed.
func (r *WebRuntime) EnsureStarted(ctx context.Context) error {
	for {
		r.mu.Lock()
		if r.stopped {
			r.mu.Unlock()
			return proxysdk.ErrSessionClosed("The proxy service is shutting down.")
		}
		if r.endpoint != nil && r.ws != nil && r.reconnecting == nil {
			r.mu.Unlock()
			return nil
		}
		wait := r.starting
		if wait == nil {
			wait = r.reconnecting
		}
		if wait == nil {
			startCtx, cancel := context.WithCancel(ctx)
			r.starting = make(chan struct{})
			r.cancelStart = cancel
			r.mu.Unlock()
			err := r.startOnce(startCtx)
			cancel()
			r.mu.Lock()
			close(r.starting)
			r.starting, r.cancelStart = nil, nil
			r.mu.Unlock()
			return err
		}
		r.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *WebRuntime) startOnce(ctx context.Context) error {
	// Verify binary version before spawning `kimi web`.
	vRes, err := proxysdk.RunBoundedCommand(ctx, r.kimiBin, []string{"--version"}, "", ChildEnv(r.env, r.getenv), 8*time.Second, 64*1024)
	if err != nil {
		return proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to run kimi --version: %v", err), true)
	}
	ver := ParseKimiVersion(vRes.Stdout + "\n" + vRes.Stderr)
	if ver == "" {
		return proxysdk.ErrRuntimeUnavailable("Kimi Runtime did not report a version.", true)
	}
	if err := AssertSupportedVersion(ver); err != nil {
		return err
	}

	// Reclaim any orphaned `kimi web` servers or dead lock files left behind by
	// a previously killed Proxy before spawning a new server.
	_ = ReclaimOrphanedKimiServers(ResolveKimiCodeHome(r.getenv), OrphanReclaimOptions{
		KeepPIDs: r.keepPIDs(),
	})

	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: r.kimiBin,
		Args:   []string{"web", "--json", "--no-open", "--port", "0", "--host", "127.0.0.1", "--log-level", "silent"},
		Env:    ChildEnv(r.env, r.getenv),
		Stdin:  false,
		Stdout: true,
	})
	if err != nil {
		return proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to spawn kimi web: %v", err), true)
	}
	published := false
	defer func() {
		if !published {
			_ = sp.Stop(2 * time.Second)
			sp.CloseOutput()
		}
	}()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		fr := proxysdk.NewFrameReader(sp.Stdout, 1024*1024)
		line, rerr := fr.ReadLine()
		if rerr != nil {
			errCh <- rerr
			return
		}
		readyCh <- line
		_, _ = io.Copy(io.Discard, sp.Stdout)
	}()

	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var readyLine string
	select {
	case readyLine = <-readyCh:
	case rerr := <-errCh:
		return proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("kimi web exited during startup: %v", rerr), true)
	case <-startCtx.Done():
		return proxysdk.ErrRuntimeUnavailable("kimi web did not report ready within timeout.", true)
	}

	ep, err := ParseReadyLine(readyLine)
	if err != nil {
		return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
	}

	if !r.checkHealthz(ctx, ep) {
		return proxysdk.ErrRuntimeUnavailable("Kimi server is not healthy after ready line.", true)
	}

	wsURL := strings.Replace(ep.BaseURL, "http://", "ws://", 1) + "/api/v1/ws"
	ws, err := dialWSContext(ctx, wsURL, map[string]string{"Authorization": "Bearer " + ep.Token}, 15*time.Second)
	if err != nil {
		return proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to connect Kimi WebSocket: %v", err), true)
	}

	r.mu.Lock()
	if r.stopped || ctx.Err() != nil {
		r.mu.Unlock()
		_ = ws.conn.Close()
		return proxysdk.ErrCancelled("Kimi web startup cancelled.")
	}
	published = true
	r.proc = sp
	r.endpoint = &ep
	r.ws = ws
	r.mu.Unlock()

	go r.wsReadLoop(ws, sp)
	return nil
}

func (r *WebRuntime) wsReadLoop(ws *wsClient, sp *proxysdk.SupervisedProcess) {
	for {
		text, err := ws.ReadText()
		if err != nil {
			_ = ws.conn.Close()
			r.mu.Lock()
			if r.ws != ws || r.stopped {
				r.mu.Unlock()
				return
			}
			r.ws = nil
			// Only one reader owns retries, even if a replacement socket
			// fails while its subscriptions are still being restored.
			owner := r.reconnecting == nil
			if owner {
				r.reconnecting = make(chan struct{})
			}
			ep := r.endpoint
			var trackedSubs []string
			for sid := range r.subs {
				trackedSubs = append(trackedSubs, sid)
			}
			waiters := r.subWait
			r.subWait = make(map[string]chan int)
			r.mu.Unlock()
			for _, ch := range waiters {
				ch <- -1
			}
			if !owner {
				return
			}
			if r.onDisconnected != nil {
				r.onDisconnected()
			}
			// If the supervised kimi web process is still alive, attempt bounded
			// WS reconnection and restore all tracked session subscriptions.
			select {
			case <-sp.Done():
			default:
				if ep != nil && r.reconnectAndResubscribe(sp, *ep, trackedSubs) {
					return
				}
			}

			r.mu.Lock()
			notify := r.proc == sp && !r.stopped
			if notify {
				r.endpoint = nil
				r.proc = nil
				r.ws = nil
			}
			close(r.reconnecting)
			r.reconnecting = nil
			r.mu.Unlock()
			_ = sp.Stop(2 * time.Second)
			sp.CloseOutput()
			if notify && r.onDown != nil {
				r.onDown()
			}
			return
		}
		var frame map[string]any
		if json.Unmarshal([]byte(text), &frame) != nil {
			continue
		}
		ft, _ := frame["type"].(string)
		switch ft {
		case "ping":
			_ = ws.SendText(`{"type":"pong"}`)
		case "response":
			reqID, _ := frame["request_id"].(string)
			code := 0
			if f, ok := frame["code"].(float64); ok {
				code = int(f)
			}
			r.mu.Lock()
			ch := r.subWait[reqID]
			delete(r.subWait, reqID)
			r.mu.Unlock()
			if ch != nil {
				ch <- code
			}
		default:
			if r.onFrame != nil {
				r.onFrame(frame)
			}
		}
	}
}

func (r *WebRuntime) reconnectAndResubscribe(sp *proxysdk.SupervisedProcess, ep WebEndpoint, trackedSubs []string) bool {
	wsURL := strings.Replace(ep.BaseURL, "http://", "ws://", 1) + "/api/v1/ws"
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 150 * time.Millisecond)
		}
		r.mu.Lock()
		stopped := r.stopped || r.proc != sp
		r.mu.Unlock()
		if stopped {
			return false
		}
		select {
		case <-sp.Done():
			return false
		default:
		}
		newWS, err := dialWS(wsURL, map[string]string{"Authorization": "Bearer " + ep.Token}, 5*time.Second)
		if err != nil {
			continue
		}
		r.mu.Lock()
		if r.stopped || r.proc != sp {
			r.mu.Unlock()
			_ = newWS.Close()
			return false
		}
		r.ws = newWS
		r.mu.Unlock()

		go r.wsReadLoop(newWS, sp)

		// Restore every active session subscription so Kimi pushes fresh `turns` snapshots.
		resubOK := true
		for _, sid := range trackedSubs {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := r.sendSubscribe(ctx, newWS, sid)
			cancel()
			if err != nil {
				resubOK = false
				break
			}
		}
		r.mu.Lock()
		if resubOK && r.ws == newWS {
			close(r.reconnecting)
			r.reconnecting = nil
			r.mu.Unlock()
			return true
		}
		if r.ws == newWS {
			r.ws = nil
		}
		r.mu.Unlock()
		_ = newWS.Close()
	}
	return false
}

// Subscribe subscribes the WebSocket feed to a native Kimi session ID.
func (r *WebRuntime) Subscribe(ctx context.Context, nativeSessionID string) error {
	if err := r.EnsureStarted(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	ws := r.ws
	r.mu.Unlock()
	if ws == nil {
		return proxysdk.ErrRuntimeUnavailable("Kimi WebSocket is not connected.", true)
	}
	if err := r.sendSubscribe(ctx, ws, nativeSessionID); err != nil {
		return err
	}
	r.mu.Lock()
	r.subs[nativeSessionID] = true
	r.mu.Unlock()
	return nil
}

func (r *WebRuntime) sendSubscribe(ctx context.Context, ws *wsClient, nativeSessionID string) error {
	reqID := fmt.Sprintf("sub-%d", r.reqSeq.Add(1))
	ch := make(chan int, 1)

	r.mu.Lock()
	if r.ws != ws || r.stopped {
		r.mu.Unlock()
		return proxysdk.ErrRuntimeUnavailable("Kimi WebSocket is not connected.", true)
	}
	r.subWait[reqID] = ch
	r.mu.Unlock()

	payload, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"type":       "subscribe",
		"request_id": reqID,
		"session_id": nativeSessionID,
	})
	if err := ws.SendText(string(payload)); err != nil {
		r.mu.Lock()
		delete(r.subWait, reqID)
		r.mu.Unlock()
		return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
	}

	subCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case code := <-ch:
		if code != 0 {
			return proxysdk.ErrRuntimeError(fmt.Sprintf("Kimi subscribe rejected (code=%d).", code), true)
		}
		return nil
	case <-subCtx.Done():
		r.mu.Lock()
		delete(r.subWait, reqID)
		r.mu.Unlock()
		return proxysdk.ErrRuntimeError("Kimi subscribe timed out.", true)
	}
}

// Unsubscribe sends a best-effort unsubscribe frame and removes tracking.
func (r *WebRuntime) Unsubscribe(nativeSessionID string) {
	r.mu.Lock()
	delete(r.subs, nativeSessionID)
	ws := r.ws
	r.mu.Unlock()
	if ws == nil {
		return
	}
	reqID := fmt.Sprintf("unsub-%d", r.reqSeq.Add(1))
	payload, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"type":       "unsubscribe",
		"request_id": reqID,
		"session_id": nativeSessionID,
	})
	_ = ws.SendText(string(payload))
}

func (r *WebRuntime) checkHealthz(ctx context.Context, ep WebEndpoint) bool {
	data, err := r.requestWithEndpoint(ctx, ep, http.MethodGet, "/api/v1/healthz", nil, nil, 2*time.Second)
	if err != nil {
		return false
	}
	var m struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal(data, &m) == nil && m.OK
}

// Request sends an authenticated REST request to `kimi web` and unwraps its `{code, msg, data}` envelope.
func (r *WebRuntime) Request(ctx context.Context, method, path string, query map[string]string, body any, timeout time.Duration) (json.RawMessage, error) {
	if err := r.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	r.mu.Lock()
	ep := r.endpoint
	r.mu.Unlock()
	if ep == nil {
		return nil, proxysdk.ErrRuntimeUnavailable("Kimi server is not running.", true)
	}
	return r.requestWithEndpoint(ctx, *ep, method, path, query, body, timeout)
}

func (r *WebRuntime) requestWithEndpoint(
	ctx context.Context,
	ep WebEndpoint,
	method, path string,
	query map[string]string,
	body any,
	timeout time.Duration,
) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullURL := ep.BaseURL + path
	if len(query) > 0 {
		q := url.Values{}
		for k, v := range query {
			q.Set(k, v)
		}
		sep := "?"
		if strings.Contains(fullURL, "?") {
			sep = "&"
		}
		fullURL += sep + q.Encode()
	}

	var bodyReader io.Reader
	if body != nil {
		raw, err := proxysdk.MarshalCompactJSON(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := r.httpCli.Do(req)
	if err != nil {
		return nil, proxysdk.ErrRuntimeError(fmt.Sprintf("Kimi server request %s %s failed: %v", method, path, err), true)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, proxysdk.NewDomainError(proxysdk.DomainRuntimeError, "Kimi server rate limited the request.", true,
			map[string]any{"httpStatus": resp.StatusCode})
	}

	const maxResponse = 32 * 1024 * 1024
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, proxysdk.ErrRuntimeError(err.Error(), true)
	}
	if len(rawResp) > maxResponse {
		return nil, proxysdk.ErrRuntimeError("Kimi server response exceeds 32 MiB.", false)
	}
	var env struct {
		Code *int            `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rawResp, &env); err != nil || env.Code == nil {
		return nil, (&APIError{
			Code:       -1,
			Message:    fmt.Sprintf("Kimi server returned a non-envelope response (HTTP %d).", resp.StatusCode),
			HTTPStatus: resp.StatusCode,
		}).ToDomainError()
	}

	// kap-server 2.1.1 reports successful :dismiss with code 40909 + {dismissed: true}
	dismissed := resp.StatusCode >= 200 && resp.StatusCode < 300 && method == http.MethodPost &&
		dismissPathRe.MatchString(path) && *env.Code == 40909
	if (resp.StatusCode < 200 || resp.StatusCode >= 300) && *env.Code == 0 {
		return nil, proxysdk.ErrRuntimeError(fmt.Sprintf("Kimi server returned HTTP %d.", resp.StatusCode), resp.StatusCode >= 500)
	}
	if *env.Code != 0 && !dismissed {
		return nil, (&APIError{
			Code:       *env.Code,
			Message:    env.Msg,
			HTTPStatus: resp.StatusCode,
		}).ToDomainError()
	}
	return env.Data, nil
}

// Stop shuts down `kimi web` cleanly via `/api/v1/shutdown` and PGID reap.
func (r *WebRuntime) Stop() error {
	r.mu.Lock()
	r.stopped = true
	starting, cancel := r.starting, r.cancelStart
	waiters := r.subWait
	r.subWait = make(map[string]chan int)
	ep := r.endpoint
	ws := r.ws
	sp := r.proc
	r.endpoint = nil
	r.ws = nil
	r.proc = nil
	r.mu.Unlock()

	if cancel != nil {
		cancel()
		<-starting
	}
	for _, ch := range waiters {
		ch <- -1
	}
	if ws != nil {
		_ = ws.Close()
	}
	if ep != nil {
		_, _ = r.requestWithEndpoint(context.Background(), *ep, http.MethodPost, "/api/v1/shutdown", nil, map[string]any{}, 3*time.Second)
	}
	if sp != nil {
		defer sp.CloseOutput()
		return sp.Stop(3 * time.Second)
	}
	return nil
}

const (
	kimiWebClientDisplayName = "Kimi Code Web"
	kimiServerCommandName    = "kimi-code"
	orphanStopGrace          = 3 * time.Second
)

// OrphanReclaimOptions customizes orphan `kimi web` server / stale lock reclamation.
type OrphanReclaimOptions struct {
	NativeSessionIDs []string
	KeepPIDs         []int
	Hostname         string
	StopGrace        time.Duration
	IsAlive          func(pid int) bool
	ParentAndCommand func(pid int) (ppid int, command string, ok bool)
	Kill             func(pid int, sig syscall.Signal) error
}

type kimiLockHolder struct {
	pid      int
	lockPath string
}

func defaultProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func defaultParentAndCommand(pid int) (int, string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, "", false
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) < 2 {
		return 0, "", false
	}
	ppid, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, "", false
	}
	cmd := filepath.Base(strings.Join(fields[1:], " "))
	return ppid, cmd, true
}

func defaultProcessKill(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

func scanKimiWebLockHolders(kimiHome string, nativeSessionIDs []string, host string) []kimiLockHolder {
	if kimiHome == "" {
		return nil
	}
	lockDir := filepath.Join(kimiHome, "locks", "sessions")
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		return nil
	}
	var wanted map[string]bool
	if len(nativeSessionIDs) > 0 {
		wanted = make(map[string]bool, len(nativeSessionIDs))
		for _, id := range nativeSessionIDs {
			if id != "" {
				wanted[id+".lock"] = true
			}
		}
	}
	var holders []kimiLockHolder
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".lock") {
			continue
		}
		if wanted != nil && !wanted[name] {
			continue
		}
		lockPath := filepath.Join(lockDir, name)
		raw, err := os.ReadFile(lockPath)
		if err != nil {
			continue
		}
		var lock struct {
			ClientDisplayName string  `json:"clientDisplayName"`
			Hostname          string  `json:"hostname"`
			PID               float64 `json:"pid"`
		}
		if json.Unmarshal(raw, &lock) != nil {
			continue
		}
		if lock.ClientDisplayName != kimiWebClientDisplayName || lock.Hostname != host {
			continue
		}
		pid := int(lock.PID)
		if float64(pid) != lock.PID || pid <= 1 {
			continue
		}
		holders = append(holders, kimiLockHolder{pid: pid, lockPath: lockPath})
	}
	return holders
}

// ReclaimOrphanedKimiServers removes stale Kimi Code Web session lock files owned
// by dead PIDs and stops leftover orphaned `kimi-code` servers (re-parented to
// PID 1) that still hold session locks in `kimiHome`. Returns the list of PIDs
// reclaimed (either dead lock owners cleaned up or orphaned servers stopped).
func ReclaimOrphanedKimiServers(kimiHome string, opts OrphanReclaimOptions) []int {
	if runtime.GOOS == "windows" {
		return nil
	}
	host := opts.Hostname
	if host == "" {
		host, _ = os.Hostname()
	}
	isAlive := opts.IsAlive
	if isAlive == nil {
		isAlive = defaultProcessAlive
	}
	parentAndCmd := opts.ParentAndCommand
	if parentAndCmd == nil {
		parentAndCmd = defaultParentAndCommand
	}
	killFn := opts.Kill
	if killFn == nil {
		killFn = defaultProcessKill
	}
	grace := opts.StopGrace
	if grace <= 0 {
		grace = orphanStopGrace
	}
	keep := make(map[int]bool, len(opts.KeepPIDs)+1)
	keep[os.Getpid()] = true
	for _, pid := range opts.KeepPIDs {
		if pid > 0 {
			keep[pid] = true
		}
	}

	holders := scanKimiWebLockHolders(kimiHome, opts.NativeSessionIDs, host)
	if len(holders) == 0 {
		return nil
	}

	// Group lock files by PID while preserving order.
	var pidOrder []int
	locksByPID := make(map[int][]string)
	for _, h := range holders {
		if keep[h.pid] {
			continue
		}
		if _, seen := locksByPID[h.pid]; !seen {
			pidOrder = append(pidOrder, h.pid)
		}
		locksByPID[h.pid] = append(locksByPID[h.pid], h.lockPath)
	}

	var reclaimed []int
	for _, pid := range pidOrder {
		if !isAlive(pid) {
			// Dead lock owner: remove stale lock file(s) so Kimi can acquire the session.
			removed := false
			for _, lp := range locksByPID[pid] {
				if os.Remove(lp) == nil {
					removed = true
				}
			}
			if removed {
				reclaimed = append(reclaimed, pid)
			}
			continue
		}
		ppid, cmd, ok := parentAndCmd(pid)
		if !ok || ppid != 1 || filepath.Base(cmd) != kimiServerCommandName {
			continue
		}
		if err := killFn(pid, syscall.SIGTERM); err != nil {
			continue
		}
		deadline := time.Now().Add(grace)
		for isAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		if isAlive(pid) {
			_ = killFn(pid, syscall.SIGKILL)
		}
		for _, lp := range locksByPID[pid] {
			_ = os.Remove(lp)
		}
		reclaimed = append(reclaimed, pid)
	}
	return reclaimed
}

// ServerPID returns the PID of the currently supervised `kimi web` process, or 0.
func (r *WebRuntime) ServerPID() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.proc == nil {
		return 0
	}
	return r.proc.PID()
}

func (r *WebRuntime) keepPIDs() []int {
	pid := r.ServerPID()
	if pid <= 0 {
		return nil
	}
	return []int{pid}
}

// ReclaimSessionLock attempts to reclaim an orphaned server or dead lock file
// holding `nativeSessionID` while keeping this runtime's own `kimi web` process.
func (r *WebRuntime) ReclaimSessionLock(nativeSessionID string) []int {
	if nativeSessionID == "" {
		return nil
	}
	return ReclaimOrphanedKimiServers(ResolveKimiCodeHome(r.getenv), OrphanReclaimOptions{
		NativeSessionIDs: []string{nativeSessionID},
		KeepPIDs:         r.keepPIDs(),
	})
}
