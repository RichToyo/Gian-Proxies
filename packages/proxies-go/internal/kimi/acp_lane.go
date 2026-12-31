package kimi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// ACPLaneUnavailable explains why web-lane-only operations are refused when hostServices MCP is active.
	ACPLaneUnavailable = "Not available in a Kimi conversation that uses Gian tools."

	maxHostServices    = 8
	maxHostHeaders     = 16
	maxHostURLLength   = 2048
	maxInlineImageSize = 8 * 1024 * 1024
)

var (
	kimiMCPServerNameRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,62}[A-Za-z0-9])?$`)
	httpHeaderNameRe    = regexp.MustCompile(`^[!#$%&'*+.^_` + "`" + `|~0-9A-Za-z-]+$`)
	mcpStatusLineRe     = regexp.MustCompile(`^- (\S+) \([a-z-]+\): ([a-z-]+), (\d+) tools?(?:\s+\S\s+(.*))?$`)
)

// ACPHTTPServer models an admitted Streamable HTTP MCP descriptor for Kimi ACP.
type ACPHTTPServer struct {
	Type    string          `json:"type"`
	Name    string          `json:"name"`
	URL     string          `json:"url"`
	Headers []ACPHTTPHeader `json:"headers"`
}

// ACPHTTPHeader is one HTTP header on an ACP HTTP MCP server.
type ACPHTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// AdmitHostServices validates gian.proxy hostServices for Kimi's ACP lane.
func AdmitHostServices(services []proxysdk.HostServiceDescriptor) ([]ACPHTTPServer, error) {
	if len(services) == 0 {
		return nil, nil
	}
	if len(services) > maxHostServices {
		return nil, &proxysdk.WireRequestError{
			Code:    proxysdk.CodeInvalidParams,
			Message: fmt.Sprintf("At most %d host services can be attached to one Kimi session.", maxHostServices),
		}
	}
	seen := make(map[string]bool)
	out := make([]ACPHTTPServer, 0, len(services))
	for _, svc := range services {
		if svc.ID == "" || svc.Protocol != "mcp" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Each host service needs an id and protocol \"mcp\"."}
		}
		if svc.Transport.Type != "streamable-http" {
			return nil, proxysdk.ErrCapabilityNotSupported(fmt.Sprintf("Host service %q: only Streamable HTTP MCP can be attached to Kimi.", svc.ID))
		}
		if !kimiMCPServerNameRe.MatchString(svc.ID) || strings.Contains(svc.ID, "__") || seen[svc.ID] {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host service id %q is not a usable, unique Kimi MCP server name.", svc.ID)}
		}
		if svc.Transport.URL == "" || len(svc.Transport.URL) > maxHostURLLength {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host service %s: invalid transport.url.", svc.ID)}
		}
		u, err := url.Parse(svc.Transport.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host service %s: transport.url must be an absolute HTTP(S) URL without credentials.", svc.ID)}
		}
		if len(svc.Transport.Headers) > maxHostHeaders {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host service %s: too many headers.", svc.ID)}
		}
		hdrs := make([]ACPHTTPHeader, 0, len(svc.Transport.Headers))
		for k, v := range svc.Transport.Headers {
			if !httpHeaderNameRe.MatchString(k) || strings.ContainsAny(v, "\r\n\x00") {
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host service %s: invalid HTTP header %q.", svc.ID, k)}
			}
			hdrs = append(hdrs, ACPHTTPHeader{Name: k, Value: v})
		}
		seen[svc.ID] = true
		out = append(out, ACPHTTPServer{
			Type:    "http",
			Name:    svc.ID,
			URL:     svc.Transport.URL,
			Headers: hdrs,
		})
	}
	return out, nil
}

type mcpServerStatus struct {
	Status string
	Tools  int
	Error  string
}

// ParseMCPStatus parses the `/mcp` text report returned by `kimi acp`.
func ParseMCPStatus(text string) map[string]mcpServerStatus {
	out := make(map[string]mcpServerStatus)
	for _, line := range strings.Split(text, "\n") {
		m := mcpStatusLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) < 4 {
			continue
		}
		n, _ := strconv.Atoi(m[3])
		errMsg := ""
		if len(m) >= 5 {
			errMsg = strings.TrimSpace(m[4])
		}
		out[m[1]] = mcpServerStatus{Status: m[2], Tools: n, Error: errMsg}
	}
	return out
}

type acpPendingPerm struct {
	interactionID string
	optionByAct   map[string]string // actionId -> optionId
	replyCh       chan acp.PermissionResponse
	publishing    bool
	published     bool
	pubDone       chan struct{}
	resolved      bool
	resolvedEmit  bool
	cancelOutcome string
}

// acpEarly is a part of a turn that came before turn.started was out: an
// update of the CLI, or an approval.
type acpEarly struct {
	update map[string]any
	scope  proxysdk.TurnScope
	intID  string
	data   proxysdk.InteractionRequestedData
}

type acpTurn struct {
	turnID          string
	sourceTurnID    string
	contentOpen     map[string]string
	contentText     map[string]string
	contentJSONLen  map[string]int
	contentSeg      map[string]int
	activityOpen    map[string]string
	perms           map[string]*acpPendingPerm
	early           []acpEarly // in the order it came; only while publishingStart
	cancelled       bool
	finished        bool
	publishingStart bool
	publishingResp  int
	deferredSet     bool
	deferredReason  string
	deferredErr     *proxysdk.DomainError
}

func hasPendingPermLocked(turn *acpTurn) bool {
	if turn == nil {
		return false
	}
	for _, perm := range turn.perms {
		if !perm.resolved {
			return true
		}
	}
	return false
}

// dropEarlyLocked lets go of all that waited for a turn that never started.
func (turn *acpTurn) dropEarlyLocked() {
	turn.early = nil
	for _, perm := range turn.perms {
		perm.resolved = true
		select {
		case perm.replyCh <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	}
}

type acpProbeKey struct {
	client   *acp.Client
	gen      int64
	nativeID string
}

type acpSession struct {
	toolProfile       proxysdk.ToolProfile
	id                string
	nativeSessionID   string
	streamID          string
	cwd               string
	createFingerprint string
	credHash          string
	servers           []ACPHTTPServer
	client            *acp.Client
	clientGen         int64
	stale             bool
	staleReason       string
	state             string
	model             string
	thinking          string
	mode              string
	configOptions     []acp.ConfigOption
	createdAt         string
	updatedAt         string
	turn              *acpTurn
	steers            [][]map[string]any
	terminalBusy      int
	terminalDone      chan struct{}
}

func isKimiModelOpt(o acp.ConfigOption) bool {
	return o.ID == "model" || o.Category == "model"
}

func isKimiThinkingOpt(o acp.ConfigOption) bool {
	return o.ID == "thinking" || o.Category == "thought_level" || o.Category == "thinking" || o.Category == "reasoning_effort"
}

func isKimiModeOpt(o acp.ConfigOption) bool {
	return o.ID == "mode" || o.Category == "mode"
}

// applyKimiConfigOptionsLocked adopts updated ACP configOptions (and optional
// modes.currentModeId) returned by session/new, session/resume, or
// session/set_config_option. Returns true when configOptions were present.
func applyKimiConfigOptionsLocked(s *acpSession, raw json.RawMessage) bool {
	if s == nil || len(raw) == 0 {
		return false
	}
	var resp struct {
		ConfigOptions []acp.ConfigOption `json:"configOptions"`
		Modes         *struct {
			CurrentModeID string `json:"currentModeId"`
		} `json:"modes"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return false
	}
	modeFromModes := false
	if resp.Modes != nil && resp.Modes.CurrentModeID != "" {
		s.mode = resp.Modes.CurrentModeID
		modeFromModes = true
	}
	if len(resp.ConfigOptions) == 0 {
		return false
	}
	cloned := make([]acp.ConfigOption, len(resp.ConfigOptions))
	copy(cloned, resp.ConfigOptions)
	s.configOptions = cloned

	var modelOpt, thinkingOpt, modeOpt *acp.ConfigOption
	for i := range cloned {
		switch {
		case isKimiModelOpt(cloned[i]):
			modelOpt = &cloned[i]
		case isKimiThinkingOpt(cloned[i]):
			thinkingOpt = &cloned[i]
		case isKimiModeOpt(cloned[i]):
			modeOpt = &cloned[i]
		}
	}
	if modelOpt != nil {
		if cur, ok := modelOpt.CurrentValue.(string); ok && cur != "" {
			s.model = cur
		}
	}
	if thinkingOpt != nil {
		cur, _ := thinkingOpt.CurrentValue.(string)
		s.thinking = cur
	} else if modelOpt != nil {
		// Destination model's returned configOptions explicitly omit thinking.
		s.thinking = ""
	}
	if !modeFromModes && modeOpt != nil {
		if cur, ok := modeOpt.CurrentValue.(string); ok && cur != "" {
			s.mode = cur
		}
	}
	return true
}

func kimiThinkingOptionLocked(s *acpSession) (*acp.ConfigOption, bool) {
	if s == nil || len(s.configOptions) == 0 {
		return nil, false
	}
	var thinkingOpt *acp.ConfigOption
	hasModelOpt := false
	for i := range s.configOptions {
		if isKimiModelOpt(s.configOptions[i]) {
			hasModelOpt = true
		} else if isKimiThinkingOpt(s.configOptions[i]) {
			thinkingOpt = &s.configOptions[i]
		}
	}
	return thinkingOpt, hasModelOpt
}

func kimiOptionContainsValue(raw json.RawMessage, value string) (bool, bool) {
	if len(raw) == 0 {
		return false, false
	}
	var items []map[string]any
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return false, false
	}
	hasChoices := false
	check := func(m map[string]any) bool {
		v, _ := m["value"].(string)
		if v == "" {
			v, _ = m["id"].(string)
		}
		if v == "" {
			return false
		}
		hasChoices = true
		return v == value
	}
	for _, it := range items {
		if nested, ok := it["options"].([]any); ok {
			for _, sub := range nested {
				if sm, ok := sub.(map[string]any); ok && check(sm) {
					return true, true
				}
			}
			continue
		}
		if check(it) {
			return true, true
		}
	}
	return hasChoices, false
}

func acpServersCredentialHash(servers []ACPHTTPServer) string {
	type normServer struct {
		Name    string      `json:"name"`
		URL     string      `json:"url"`
		Headers [][2]string `json:"headers"`
	}
	norm := make([]normServer, 0, len(servers))
	for _, s := range servers {
		hdrs := make([][2]string, 0, len(s.Headers))
		for _, h := range s.Headers {
			hdrs = append(hdrs, [2]string{strings.ToLower(h.Name), h.Value})
		}
		sort.Slice(hdrs, func(i, j int) bool {
			if hdrs[i][0] != hdrs[j][0] {
				return hdrs[i][0] < hdrs[j][0]
			}
			return hdrs[i][1] < hdrs[j][1]
		})
		norm = append(norm, normServer{Name: s.Name, URL: s.URL, Headers: hdrs})
	}
	b, _ := json.Marshal(norm)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ACPLane manages Kimi sessions carrying Gian `hostServices` over `kimi acp`
// using the shared `internal/acp` stdio client.
type ACPLane struct {
	kimiBin       string
	clientVersion string
	env           []string
	getenv        func(string) string
	notifier      *proxysdk.Notifier
	orderedSink   *eventorder.OrderedStreamSink
	attachTimeout time.Duration

	laneCtx    context.Context
	laneCancel context.CancelFunc

	mu               sync.Mutex
	client           *acp.Client
	clients          map[*acp.Client]struct{}
	starting         chan struct{}
	stopped          bool
	sessions         map[string]*acpSession
	byNative         map[string]*acpSession
	nativeReserved   map[string]string // nativeSessionID -> hostSessionID
	nativeClosing    map[string]bool   // nativeSessionID awaiting native session/close ack
	nativeCloseDirty map[string]bool   // nativeSessionID whose close failed on live gen
	probes           map[acpProbeKey]*strings.Builder
	permSeq          int64
}

// NewACPLane constructs the per-session MCP lane backed by `kimi acp`.
func NewACPLane(kimiBin, clientVersion string, env []string, getenv func(string) string, notifier *proxysdk.Notifier, orderedSink *eventorder.OrderedStreamSink) *ACPLane {
	laneCtx, laneCancel := context.WithCancel(context.Background())
	return &ACPLane{
		kimiBin:          kimiBin,
		clientVersion:    clientVersion,
		env:              env,
		getenv:           getenv,
		notifier:         notifier,
		orderedSink:      orderedSink,
		attachTimeout:    15 * time.Second,
		laneCtx:          laneCtx,
		laneCancel:       laneCancel,
		clients:          make(map[*acp.Client]struct{}),
		sessions:         make(map[string]*acpSession),
		byNative:         make(map[string]*acpSession),
		nativeReserved:   make(map[string]string),
		nativeClosing:    make(map[string]bool),
		nativeCloseDirty: make(map[string]bool),
		probes:           make(map[acpProbeKey]*strings.Builder),
	}
}

func (l *ACPLane) Has(sessionID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.sessions[sessionID]
	return ok
}

// ensureClient coalesces concurrent cold starts (P1-1) so only one ACP child
// spawns per lane, cancels startup (including kimi --version) on Stop() (P2-1),
// and tracks every spawned client for clean Stop() teardown.
func (l *ACPLane) ensureClient(ctx context.Context) (*acp.Client, int64, error) {
	for {
		l.mu.Lock()
		if l.stopped {
			l.mu.Unlock()
			return nil, 0, proxysdk.ErrSessionClosed("The Kimi ACP lane is shutting down.")
		}
		if cli := l.client; cli != nil {
			if gen := cli.ActiveGeneration(); gen > 0 {
				l.mu.Unlock()
				return cli, gen, nil
			}
		}
		if l.starting != nil {
			ch := l.starting
			l.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			case <-l.laneCtx.Done():
				return nil, 0, proxysdk.ErrSessionClosed("The Kimi ACP lane is shutting down.")
			}
		}
		ch := make(chan struct{})
		l.starting = ch
		l.mu.Unlock()

		// P2-1: Bind the entire cold-start sequence (including `kimi --version`) to l.laneCtx
		// AND caller ctx so Stop() cancels and reaps any in-flight probe before returning.
		startCtx, cancelStart := context.WithCancel(l.laneCtx)
		stopLink := context.AfterFunc(ctx, cancelStart)
		owner, gen, err := l.startSingleClient(startCtx)
		stopLink()
		cancelStart()

		l.mu.Lock()
		stoppedNow := l.stopped
		if err == nil && !stoppedNow {
			l.client = owner
		}
		l.mu.Unlock()

		if stoppedNow && owner != nil {
			_ = owner.Stop()
			l.mu.Lock()
			delete(l.clients, owner)
			l.mu.Unlock()
		}

		// Close `ch` AFTER cleanup/reap so Stop() waiting on `<-ch` observes zero live child processes.
		l.mu.Lock()
		l.starting = nil
		close(ch)
		l.mu.Unlock()

		if stoppedNow {
			return nil, 0, proxysdk.ErrSessionClosed("The Kimi ACP lane is shutting down.")
		}
		return owner, gen, err
	}
}

func (l *ACPLane) startSingleClient(ctx context.Context) (*acp.Client, int64, error) {
	vRes, err := proxysdk.RunBoundedCommand(ctx, l.kimiBin, []string{"--version"}, "", ChildEnv(l.env, l.getenv), 8*time.Second, 64*1024)
	if err != nil {
		return nil, 0, proxysdk.ErrRuntimeUnavailable(fmt.Sprintf("failed to run kimi --version: %v", err), true)
	}
	ver := ParseKimiVersion(vRes.Stdout + "\n" + vRes.Stderr)
	if ver == "" {
		return nil, 0, proxysdk.ErrRuntimeUnavailable("Kimi Runtime did not report a version.", true)
	}
	if err := AssertSupportedVersion(ver); err != nil {
		return nil, 0, err
	}

	var owner *acp.Client
	owner = acp.NewClient(acp.ClientOptions{
		BinaryPath: l.kimiBin,
		Args:       []string{"acp"},
		Env:        ChildEnv(l.env, l.getenv),
		ClientInfo: acp.ClientInfo{Name: "gian-kimi-proxy", Title: "Gian Kimi Proxy", Version: l.clientVersion},
		OnSessionUpdate: func(n acp.SessionNotification) {
			l.onSessionUpdate(owner, n)
		},
		PermissionHandler: func(req acp.PermissionRequest) acp.PermissionResponse {
			return l.onPermissionRequest(owner, req)
		},
		OnRuntimeStopped: func(err error, tail string) {
			l.onRuntimeStopped(owner, err, tail)
		},
	})

	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return nil, 0, proxysdk.ErrSessionClosed("The Kimi ACP lane is shutting down.")
	}
	l.clients[owner] = struct{}{}
	l.mu.Unlock()

	initResp, err := owner.EnsureStarted(ctx)
	if err != nil {
		_ = owner.Stop()
		l.mu.Lock()
		delete(l.clients, owner)
		l.mu.Unlock()
		return nil, 0, err
	}
	if !hasRequiredKimiACPCapabilities(initResp) {
		_ = owner.Stop()
		l.mu.Lock()
		delete(l.clients, owner)
		l.mu.Unlock()
		return nil, 0, proxysdk.ErrCapabilityNotSupported(
			"This Kimi Code build cannot attach Gian tools: its ACP server does not accept per-session HTTP MCP servers with resumable sessions.",
		)
	}
	gen := owner.ActiveGeneration()
	if gen <= 0 {
		_ = owner.Stop()
		l.mu.Lock()
		delete(l.clients, owner)
		l.mu.Unlock()
		return nil, 0, proxysdk.ErrRuntimeUnavailable("Kimi ACP runtime stopped during initialization.", true)
	}
	return owner, gen, nil
}

func acpCapabilityPresent(v any) bool {
	if v == nil {
		return false
	}
	switch typed := v.(type) {
	case bool:
		return typed
	case map[string]any:
		return typed != nil
	default:
		return false
	}
}

func hasRequiredKimiACPCapabilities(initResp *acp.InitializeResponse) bool {
	if initResp == nil || initResp.ProtocolVersion != acp.ProtocolVersion {
		return false
	}
	caps := initResp.AgentCapabilities
	if caps == nil || caps.MCPCapabilities == nil || !caps.MCPCapabilities.HTTP {
		return false
	}
	if caps.SessionCapabilities == nil {
		return false
	}
	return acpCapabilityPresent(caps.SessionCapabilities.Resume) &&
		acpCapabilityPresent(caps.SessionCapabilities.Close)
}

func (l *ACPLane) isLiveSessionLocked(s *acpSession) bool {
	return s != nil && !s.stale && s.client != nil && s.clientGen > 0 && s.client.ActiveGeneration() == s.clientGen
}

func (l *ACPLane) reserveNativeLocked(nativeID, hostSessionID string) error {
	if nativeID == "" {
		return nil
	}
	// P1-2: Reject attachment while a prior session/close is still in flight or failed ambiguously.
	if l.nativeClosing[nativeID] {
		return proxysdk.ErrConflict(fmt.Sprintf("Native session %q is currently closing.", nativeID))
	}
	if l.nativeCloseDirty[nativeID] {
		return proxysdk.ErrConflict(fmt.Sprintf("Native session %q did not close cleanly on this runtime.", nativeID))
	}
	if holder, reserved := l.nativeReserved[nativeID]; reserved && holder != hostSessionID {
		return proxysdk.ErrConflict(fmt.Sprintf("Native session %q is already being attached by another session.", nativeID))
	}
	if existing := l.byNative[nativeID]; existing != nil && existing.id != hostSessionID && l.isLiveSessionLocked(existing) {
		return proxysdk.ErrConflict(fmt.Sprintf("Native session %q is already attached by another session.", nativeID))
	}
	l.nativeReserved[nativeID] = hostSessionID
	return nil
}

func (l *ACPLane) activeClientLocked(s *acpSession) (*acp.Client, int64, error) {
	if !l.isLiveSessionLocked(s) {
		s.stale = true
		if s.staleReason == "" {
			s.staleReason = "The Kimi ACP session attachment is stale; re-attach with a fresh verified session."
		}
		s.state = "stale"
		s.client = nil
		s.clientGen = 0
		if l.byNative[s.nativeSessionID] == s {
			delete(l.byNative, s.nativeSessionID)
		}
		return nil, 0, proxysdk.ErrSessionStale(s.staleReason)
	}
	return s.client, s.clientGen, nil
}

func (l *ACPLane) CreateSession(ctx context.Context, sessionID, cwd, nativeSessionID string, servers []ACPHTTPServer, createFP string, profile proxysdk.ToolProfile) (proxysdk.Session, error) {
	// P1-D & P0-1: Check fingerprint idempotency AND reserve exclusive native-session
	// ownership atomically BEFORE spawning/resuming/probing.
	reservedNative := ""
	releaseReservation := func() {
		if reservedNative == "" {
			return
		}
		l.mu.Lock()
		if l.nativeReserved[reservedNative] == sessionID {
			delete(l.nativeReserved, reservedNative)
		}
		l.mu.Unlock()
		reservedNative = ""
	}
	defer releaseReservation()

	credHash := acpServersCredentialHash(servers)
	effectiveNativeID := nativeSessionID
	var oldCli *acp.Client
	var oldCliGen int64
	var oldNativeID string
	var hadActiveTurn bool
	var cancelPermChs []chan acp.PermissionResponse
	rebind := false

	l.mu.Lock()
	if existing, ok := l.sessions[sessionID]; ok {
		if existing.createFingerprint != createFP {
			l.mu.Unlock()
			return proxysdk.Session{}, proxysdk.ErrConflict("Session reused with different parameters.")
		}
		if nativeSessionID != "" && nativeSessionID != existing.nativeSessionID {
			l.mu.Unlock()
			return proxysdk.Session{}, proxysdk.ErrConflict("Session id names a different native session.")
		}
		live := l.isLiveSessionLocked(existing)
		activeTurn := existing.turn != nil && !existing.turn.finished
		if live && existing.credHash == credHash && !activeTurn {
			snap := l.snapshot(existing)
			l.mu.Unlock()
			return snap, nil
		}
		// Rebind path: rotated hostServices credentials, stuck active turn, or stale attachment.
		// Abandon any active turn silently (Host dropped the old stream) and reopen with fresh servers.
		rebind = true
		effectiveNativeID = existing.nativeSessionID
		oldNativeID = existing.nativeSessionID
		if live {
			oldCli = existing.client
			oldCliGen = existing.clientGen
		}
		if activeTurn {
			hadActiveTurn = true
			existing.turn.cancelled = true
			existing.turn.finished = true
			for _, perm := range existing.turn.perms {
				if !perm.resolved {
					perm.resolved = true
					perm.resolvedEmit = true
					if perm.replyCh != nil {
						cancelPermChs = append(cancelPermChs, perm.replyCh)
					}
				}
			}
			existing.turn = nil
			existing.steers = nil
		}
		// Reserve the native session ID while reopening so another session cannot race in.
		if effectiveNativeID != "" {
			if err := l.reserveNativeLocked(effectiveNativeID, sessionID); err != nil {
				l.mu.Unlock()
				return proxysdk.Session{}, err
			}
			reservedNative = effectiveNativeID
		}
	} else if effectiveNativeID != "" {
		if err := l.reserveNativeLocked(effectiveNativeID, sessionID); err != nil {
			l.mu.Unlock()
			return proxysdk.Session{}, err
		}
		reservedNative = effectiveNativeID
	}
	l.mu.Unlock()

	for _, ch := range cancelPermChs {
		select {
		case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	}
	if rebind && oldCli != nil && oldCliGen > 0 && oldNativeID != "" {
		if hadActiveTurn {
			_ = oldCli.NotifyOnGeneration(oldCliGen, "session/cancel", map[string]any{"sessionId": oldNativeID})
		}
		// Close the previous native attachment so Kimi drops the old MCP credentials before reopening.
		_, _ = oldCli.CallOnGeneration(ctx, oldCliGen, "session/close", map[string]any{"sessionId": oldNativeID}, 5*time.Second)
	}

	cli, cliGen, err := l.ensureClient(ctx)
	if err != nil {
		if rebind {
			l.mu.Lock()
			if existing, ok := l.sessions[sessionID]; ok {
				existing.stale = true
				existing.state = "stale"
			}
			l.mu.Unlock()
		}
		return proxysdk.Session{}, err
	}

	var nativeID string
	var rawResp json.RawMessage
	if effectiveNativeID != "" {
		rawResp, err = cli.CallOnGeneration(ctx, cliGen, "session/resume", map[string]any{
			"sessionId":  effectiveNativeID,
			"cwd":        cwd,
			"mcpServers": servers,
		}, 15*time.Second)
		if err != nil {
			if rebind {
				l.mu.Lock()
				if existing, ok := l.sessions[sessionID]; ok {
					existing.stale = true
					existing.state = "stale"
				}
				l.mu.Unlock()
			}
			return proxysdk.Session{}, mapACPError(err, true)
		}
		nativeID = effectiveNativeID
	} else {
		rawResp, err = cli.CallOnGeneration(ctx, cliGen, "session/new", map[string]any{
			"cwd":        cwd,
			"mcpServers": servers,
		}, 15*time.Second)
		if err != nil {
			return proxysdk.Session{}, mapACPError(err, false)
		}
		var newRes struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(rawResp, &newRes)
		if newRes.SessionID == "" {
			return proxysdk.Session{}, proxysdk.ErrRuntimeError("Kimi ACP session/new returned no session id.", true)
		}
		nativeID = newRes.SessionID
		// P0-1 & P1-1: Reserve the newly created native ID before probing or registering.
		// NEVER send session/close if the ID is already owned/reserved by another attachment!
		l.mu.Lock()
		if rerr := l.reserveNativeLocked(nativeID, sessionID); rerr != nil {
			l.mu.Unlock()
			return proxysdk.Session{}, rerr
		}
		reservedNative = nativeID
		l.mu.Unlock()
	}

	// Verify every admitted MCP server is connected with tools via `/mcp`.
	if err := l.verifyMCPAttached(ctx, cli, cliGen, nativeID, servers); err != nil {
		if _, closeErr := cli.CallOnGeneration(ctx, cliGen, "session/close", map[string]any{"sessionId": nativeID}, 5*time.Second); closeErr != nil && !errors.Is(closeErr, acp.ErrGenerationRetired) && cli.ActiveGeneration() == cliGen {
			l.mu.Lock()
			l.nativeCloseDirty[nativeID] = true
			l.mu.Unlock()
		}
		if effectiveNativeID == "" {
			_, _ = cli.CallOnGeneration(ctx, cliGen, "session/delete", map[string]any{"sessionId": nativeID}, 5*time.Second)
		}
		if rebind {
			l.mu.Lock()
			if existing, ok := l.sessions[sessionID]; ok {
				existing.stale = true
				existing.state = "stale"
			}
			l.mu.Unlock()
		}
		return proxysdk.Session{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	sess := &acpSession{
		toolProfile:       profile,
		id:                sessionID,
		nativeSessionID:   nativeID,
		streamID:          "stream-" + proxysdk.NewUUID(),
		cwd:               cwd,
		createFingerprint: createFP,
		credHash:          credHash,
		servers:           servers,
		client:            cli,
		clientGen:         cliGen,
		state:             "idle",
		createdAt:         now,
		updatedAt:         now,
	}
	applyKimiConfigOptionsLocked(sess, rawResp)

	l.mu.Lock()
	if existing, ok := l.sessions[sessionID]; ok {
		if existing.createFingerprint != createFP {
			shouldClose := existing.nativeSessionID != nativeID
			if other := l.byNative[nativeID]; other != nil && other.id != sessionID && l.isLiveSessionLocked(other) {
				shouldClose = false
			}
			l.mu.Unlock()
			if shouldClose {
				_, _ = cli.CallOnGeneration(context.Background(), cliGen, "session/close", map[string]any{"sessionId": nativeID}, 5*time.Second)
			}
			return proxysdk.Session{}, proxysdk.ErrConflict("Session reused with different parameters.")
		}
		if !rebind && l.isLiveSessionLocked(existing) && existing.credHash == credHash && (existing.turn == nil || existing.turn.finished) {
			snap := l.snapshot(existing)
			shouldClose := existing.nativeSessionID != nativeID
			if other := l.byNative[nativeID]; other != nil && other.id != sessionID && l.isLiveSessionLocked(other) {
				shouldClose = false
			}
			l.mu.Unlock()
			if shouldClose {
				_, _ = cli.CallOnGeneration(context.Background(), cliGen, "session/close", map[string]any{"sessionId": nativeID}, 5*time.Second)
			}
			return snap, nil
		}
		sess.createdAt = existing.createdAt
		if existing.nativeSessionID != "" && existing.nativeSessionID != nativeID && l.byNative[existing.nativeSessionID] == existing {
			delete(l.byNative, existing.nativeSessionID)
		}
	}
	if other := l.byNative[nativeID]; other != nil && other.id != sessionID && l.isLiveSessionLocked(other) {
		l.mu.Unlock()
		// P1-1: Never close a native ID owned by an incumbent live session!
		return proxysdk.Session{}, proxysdk.ErrConflict(fmt.Sprintf("Native session %q is already attached by another session.", nativeID))
	}
	l.sessions[sessionID] = sess
	l.byNative[nativeID] = sess
	if l.nativeReserved[nativeID] == sessionID {
		delete(l.nativeReserved, nativeID)
		reservedNative = ""
	}
	snap := l.snapshot(sess)
	l.mu.Unlock()
	return snap, nil
}

func (l *ACPLane) verifyMCPAttached(ctx context.Context, cli *acp.Client, cliGen int64, nativeID string, servers []ACPHTTPServer) error {
	deadline := time.Now().Add(l.attachTimeout)
	pkey := acpProbeKey{client: cli, gen: cliGen, nativeID: nativeID}
	for {
		buf := &strings.Builder{}
		l.mu.Lock()
		l.probes[pkey] = buf
		l.mu.Unlock()

		_, err := cli.CallOnGeneration(ctx, cliGen, "session/prompt", map[string]any{
			"sessionId": nativeID,
			"prompt":    []map[string]any{{"type": "text", "text": "/mcp"}},
		}, 15*time.Second)

		l.mu.Lock()
		delete(l.probes, pkey)
		report := buf.String()
		l.mu.Unlock()

		if err != nil {
			return mapACPError(err, false)
		}

		statuses := ParseMCPStatus(report)
		var problems []string
		allPending := true
		for _, srv := range servers {
			st, ok := statuses[srv.Name]
			if ok && st.Status == "connected" && st.Tools > 0 {
				continue
			}
			pending := !ok || st.Status == "pending" || (st.Status == "connected" && st.Tools == 0)
			if !pending {
				allPending = false
			}
			if !ok {
				problems = append(problems, srv.Name+" was not reported")
			} else {
				problems = append(problems, fmt.Sprintf("%s is %s with %d tools", srv.Name, st.Status, st.Tools))
			}
		}
		if len(problems) == 0 {
			return nil
		}
		if !allPending || time.Now().After(deadline) {
			return proxysdk.ErrRuntimeError("Kimi could not attach the Gian tools: "+strings.Join(problems, "; ")+".", true)
		}
		select {
		case <-ctx.Done():
			return proxysdk.ErrCancelled("MCP attachment verification cancelled.")
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (l *ACPLane) Describe(sessionID string) (proxysdk.Session, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.sessions[sessionID]
	if !ok {
		return proxysdk.Session{}, proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	return l.snapshot(s), nil
}

func (l *ACPLane) beginTerminalPubLocked(s *acpSession) {
	s.terminalBusy++
	if s.terminalDone == nil {
		s.terminalDone = make(chan struct{})
	}
}

func (l *ACPLane) endTerminalPub(s *acpSession) {
	l.mu.Lock()
	s.terminalBusy--
	if s.terminalBusy <= 0 {
		s.terminalBusy = 0
		if s.terminalDone != nil {
			close(s.terminalDone)
			s.terminalDone = nil
		}
	}
	l.mu.Unlock()
}

func (l *ACPLane) CloseSession(ctx context.Context, sessionID, streamID string) (string, error) {
	var (
		cli      *acp.Client
		cliGen   int64
		nativeID string
		wasLive  bool
		closedID string
	)
	for {
		l.mu.Lock()
		s, ok := l.sessions[sessionID]
		if !ok {
			l.mu.Unlock()
			return "", proxysdk.ErrSessionNotFound("Session is not attached.")
		}
		if s.streamID != streamID {
			l.mu.Unlock()
			return "", proxysdk.ErrSessionStale("Stream is no longer active.")
		}
		if s.turn != nil && !s.turn.finished {
			l.mu.Unlock()
			return "", proxysdk.ErrSessionBusy("Cannot close while a turn is active.", false)
		}
		// P1-4: Fence session.close through active terminal publication before removing session.
		if s.terminalBusy > 0 && s.terminalDone != nil {
			doneCh := s.terminalDone
			l.mu.Unlock()
			select {
			case <-doneCh:
				continue
			case <-ctx.Done():
				return "", proxysdk.ErrCancelled("Session close cancelled while draining terminal notifications.")
			}
		}
		cli = s.client
		cliGen = s.clientGen
		nativeID = s.nativeSessionID
		closedID = s.streamID
		wasLive = l.isLiveSessionLocked(s)
		if l.sessions[sessionID] == s {
			delete(l.sessions, sessionID)
		}
		if l.byNative[nativeID] == s {
			delete(l.byNative, nativeID)
		}
		// P1-2: Hold a closing reservation on nativeID until the native session/close RPC
		// settles so concurrent reattachment cannot race ahead of the close acknowledgement.
		if wasLive && nativeID != "" {
			l.nativeClosing[nativeID] = true
		}
		l.mu.Unlock()
		break
	}

	if wasLive && nativeID != "" {
		_, closeErr := cli.CallOnGeneration(ctx, cliGen, "session/close", map[string]any{"sessionId": nativeID}, 5*time.Second)
		l.mu.Lock()
		delete(l.nativeClosing, nativeID)
		if closeErr != nil && !errors.Is(closeErr, acp.ErrGenerationRetired) && cli.ActiveGeneration() == cliGen {
			// Ambiguous/failed close on a still-live runtime: mark dirty so nativeID
			// cannot be silently reused on this generation.
			l.nativeCloseDirty[nativeID] = true
			l.mu.Unlock()
			return closedID, mapACPError(closeErr, false)
		}
		l.mu.Unlock()
	}
	return closedID, nil
}

func (l *ACPLane) StartTurn(ctx context.Context, params proxysdk.TurnStartParams) error {
	blocks, err := buildACPPromptBlocks(params.Input)
	if err != nil {
		return err
	}
	l.mu.Lock()
	s, ok := l.sessions[params.SessionID]
	if !ok {
		l.mu.Unlock()
		return proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	if s.streamID != params.StreamID {
		l.mu.Unlock()
		return proxysdk.ErrSessionStale("Stream is no longer active.")
	}
	// P0-1: Require live, verified ACP client generation; NEVER auto-spawn an unattached child.
	cli, cliGen, cerr := l.activeClientLocked(s)
	if cerr != nil {
		l.mu.Unlock()
		return cerr
	}
	if s.turn != nil && !s.turn.finished {
		l.mu.Unlock()
		return proxysdk.ErrSessionBusy("A turn is already active.", true)
	}
	curModel := s.model
	nativeID := s.nativeSessionID
	l.mu.Unlock()

	// Apply turn config options on the exact attached ACP generation.
	if m, ok := params.Config["model"].(string); ok && m != "" && m != curModel {
		setRaw, cerr := cli.CallOnGeneration(ctx, cliGen, "session/set_config_option", map[string]any{
			"sessionId": nativeID, "configId": "model", "value": m,
		}, 15*time.Second)
		if cerr != nil {
			if errors.Is(cerr, acp.ErrGenerationRetired) {
				return proxysdk.ErrSessionStale("The Kimi ACP session generation is retired.")
			}
			return mapACPError(cerr, false)
		}
		l.mu.Lock()
		s.model = m
		if !applyKimiConfigOptionsLocked(s, setRaw) {
			// Model switch succeeded without returning updated configOptions;
			// clear cached thinking state so subsequent checks do not skip on
			// stale pre-switch model defaults.
			s.thinking = ""
			s.configOptions = nil
		}
		l.mu.Unlock()
	}
	if th, ok := params.Config["thinking"].(string); ok && th != "" {
		l.mu.Lock()
		curThinking := s.thinking
		thinkingOpt, hasModelOpt := kimiThinkingOptionLocked(s)
		activeModel := s.model
		l.mu.Unlock()
		if hasModelOpt && thinkingOpt == nil {
			return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("The current Kimi model %s does not offer a thinking level.", activeModel))
		}
		thinkingID := "thinking"
		if thinkingOpt != nil {
			if thinkingOpt.ID != "" {
				thinkingID = thinkingOpt.ID
			}
			if hasChoices, allowed := kimiOptionContainsValue(thinkingOpt.Options, th); hasChoices && !allowed {
				return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown Kimi thinking level %q for model %s.", th, activeModel))
			}
		}
		if th != curThinking {
			setRaw, cerr := cli.CallOnGeneration(ctx, cliGen, "session/set_config_option", map[string]any{
				"sessionId": nativeID, "configId": thinkingID, "value": th,
			}, 15*time.Second)
			if cerr != nil {
				if errors.Is(cerr, acp.ErrGenerationRetired) {
					return proxysdk.ErrSessionStale("The Kimi ACP session generation is retired.")
				}
				return mapACPError(cerr, false)
			}
			l.mu.Lock()
			s.thinking = th
			applyKimiConfigOptionsLocked(s, setRaw)
			l.mu.Unlock()
		}
	}
	am, _ := params.Config["approval_mode"].(string)
	if s.toolProfile == proxysdk.HostOnly {
		am = "manual"
	}
	if am != "" {
		modeMap := map[string]string{"manual": "default", "auto": "auto", "yolo": "yolo", "plan": "plan"}
		modeID, valid := modeMap[am]
		if !valid {
			return proxysdk.ErrConfigValueInvalid("Unknown approval mode " + am)
		}
		l.mu.Lock()
		curMode := s.mode
		l.mu.Unlock()
		if modeID != curMode {
			if _, cerr := cli.CallOnGeneration(ctx, cliGen, "session/set_mode", map[string]any{
				"sessionId": nativeID, "modeId": modeID,
			}, 15*time.Second); cerr != nil {
				if errors.Is(cerr, acp.ErrGenerationRetired) {
					return proxysdk.ErrSessionStale("The Kimi ACP session generation is retired.")
				}
				return mapACPError(cerr, false)
			}
			l.mu.Lock()
			s.mode = modeID
			l.mu.Unlock()
		}
	}

	turn := &acpTurn{
		turnID:          params.TurnID,
		sourceTurnID:    "gian-" + proxysdk.NewUUID(),
		contentOpen:     make(map[string]string),
		contentText:     make(map[string]string),
		activityOpen:    make(map[string]string),
		perms:           make(map[string]*acpPendingPerm),
		publishingStart: true,
	}

	l.mu.Lock()
	activeCli, activeGen, cerr := l.activeClientLocked(s)
	if cerr != nil || activeCli != cli || activeGen != cliGen {
		l.mu.Unlock()
		if cerr == nil {
			cerr = proxysdk.ErrSessionStale("The Kimi ACP session attachment changed.")
		}
		return cerr
	}
	s.turn = turn
	s.state = "running"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	l.mu.Unlock()

	outcomeCh, err := cli.DispatchLongOnGeneration(ctx, cliGen, "session/prompt", map[string]any{
		"sessionId": nativeID,
		"prompt":    blocks,
	})
	if err != nil {
		l.mu.Lock()
		turn.publishingStart = false
		turn.dropEarlyLocked()
		if s.turn == turn {
			s.turn = nil
			if errors.Is(err, acp.ErrGenerationRetired) {
				s.stale = true
				s.staleReason = "The Kimi ACP session generation is retired."
				s.client = nil
				s.clientGen = 0
				s.state = "stale"
				if l.byNative[s.nativeSessionID] == s {
					delete(l.byNative, s.nativeSessionID)
				}
			} else if s.stale {
				s.state = "stale"
			} else {
				s.state = "idle"
			}
		}
		l.mu.Unlock()
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.ErrSessionStale("The Kimi ACP session generation is retired.")
		}
		return mapACPError(err, false)
	}

	// P1-2 & P1-3: Fence TurnStarted + SessionUpdated(running) against both retirement/stale
	// AND early permission requests via turn.publishingStart so neither stale nor
	// waiting_interaction can ever be overwritten by a late session.updated(running).
	l.notifier.TurnStarted(scope)

	l.mu.Lock()
	canEmitRunning := s.turn == turn && !turn.finished && !turn.cancelled && !s.stale && !turn.deferredSet &&
		s.state == "running" && !hasPendingPermLocked(turn)
	l.mu.Unlock()
	if canEmitRunning {
		l.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:            "running",
			AvailableActions: acpAvailableActions(),
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		})
	}

	// Then all that came before it, in the order it came,
	// keeping turn.publishingStart = true until it is out so terminal/stale stays ordered last.
	for {
		l.mu.Lock()
		if len(turn.early) == 0 {
			turn.early = nil
			turn.publishingStart = false
			deferred := (turn.deferredSet || s.stale) && turn.publishingResp == 0
			defReason := turn.deferredReason
			defErr := turn.deferredErr
			if deferred && defErr == nil && s.stale {
				defErr = proxysdk.ErrRuntimeError("The Kimi ACP server exited while the turn was running.", true)
			}
			l.mu.Unlock()
			if deferred {
				l.finishTurn(s, turn, defReason, defErr)
				return nil
			}
			break
		}
		dp := turn.early[0]
		turn.early[0] = acpEarly{}
		turn.early = turn.early[1:]
		if dp.update != nil {
			l.mu.Unlock()
			l.publishTurnUpdate(s, turn, dp.update)
			continue
		}
		// R8-P1-1: Under the same lock, skip publishing
		// any permission that was already cancelled, resolved, or invalidated by turn
		// cancellation / deferred termination / runtime death.
		perm := turn.perms[dp.intID]
		if perm == nil || perm.resolved || turn.cancelled || turn.finished || turn.deferredSet || s.stale || s.turn != turn {
			var ch chan acp.PermissionResponse
			if perm != nil && !perm.resolved {
				perm.resolved = true
				ch = perm.replyCh
			}
			l.mu.Unlock()
			if ch != nil {
				select {
				case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
				default:
				}
			}
			continue
		}
		perm.publishing = true
		if perm.pubDone == nil {
			perm.pubDone = make(chan struct{})
		}
		pubDone := perm.pubDone
		l.mu.Unlock()

		// P1-1: Publish InteractionRequested while perm.publishing=true, perm.published=false
		// so concurrent interrupts defer interaction.resolved until strictly AFTER this returns.
		l.notifier.InteractionRequested(dp.scope, dp.data)
		l.mu.Lock()
		perm.publishing = false
		perm.published = true
		close(pubDone)
		emitDeferredCancel := perm.resolved && !perm.resolvedEmit
		cancelOutcome := perm.cancelOutcome
		if emitDeferredCancel {
			perm.resolvedEmit = true
			if cancelOutcome == "" {
				cancelOutcome = "cancelled"
			}
		}
		emitWaiting := !emitDeferredCancel && s.turn == turn && !turn.finished && !turn.cancelled && !s.stale && !turn.deferredSet &&
			s.state == "waiting_interaction" && hasPendingPermLocked(turn)
		l.mu.Unlock()
		if emitDeferredCancel {
			l.notifier.InteractionResolved(dp.scope, proxysdk.InteractionResolvedData{
				InteractionID: dp.intID,
				Outcome:       cancelOutcome,
			})
			// R11-P1-3: Wait until interaction.resolved is actually delivered to the
			// sink destination before releasing the native permission reply channel.
			l.orderedSink.WaitPublished(s.streamID)
			select {
			case perm.replyCh <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
			default:
			}
		} else if emitWaiting {
			l.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:            "waiting_interaction",
				AvailableActions: acpAvailableActions(),
				UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}

	go l.runPromptLoop(cli, cliGen, s, turn, outcomeCh)
	return nil
}

func (l *ACPLane) runPromptLoop(cli *acp.Client, cliGen int64, s *acpSession, turn *acpTurn, firstCh <-chan acp.CallOutcome) {
	ch := firstCh
	for {
		out := <-ch
		if out.Err != nil {
			mapped := mapACPError(out.Err, false)
			l.finishTurn(s, turn, "", mapped)
			return
		}
		var res struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal(out.Result, &res)
		if res.StopReason == "" {
			res.StopReason = "end_turn"
		}

		// Drain queued steers if end_turn; snapshot turn.cancelled under mutex (P1-C).
		l.mu.Lock()
		cancelled := turn.cancelled
		active := s.turn == turn && !turn.finished
		scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		var nextSteer []map[string]any
		if res.StopReason == "end_turn" && len(s.steers) > 0 && !cancelled {
			for _, st := range s.steers {
				nextSteer = append(nextSteer, st...)
			}
			s.steers = nil
		}
		l.mu.Unlock()

		if !active {
			return
		}
		if usage := proxysdk.PromptUsage(out.Result); usage != nil {
			l.notifier.TurnUsageUpdated(scope, proxysdk.UsageUpdatedData{Conversation: usage})
		}
		if len(nextSteer) > 0 {
			l.rotateOpenContentForSteer(s, turn)
			nextCh, err := cli.DispatchLongOnGeneration(context.Background(), cliGen, "session/prompt", map[string]any{
				"sessionId": s.nativeSessionID,
				"prompt":    nextSteer,
			})
			if err != nil {
				l.finishTurn(s, turn, "", mapACPError(err, false))
				return
			}
			ch = nextCh
			continue
		}
		l.finishTurn(s, turn, normalizeKimiACPStopReason(res.StopReason, cancelled), nil)
		return
	}
}

func normalizeKimiACPStopReason(raw string, cancelled bool) string {
	if cancelled {
		return "interrupted"
	}
	switch raw {
	case "", "end_turn", "completed":
		return "completed"
	case "cancelled", "interrupted":
		return "interrupted"
	case "max_tokens", "max_turn_requests", "limit_reached":
		return "limit_reached"
	case "refusal", "refused":
		return "refused"
	default:
		return "other"
	}
}

func kimiContentFormat(kind string) string {
	if kind == "text" {
		return "markdown"
	}
	return ""
}

func (l *ACPLane) finishTurn(s *acpSession, turn *acpTurn, stopReason string, domErr *proxysdk.DomainError) {
	l.mu.Lock()
	if s.turn != turn || turn.finished {
		l.mu.Unlock()
		return
	}
	// P1-2 & R8-P1-1/2: Defer terminal/stale publication while StartTurn or an
	// interaction notification is actively publishing so ordering stays causal.
	if turn.publishingStart || turn.publishingResp > 0 {
		if !(turn.deferredSet && turn.deferredErr != nil && domErr == nil) {
			turn.deferredSet = true
			turn.deferredReason = stopReason
			turn.deferredErr = domErr
		}
		l.mu.Unlock()
		return
	}
	turn.finished = true
	s.turn = nil
	s.steers = nil
	l.beginTerminalPubLocked(s)
	nextState := "idle"
	if s.stale {
		nextState = "stale"
	}
	s.state = nextState
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	openContent := turn.contentOpen
	openText := turn.contentText
	openAct := turn.activityOpen
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	var toResolve []string
	var cancelChs []chan acp.PermissionResponse
	for _, perm := range turn.perms {
		if !perm.resolved {
			perm.resolved = true
			cancelChs = append(cancelChs, perm.replyCh)
		}
		if perm.published && !perm.resolvedEmit {
			perm.resolvedEmit = true
			toResolve = append(toResolve, perm.interactionID)
		}
	}
	slices.Sort(toResolve)
	l.mu.Unlock()
	defer l.endTerminalPub(s)

	// R8-P1-1 & P1-2: Emit interaction.resolved strictly once for every published
	// interaction BEFORE releasing pending native permission callbacks or emitting
	// terminal turn.completed / turn.failed notifications.
	resOutcome := "cancelled"
	if domErr != nil {
		resOutcome = "runtime_ended"
	}
	for _, intID := range toResolve {
		l.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       resOutcome,
		})
	}
	// R11-P1-3: Wait until interaction.resolved has actually completed delivery
	// to the sink destination before releasing any native permission reply channel.
	if len(toResolve) > 0 {
		l.orderedSink.WaitPublished(s.streamID)
	}
	for _, ch := range cancelChs {
		select {
		case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	}

	for cid, kind := range openContent {
		l.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: cid, Kind: kind, Format: kimiContentFormat(kind), Content: openText[cid],
		})
	}
	actTerm := "cancelled"
	if domErr != nil {
		actTerm = "failed"
	}
	for aid, title := range openAct {
		l.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID:   aid,
			Kind:         "tool",
			Title:        title,
			Status:       actTerm,
			Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{"name": title}},
		})
	}
	if domErr != nil {
		l.notifier.TurnFailed(scope, proxysdk.RuntimeErrorData{
			DomainCode: domErr.Code, Message: domErr.Message, Retryable: domErr.Retryable, Details: domErr.Details,
		})
	} else {
		l.notifier.TurnCompleted(scope, stopReason)
	}
	l.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
		State:            nextState,
		AvailableActions: acpAvailableActions(),
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	})
	l.orderedSink.WaitPublished(s.streamID)
}

func (l *ACPLane) SteerTurn(params proxysdk.TurnSteerParams) error {
	blocks, err := buildACPPromptBlocks(params.Input)
	if err != nil {
		return err
	}
	l.mu.Lock()
	s, ok := l.sessions[params.SessionID]
	if !ok {
		l.mu.Unlock()
		return proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	if s.streamID != params.StreamID {
		l.mu.Unlock()
		return proxysdk.ErrSessionStale("Stream is no longer active.")
	}
	if s.turn == nil || s.turn.finished || s.turn.turnID != params.TurnID {
		l.mu.Unlock()
		return proxysdk.ErrTurnNotFound("No active turn to steer.")
	}
	turn := s.turn
	s.steers = append(s.steers, blocks)
	l.mu.Unlock()

	l.rotateOpenContentForSteer(s, turn)
	return nil
}

func (l *ACPLane) rotateOpenContentForSteer(s *acpSession, turn *acpTurn) {
	type closedSeg struct {
		cid  string
		kind string
		text string
	}
	var (
		toClose []closedSeg
		scope   proxysdk.TurnScope
	)
	l.mu.Lock()
	if s.turn != turn || turn.finished {
		l.mu.Unlock()
		return
	}
	scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	cids := make([]string, 0, len(turn.contentOpen))
	for cid := range turn.contentOpen {
		cids = append(cids, cid)
	}
	slices.Sort(cids)
	for _, cid := range cids {
		kind := turn.contentOpen[cid]
		text := turn.contentText[cid]
		delete(turn.contentOpen, cid)
		delete(turn.contentText, cid)
		delete(turn.contentJSONLen, cid)
		if turn.contentSeg == nil {
			turn.contentSeg = make(map[string]int)
		}
		baseCID := "msg-" + turn.turnID
		if kind == "reasoning" {
			baseCID = "thought-" + turn.turnID
		}
		turn.contentSeg[baseCID]++
		toClose = append(toClose, closedSeg{cid: cid, kind: kind, text: text})
	}
	l.mu.Unlock()

	for _, item := range toClose {
		l.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: item.cid, Kind: item.kind, Format: kimiContentFormat(item.kind), Content: item.text,
		})
	}
	if len(toClose) > 0 {
		l.orderedSink.WaitPublished(s.streamID)
	}
}

func (l *ACPLane) InterruptTurn(params proxysdk.TurnInterruptParams) error {
	l.mu.Lock()
	s, ok := l.sessions[params.SessionID]
	if !ok {
		l.mu.Unlock()
		return proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	if s.streamID != params.StreamID {
		l.mu.Unlock()
		return proxysdk.ErrSessionStale("Stream is no longer active.")
	}
	if s.turn == nil || s.turn.finished || s.turn.turnID != params.TurnID {
		l.mu.Unlock()
		return proxysdk.ErrTurnNotFound("Turn is not active.")
	}
	turn := s.turn
	turn.cancelled = true
	s.steers = nil
	turn.publishingResp++
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	var toResolve []string
	var cancelChs []chan acp.PermissionResponse
	for _, perm := range turn.perms {
		if perm.publishing && !perm.published {
			// P1-1 & R11-P1-3: Defer BOTH interaction.resolved and native reply release
			// to the in-flight request publisher so resolved never precedes requested
			// and callback release never precedes resolved delivery.
			if !perm.resolved {
				perm.resolved = true
			}
			perm.cancelOutcome = "cancelled"
			continue
		}
		if !perm.resolved {
			perm.resolved = true
			cancelChs = append(cancelChs, perm.replyCh)
		}
		if perm.published && !perm.resolvedEmit {
			perm.resolvedEmit = true
			toResolve = append(toResolve, perm.interactionID)
		}
	}
	slices.Sort(toResolve)
	if len(toResolve) > 0 && !s.stale && s.state == "waiting_interaction" {
		s.state = "running"
		s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	cli := s.client
	cliGen := s.clientGen
	nativeID := s.nativeSessionID
	l.mu.Unlock()

	// R8-P1-1: Resolve any already-published interactions strictly BEFORE unblocking
	// native permission callbacks or sending session/cancel.
	for _, intID := range toResolve {
		l.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       "cancelled",
		})
	}
	if len(toResolve) > 0 {
		l.orderedSink.WaitPublished(s.streamID)
	}

	l.mu.Lock()
	turn.publishingResp--
	deferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredSet && !turn.finished && s.turn == turn
	defReason := turn.deferredReason
	defErr := turn.deferredErr
	l.mu.Unlock()

	for _, ch := range cancelChs {
		select {
		case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	}
	if deferred {
		l.finishTurn(s, turn, defReason, defErr)
	}

	if cli == nil || cliGen <= 0 {
		return proxysdk.ErrSessionStale("The Kimi ACP server is not running.")
	}
	if err := cli.NotifyOnGeneration(cliGen, "session/cancel", map[string]any{"sessionId": nativeID}); err != nil {
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.ErrSessionStale("The Kimi ACP session generation is retired.")
		}
		return proxysdk.ErrRuntimeError(err.Error(), true)
	}
	return nil
}

func (l *ACPLane) RespondInteraction(params proxysdk.InteractionRespondParams) error {
	var (
		s           *acpSession
		turn        *acpTurn
		perm        *acpPendingPerm
		optID       string
		emitRunning bool
		scope       proxysdk.TurnScope
	)
	for {
		l.mu.Lock()
		var ok bool
		s, ok = l.sessions[params.SessionID]
		if !ok {
			l.mu.Unlock()
			return proxysdk.ErrSessionNotFound("Session is not attached.")
		}
		if s.streamID != params.StreamID {
			l.mu.Unlock()
			return proxysdk.ErrSessionStale("Stream is no longer active.")
		}
		turn = s.turn
		if turn == nil || turn.finished || turn.turnID != params.TurnID {
			l.mu.Unlock()
			return proxysdk.ErrInteractionNotFound("Interaction is not pending.")
		}
		perm, ok = turn.perms[params.InteractionID]
		if !ok || perm.resolved {
			l.mu.Unlock()
			return proxysdk.ErrInteractionNotFound("Interaction is not pending.")
		}
		if perm.publishing && !perm.published && perm.pubDone != nil {
			pubDone := perm.pubDone
			l.mu.Unlock()
			<-pubDone
			continue
		}
		if !perm.published {
			l.mu.Unlock()
			return proxysdk.ErrInteractionNotFound("Interaction is not pending.")
		}
		optID, ok = perm.optionByAct[params.ActionID]
		if !ok {
			l.mu.Unlock()
			return proxysdk.ErrInteractionActionNotFound("Action was not advertised.")
		}
		perm.resolved = true
		perm.resolvedEmit = true
		turn.publishingResp++
		// R8-P1-2: Keep waiting_interaction until ZERO pending permissions remain.
		remainingPending := hasPendingPermLocked(turn)
		emitRunning = !remainingPending && !turn.finished && !turn.cancelled && !s.stale && !turn.deferredSet
		if emitRunning {
			s.state = "running"
		} else if remainingPending && !s.stale {
			s.state = "waiting_interaction"
		}
		s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		l.mu.Unlock()
		break
	}

	// R8-P1-2: Emit interaction.resolved (and session.updated:running only when zero
	// pending permissions remain) strictly BEFORE releasing perm.replyCh so the native
	// callback cannot complete the turn ahead of these notifications.
	l.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
		InteractionID: params.InteractionID,
		Outcome:       "submitted",
		ActionID:      params.ActionID,
	})
	if emitRunning {
		l.mu.Lock()
		stillRunning := s.turn == turn && !turn.finished && !turn.cancelled && !s.stale && !turn.deferredSet &&
			s.state == "running" && !hasPendingPermLocked(turn)
		l.mu.Unlock()
		if stillRunning {
			l.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:            "running",
				AvailableActions: acpAvailableActions(),
				UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}

	l.orderedSink.WaitPublished(s.streamID)

	l.mu.Lock()
	turn.publishingResp--
	deferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredSet && !turn.finished && s.turn == turn
	defReason := turn.deferredReason
	defErr := turn.deferredErr
	l.mu.Unlock()

	select {
	case perm.replyCh <- acp.PermissionResponse{
		Outcome: map[string]any{"outcome": "selected", "optionId": optID},
	}:
	default:
	}
	if deferred {
		l.finishTurn(s, turn, defReason, defErr)
	}
	return nil
}

func (l *ACPLane) onSessionUpdate(owner *acp.Client, n acp.SessionNotification) {
	var upd map[string]any
	if json.Unmarshal(n.Update, &upd) != nil {
		return
	}
	kind, _ := upd["sessionUpdate"].(string)
	gen := owner.ActiveGeneration()

	l.mu.Lock()
	if gen > 0 {
		if probe, ok := l.probes[acpProbeKey{client: owner, gen: gen, nativeID: n.SessionID}]; ok {
			if kind == "agent_message_chunk" {
				if c, ok := upd["content"].(map[string]any); ok && c["type"] == "text" {
					if t, ok := c["text"].(string); ok {
						probe.WriteString(t)
					}
				}
			}
			l.mu.Unlock()
			return
		}
	}
	// P0-1: Route updates strictly to the session owned by exact (owner, gen, nativeID).
	s := l.byNative[n.SessionID]
	if s == nil || s.stale || s.client != owner || s.clientGen <= 0 || s.clientGen != gen || s.turn == nil || s.turn.finished {
		l.mu.Unlock()
		return
	}
	turn := s.turn
	if turn.publishingStart {
		turn.early = append(turn.early, acpEarly{update: upd})
		turn = nil
	}
	l.mu.Unlock()
	if turn != nil {
		l.publishTurnUpdate(s, turn, upd)
	}
}

// publishTurnUpdate sends what an update of the CLI says about its turn.
func (l *ACPLane) publishTurnUpdate(s *acpSession, turn *acpTurn, upd map[string]any) {
	kind, _ := upd["sessionUpdate"].(string)
	l.mu.Lock()
	if s.turn != turn || turn.finished {
		l.mu.Unlock()
		return
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}

	switch kind {
	case "agent_message_chunk", "agent_thought_chunk":
		c, _ := upd["content"].(map[string]any)
		text, _ := c["text"].(string)
		if text == "" {
			l.mu.Unlock()
			return
		}
		contentKind := "text"
		baseCID := "msg-" + turn.turnID
		if kind == "agent_thought_chunk" {
			contentKind = "reasoning"
			baseCID = "thought-" + turn.turnID
		}
		l.mu.Unlock()
		// P1-5: Segment accumulated content before content.delta / content.completed can
		// exceed proxysdk.MaxNDJSONLineBytes (16 MiB).
		for _, chunk := range eventorder.SplitContentForFrameBudget(text, eventorder.MaxContentFrameJSONBytes) {
			chunkJSON := eventorder.JsonEncodedStringLen(chunk)
			var (
				closeCID  string
				closeText string
				emitCID   string
			)
			l.mu.Lock()
			if s.turn != turn || turn.finished {
				l.mu.Unlock()
				return
			}
			if turn.contentSeg == nil {
				turn.contentSeg = make(map[string]int)
			}
			if turn.contentJSONLen == nil {
				turn.contentJSONLen = make(map[string]int)
			}
			seg := turn.contentSeg[baseCID]
			cid := fmt.Sprintf("kimi-acp:v2:%s|%d", eventorder.EncodeInjectiveIDPart(baseCID), seg+1)
			curJSON := turn.contentJSONLen[cid]
			if curJSON > 0 && curJSON+chunkJSON > eventorder.MaxContentFrameJSONBytes {
				closeCID = cid
				closeText = turn.contentText[cid]
				delete(turn.contentOpen, cid)
				delete(turn.contentText, cid)
				delete(turn.contentJSONLen, cid)
				seg++
				turn.contentSeg[baseCID] = seg
				cid = fmt.Sprintf("kimi-acp:v2:%s|%d", eventorder.EncodeInjectiveIDPart(baseCID), seg+1)
				curJSON = 0
			}
			turn.contentOpen[cid] = contentKind
			turn.contentText[cid] += chunk
			if curJSON == 0 {
				turn.contentJSONLen[cid] = chunkJSON
			} else {
				turn.contentJSONLen[cid] = curJSON + chunkJSON - 2
			}
			emitCID = cid
			l.mu.Unlock()

			if closeCID != "" {
				l.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
					ContentID: closeCID, Kind: contentKind, Format: kimiContentFormat(contentKind), Content: closeText,
				})
			}
			l.notifier.ContentDelta(scope, proxysdk.ContentDeltaData{
				ContentID: emitCID, Kind: contentKind, Format: kimiContentFormat(contentKind), Delta: chunk,
			})
		}
	case "tool_call", "tool_call_update":
		rawTCID, _ := upd["toolCallId"].(string)
		tcID := ""
		if rawTCID != "" {
			// R13-P1-3: Always encode tool call IDs into disjoint tagged namespaces.
			tcID = eventorder.EncodeDisjointWireID("kimi-tc", rawTCID)
		}
		title, _ := upd["title"].(string)
		if strings.TrimSpace(title) == "" {
			title = "Tool"
		}
		title = eventorder.BoundWireStringJSON(proxysdk.RedactToolText(title), eventorder.MaxWireLabelBytes)
		st := "running"
		switch upd["status"] {
		case "completed":
			st = "succeeded"
			delete(turn.activityOpen, tcID)
		case "failed":
			st = "failed"
			delete(turn.activityOpen, tcID)
		case "cancelled":
			st = "cancelled"
			delete(turn.activityOpen, tcID)
		default:
			if tcID != "" {
				turn.activityOpen[tcID] = title
			}
		}
		l.mu.Unlock()
		if tcID != "" {
			// R13-P1-6: Always populate canonical non-empty presentation.data.name and
			// preserve it unconditionally through BoundPresentationData("tool", ...).
			presData := map[string]any{"name": title}
			for k, v := range upd {
				if k == "name" {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						presData["name"] = eventorder.BoundWireStringJSON(proxysdk.RedactToolText(s), eventorder.MaxWireLabelBytes)
					}
					continue
				}
				presData[k] = proxysdk.RedactToolValue(v)
			}
			l.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
				ActivityID:   tcID,
				Kind:         "tool",
				Title:        title,
				Status:       st,
				Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: proxysdk.BoundPresentationData("tool", presData, proxysdk.MaxActivityJSONBytes)},
			})
			if st == "succeeded" {
				if diffText, truncated := extractKimiACPToolDiff(upd); diffText != "" {
					l.notifier.DiffUpdated(scope, proxysdk.DiffUpdatedData{
						DiffID:    eventorder.EncodeDisjointWireID("kimi-acp-diff", rawTCID),
						Diff:      diffText,
						Truncated: truncated,
					})
				}
			}
		}
	default:
		l.mu.Unlock()
	}
}

func (l *ACPLane) onPermissionRequest(owner *acp.Client, req acp.PermissionRequest) acp.PermissionResponse {
	gen := owner.ActiveGeneration()
	l.mu.Lock()
	// P0-1 & R8-P1-1: Route permission callbacks strictly to the active, non-cancelled
	// session owned by exact (owner, gen, nativeID).
	s := l.byNative[req.SessionID]
	if s == nil || s.stale || s.client != owner || s.clientGen <= 0 || s.clientGen != gen ||
		s.turn == nil || s.turn.finished || s.turn.cancelled || s.turn.deferredSet {
		l.mu.Unlock()
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	if s.toolProfile == proxysdk.HostOnly {
		defer l.mu.Unlock()
		for _, srv := range s.servers {
			if !proxysdk.HostMCPCall(req.ToolCall, srv.Name) {
				continue
			}
			for _, opt := range req.Options {
				if opt.Kind == "allow_once" && opt.OptionID != "" {
					return acp.PermissionResponse{Outcome: map[string]any{"outcome": "selected", "optionId": opt.OptionID}}
				}
			}
		}
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	turn := s.turn
	l.permSeq++
	intID := proxysdk.NewInteractionID("kimi-acp-int", l.permSeq)
	optMap := make(map[string]string, len(req.Options))
	usedAct := make(map[string]bool, len(req.Options))
	actions := make([]proxysdk.InteractionAction, 0, len(req.Options))
	for i, o := range req.Options {
		style := "secondary"
		if strings.Contains(o.Kind, "allow") {
			style = "primary"
		} else if strings.Contains(o.Kind, "reject") {
			style = "danger"
		}
		// R13-P1-2 & R14-P1-3: Bound option IDs and labels with reversible wireActID -> native OptionID mapping.
		wireActID := o.OptionID
		if wireActID == "" || len(wireActID) > 64 || eventorder.JsonEncodedStringLen(wireActID) > 64 || usedAct[wireActID] {
			wireActID = fmt.Sprintf("opt-%d", i+1)
			for usedAct[wireActID] {
				wireActID += "_"
			}
		}
		usedAct[wireActID] = true
		optMap[wireActID] = o.OptionID
		label := eventorder.BoundWireStringJSON(o.Name, eventorder.MaxWireLabelBytes)
		if label == "" {
			label = wireActID
		}
		actions = append(actions, proxysdk.InteractionAction{ID: wireActID, Label: label, Style: style})
	}
	title, _ := req.ToolCall["title"].(string)
	if strings.TrimSpace(title) == "" {
		title = "Permission request"
	}
	title = proxysdk.RedactToolText(title)
	var safeToolCall map[string]any
	if req.ToolCall != nil {
		safeToolCall, _ = proxysdk.RedactToolValue(req.ToolCall).(map[string]any)
	}
	reqData, fitOK := eventorder.BoundInteractionRequest(proxysdk.InteractionRequestedData{
		InteractionID: intID,
		Title:         title,
		Presentation:  proxysdk.InteractionPresentation{Kind: "approval"},
		Inputs:        []proxysdk.InteractionInput{},
		Actions:       actions,
		Context:       safeToolCall,
	}, eventorder.MaxInteractionPayloadJSONBytes)
	if !fitOK {
		// R14-P1-3: Fail closed cleanly without dropping any decision option.
		l.mu.Unlock()
		l.finishTurn(s, turn, "", proxysdk.ErrRuntimeError("Interaction request exceeds protocol frame budget and cannot be represented without dropping decisions.", false))
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	advertisedOpts := make(map[string]string, len(reqData.Actions))
	for _, a := range reqData.Actions {
		advertisedOpts[a.ID] = optMap[a.ID]
	}
	ch := make(chan acp.PermissionResponse, 1)
	perm := &acpPendingPerm{
		interactionID: intID,
		optionByAct:   advertisedOpts,
		replyCh:       ch,
	}
	turn.perms[intID] = perm
	s.state = "waiting_interaction"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	// P1-3: If StartTurn is still publishing TurnStarted/running, defer permission notification
	// emission to StartTurn so `waiting_interaction` is strictly emitted AFTER startup and
	// never overwritten by a late `session.updated:running`.
	if turn.publishingStart {
		turn.early = append(turn.early, acpEarly{
			scope: scope,
			intID: intID,
			data:  reqData,
		})
		l.mu.Unlock()
		return <-ch
	}
	perm.publishing = true
	perm.pubDone = make(chan struct{})
	pubDone := perm.pubDone
	turn.publishingResp++
	l.mu.Unlock()

	// P1-1: Publish InteractionRequested while perm.publishing=true, perm.published=false so
	// concurrent interrupts defer interaction.resolved until strictly AFTER this returns.
	l.notifier.InteractionRequested(scope, reqData)
	l.mu.Lock()
	perm.publishing = false
	perm.published = true
	close(pubDone)
	emitDeferredCancel := perm.resolved && !perm.resolvedEmit
	cancelOutcome := perm.cancelOutcome
	if emitDeferredCancel {
		perm.resolvedEmit = true
		if cancelOutcome == "" {
			cancelOutcome = "cancelled"
		}
	}
	emitWaiting := !emitDeferredCancel && s.turn == turn && !turn.finished && !turn.cancelled && !s.stale && !turn.deferredSet &&
		s.state == "waiting_interaction" && hasPendingPermLocked(turn)
	l.mu.Unlock()
	if emitDeferredCancel {
		l.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       cancelOutcome,
		})
		l.orderedSink.WaitPublished(s.streamID)
		select {
		case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	} else if emitWaiting {
		l.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:            "waiting_interaction",
			AvailableActions: acpAvailableActions(),
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	l.mu.Lock()
	turn.publishingResp--
	deferred := !turn.publishingStart && turn.publishingResp == 0 && (turn.deferredSet || s.stale) && !turn.finished && s.turn == turn
	defReason := turn.deferredReason
	defErr := turn.deferredErr
	if deferred && defErr == nil && s.stale {
		defErr = proxysdk.ErrRuntimeError("The Kimi ACP server exited while the turn was running.", true)
	}
	l.mu.Unlock()
	if deferred {
		l.finishTurn(s, turn, defReason, defErr)
	}

	return <-ch
}

func (l *ACPLane) onRuntimeStopped(owner *acp.Client, err error, _ string) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	l.mu.Lock()
	if l.client == owner {
		l.client = nil
		l.nativeCloseDirty = make(map[string]bool)
	}
	delete(l.clients, owner)
	var owned []*acpSession
	for _, s := range l.sessions {
		if s.client == owner {
			s.stale = true
			if s.staleReason == "" {
				s.staleReason = "The Kimi ACP server exited."
			}
			s.state = "stale"
			s.client = nil
			s.clientGen = 0
			s.updatedAt = now
			if l.byNative[s.nativeSessionID] == s {
				delete(l.byNative, s.nativeSessionID)
			}
			owned = append(owned, s)
		}
	}
	l.mu.Unlock()

	for _, s := range owned {
		l.mu.Lock()
		turn := s.turn
		active := turn != nil && !turn.finished
		l.mu.Unlock()
		if active {
			l.finishTurn(s, turn, "", proxysdk.ErrRuntimeError("The Kimi ACP server exited while the turn was running.", true))
		} else {
			l.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:            "stale",
				AvailableActions: acpAvailableActions(),
				UpdatedAt:        now,
			})
		}
	}
	_ = err
}

func (l *ACPLane) Stop() error {
	l.mu.Lock()
	l.stopped = true
	l.nativeCloseDirty = make(map[string]bool)
	startCh := l.starting
	toStop := make([]*acp.Client, 0, len(l.clients)+1)
	if l.client != nil {
		l.clients[l.client] = struct{}{}
		l.client = nil
	}
	for cli := range l.clients {
		toStop = append(toStop, cli)
	}
	l.clients = make(map[*acp.Client]struct{})
	l.mu.Unlock()

	// P2-1: Cancel lane context so any in-flight cold start (including `kimi --version`)
	// terminates and reaps its process group, and wait for startup teardown before returning.
	l.laneCancel()

	var firstErr error
	for _, cli := range toStop {
		if err := cli.Stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if startCh != nil {
		<-startCh
	}

	// Drain any client that raced into l.clients during teardown.
	l.mu.Lock()
	var extra []*acp.Client
	if l.client != nil {
		l.clients[l.client] = struct{}{}
		l.client = nil
	}
	for cli := range l.clients {
		extra = append(extra, cli)
	}
	l.clients = make(map[*acp.Client]struct{})
	l.mu.Unlock()
	for _, cli := range extra {
		if err := cli.Stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (l *ACPLane) snapshot(s *acpSession) proxysdk.Session {
	return proxysdk.Session{
		ToolProfile:      s.toolProfile,
		ID:               s.id,
		NativeSession:    &proxysdk.NativeSessionID{ID: s.nativeSessionID},
		StreamID:         s.streamID,
		State:            s.state,
		SessionConfig:    proxysdk.ConfigMap{},
		AvailableActions: acpAvailableActions(),
		CreatedAt:        s.createdAt,
		UpdatedAt:        s.updatedAt,
	}
}

func acpAvailableActions() map[string]proxysdk.AvailableAction {
	gate := proxysdk.AvailableAction{Enabled: false, Reason: ACPLaneUnavailable}
	return map[string]proxysdk.AvailableAction{
		"sidechat.create":     gate,
		"session.fork":        gate,
		"session.fork.atTurn": gate,
	}
}

func buildACPPromptBlocks(input []proxysdk.InputItem) ([]map[string]any, error) {
	if len(input) == 0 {
		return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "input must be a non-empty array."}
	}
	blocks := make([]map[string]any, 0, len(input))
	for _, item := range input {
		switch item.Type {
		case "text":
			if item.Text == "" {
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "text input requires a non-empty text field."}
			}
			blocks = append(blocks, map[string]any{"type": "text", "text": item.Text})
		case "localImage", "localFile":
			path, err := requireKimiLocalPath(kimiInputItem{Type: item.Type, Path: item.Path})
			if err != nil {
				return nil, err
			}
			if item.Type == "localImage" {
				mt := item.Mime
				if !strings.HasPrefix(mt, "image/") {
					mt = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}[strings.ToLower(filepath.Ext(path))]
				}
				if mt != "" {
					info, err := os.Stat(path)
					if err != nil {
						return nil, err
					}
					if info.Size() <= maxInlineImageSize {
						data, err := os.ReadFile(path)
						if err != nil {
							return nil, err
						}
						blocks = append(blocks, map[string]any{"type": "image", "mimeType": mt, "data": base64.StdEncoding.EncodeToString(data)})
						continue
					}
				}
			}
			name := item.Name
			if name == "" {
				name = filepath.Base(path)
			}
			uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
			blocks = append(blocks, map[string]any{"type": "resource_link", "uri": uri, "name": name})
		case "skill":
			return nil, proxysdk.ErrCapabilityNotSupported("Skills cannot be activated in a Kimi conversation that uses Gian tools.")
		default:
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Unsupported input type %q.", item.Type)}
		}
	}
	// Prevent Kimi ACP from interpreting user text starting with `/` as a slash command.
	if len(blocks) > 0 && blocks[0]["type"] == "text" {
		if t, ok := blocks[0]["text"].(string); ok && strings.HasPrefix(t, "/") {
			blocks[0]["text"] = " " + t
		}
	}
	return blocks, nil
}

func mapACPError(err error, isResume bool) *proxysdk.DomainError {
	var domErr *proxysdk.DomainError
	if errors.As(err, &domErr) {
		return domErr
	}
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) {
		details := map[string]any{"acpCode": rpcErr.Code}
		if rpcErr.Code == -32000 {
			return proxysdk.NewDomainError(proxysdk.DomainRuntimeAuthRequired, rpcErr.Message, false, details)
		}
		if isResume && rpcErr.Code == -32602 && strings.Contains(strings.ToLower(rpcErr.Message), "unknown sessionid") {
			return proxysdk.NewDomainError(proxysdk.DomainNativeSessionNotFound, "The Kimi session does not exist.", false, details)
		}
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeError, rpcErr.Message, true, details)
	}
	return proxysdk.ErrRuntimeError(err.Error(), true)
}
