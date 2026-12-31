package zcode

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
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	defaultInterruptDeadline = 10 * time.Second
	maxHostMCPServers        = 8
)

var (
	hostMCPNameRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	adoptableSessionKinds   = map[string]bool{"interactive": true, "fork": true}
	listableSessionStatuses = map[string]bool{"idle": true, "completed": true, "error": true}
)

// ServiceError represents a ZCode proxy domain error.
type ServiceError struct {
	DomainCode string
	Message    string
	Retryable  bool
}

func (e *ServiceError) Error() string {
	return e.Message
}

type pendingInteraction struct {
	gianSessionID   string
	gianStreamID    string
	gianTurnID      string
	serverRequestID string
	inFlight        bool
	resolved        bool
	respond         func(actionID string, values map[string]any) (map[string]any, error)
}

func pendingInteractionKey(sessionID, streamID, interactionID string) string {
	return sessionID + "\x00" + streamID + "\x00" + interactionID
}

type forkOriginRecord struct {
	fingerprint     string
	origin          proxysdk.ForkOrigin
	streamID        string
	nativeSessionID string
}

// HostServicesToMCPServers validates and converts Gian hostServices descriptors
// into ZCode session-scoped HTTP mcpServers entries.
func HostServicesToMCPServers(raw any) ([]map[string]any, error) {
	if raw == nil {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "hostServices must be an array."}
	}
	if len(arr) == 0 {
		return nil, nil
	}
	if len(arr) > maxHostMCPServers {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("At most %d hostServices are supported.", maxHostMCPServers)}
	}
	servers := make([]map[string]any, 0, len(arr))
	seen := make(map[string]bool, len(arr))
	for _, item := range arr {
		svc, _ := item.(map[string]any)
		id := strField(svc, "id")
		if !hostMCPNameRe.MatchString(id) {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: `Each hostService needs an id of letters, digits, "_" or "-".`}
		}
		if seen[id] {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("hostService %s was sent twice.", id)}
		}
		seen[id] = true
		if svc["protocol"] != "mcp" {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: fmt.Sprintf(`hostService %s: only protocol "mcp" is supported.`, id)}
		}
		tr, _ := svc["transport"].(map[string]any)
		if tr["type"] != "streamable-http" {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: fmt.Sprintf("hostService %s: only Streamable HTTP is supported.", id)}
		}
		trURL := strField(tr, "url")
		parsed, err := url.Parse(trURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("hostService %s: transport.url must be an http(s) URL.", id)}
		}
		headers := make([]map[string]any, 0)
		if rawHdrs, exists := tr["headers"]; exists && rawHdrs != nil {
			hm, ok := rawHdrs.(map[string]any)
			if !ok {
				return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("hostService %s: transport.headers must be an object.", id)}
			}
			keys := make([]string, 0, len(hm))
			for hk := range hm {
				keys = append(keys, hk)
			}
			sort.Strings(keys)
			for _, hk := range keys {
				hv, ok := hm[hk].(string)
				if hk == "" || !ok {
					return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("hostService %s: transport headers must be named strings.", id)}
				}
				headers = append(headers, map[string]any{"name": hk, "value": hv})
			}
		}
		servers = append(servers, map[string]any{
			"name":      id,
			"type":      "http",
			"url":       trURL,
			"headers":   headers,
			"isolation": "session",
		})
	}
	return servers, nil
}

// HostMCPFingerprint returns a deterministic in-memory hash for Host MCP config.
func HostMCPFingerprint(servers []map[string]any) string {
	if len(servers) == 0 {
		return ""
	}
	raw, _ := proxysdk.MarshalCompactJSON(servers)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// AdapterOptions configures a per-workspace ZcodeAdapter.
type AdapterOptions struct {
	DataDir                 string
	CatalogWorkspace        string
	InteractionEnabled      bool
	RuntimeBin              string
	IsNativeSessionOwned    func(nativeSessionID string) bool
	CheckNativeSessionOwner func(nativeSessionID, sessionID string) error
	ModelFacts              *ModelFactStore
	OnDiagnostic            func(info map[string]any)
	InterruptDeadline       time.Duration
	Getenv                  func(string) string
	OwnershipGuard          *workspaceOwnershipGuard
}

// ZcodeAdapter owns one ZCode Protocol v1 app-server process and translates
// gian.proxy/2.1-2.3 requests/events for sessions in its workspace.
type ZcodeAdapter struct {
	transport *ZCodeTransport
	opts      AdapterOptions
	registry  *SessionRegistry
	turns     *TurnLedger
	responses *InteractionResponseLedger

	mu                  sync.Mutex
	seqMu               sync.Mutex
	initialized         bool
	protocolVersion     string
	catalog             proxysdk.CatalogResult
	catalogPresentation *InnerPresentation
	catalogModelState   *InnerReadState
	projectors          map[string]*SessionProjector
	pendingInteractions map[string]*pendingInteraction
	sessionSequence     map[string]int
	createFingerprints  map[string]string
	forkRecords         map[string]forkOriginRecord
	nativeToGianTurns   map[string]map[string]string
	interruptWatchdogs  map[string]*time.Timer
	runtimeKeyCache     string
	stopping            bool
	parked              bool
	parkingDone         chan struct{}
	resumingDone        chan struct{}
	inflight            int
	lastActivityAt      time.Time
	backgroundTasks     map[string]bool
	runtimeHostMCP      map[string]string
	emitSink            func(OuterNotification)
	beforeAdoptResume   func(sessionID string) // optional test hook for deterministic adoption race tests
}

// NewZcodeAdapter creates an adapter wired to transport.
func NewZcodeAdapter(transport *ZCodeTransport, opts AdapterOptions) *ZcodeAdapter {
	if opts.InterruptDeadline <= 0 {
		opts.InterruptDeadline = defaultInterruptDeadline
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	reg, _ := NewSessionRegistryForWorkspace(opts.DataDir, opts.OwnershipGuard)
	a := &ZcodeAdapter{
		transport:           transport,
		opts:                opts,
		registry:            reg,
		turns:               NewTurnLedger(),
		responses:           NewInteractionResponseLedger(),
		protocolVersion:     proxysdk.ProtocolV21,
		catalog:             BootstrapCatalog("uninitialized"),
		projectors:          make(map[string]*SessionProjector),
		pendingInteractions: make(map[string]*pendingInteraction),
		sessionSequence:     make(map[string]int),
		createFingerprints:  make(map[string]string),
		forkRecords:         make(map[string]forkOriginRecord),
		nativeToGianTurns:   make(map[string]map[string]string),
		interruptWatchdogs:  make(map[string]*time.Timer),
		lastActivityAt:      time.Now(),
		backgroundTasks:     make(map[string]bool),
		runtimeHostMCP:      make(map[string]string),
	}
	if opts.OnDiagnostic != nil {
		a.registry.SetPersistErrorHandler(func(err error) {
			opts.OnDiagnostic(map[string]any{
				"kind":    "ownership-persist-error",
				"message": proxysdk.RedactSensitiveText(err.Error()),
			})
		})
	}
	RegisterGianReverseHandlers(transport)
	transport.RegisterReverseHandler("interaction/requestPermission", func(params map[string]any, transportID string) ReverseAnswer {
		return a.handlePermissionReverseRequest(params, transportID)
	})
	transport.RegisterReverseHandler("interaction/requestUserInput", func(params map[string]any, transportID string) ReverseAnswer {
		return a.handleUserInputReverseRequest(params, transportID)
	})
	return a
}

// SetEmitSink sets the notification callback.
func (a *ZcodeAdapter) SetEmitSink(sink func(OuterNotification)) {
	a.mu.Lock()
	a.emitSink = sink
	a.mu.Unlock()
}

func (a *ZcodeAdapter) emit(n OuterNotification) {
	a.mu.Lock()
	sink := a.emitSink
	a.mu.Unlock()
	if sink != nil {
		sink(n)
	}
}

// HandleInnerNotification routes one inbound notification from ZCodeTransport.
func (a *ZcodeAdapter) HandleInnerNotification(n InnerNotification) {
	if _, ok := n.Params["sessionId"].(string); ok {
		a.mu.Lock()
		a.lastActivityAt = time.Now()
		a.mu.Unlock()
	}
	a.trackBackgroundTask(n.Method, n.Params)
	nativeSessionID := strField(n.Params, "sessionId")
	if nativeSessionID == "" {
		return
	}
	a.mu.Lock()
	proj := a.projectors[nativeSessionID]
	a.mu.Unlock()
	if proj != nil {
		proj.HandleNotification(n.Method, n.Params)
	}
}

// HandleInnerRuntimeFailure attributes a stderr ProviderBusinessError hint when unambiguous.
func (a *ZcodeAdapter) HandleInnerRuntimeFailure(failure InnerRuntimeFailure) {
	active := a.registry.ActiveRecords()
	if len(active) != 1 {
		if a.opts.OnDiagnostic != nil {
			a.opts.OnDiagnostic(map[string]any{
				"kind":         "provider-failure-unattributed",
				"providerCode": failure.ProviderCode,
				"activeTurns":  len(active),
			})
		}
		return
	}
	a.mu.Lock()
	proj := a.projectors[active[0].NativeSessionID]
	a.mu.Unlock()
	if proj != nil {
		proj.NoteProviderFailure(failure, 0)
	}
}

// HandleInnerRuntimeExitForGeneration fences exit handling to the exited transport
// generation so a delayed exit callback from a retired generation cannot disrupt a resumed one.
func (a *ZcodeAdapter) HandleInnerRuntimeExitForGeneration(gen uint64, code *int, signal *string) {
	a.mu.Lock()
	if a.stopping || a.parked || (gen != 0 && a.transport != nil && !a.transport.IsGenerationExited(gen)) {
		a.mu.Unlock()
		return
	}
	a.backgroundTasks = make(map[string]bool)
	a.runtimeHostMCP = make(map[string]string)
	a.mu.Unlock()

	tail := a.transport.StderrTail()
	codeText := "none"
	if code != nil {
		codeText = fmt.Sprintf("%d", *code)
	}
	sigText := "none"
	if signal != nil {
		sigText = *signal
	}
	msg := fmt.Sprintf("ZCode app-server exited unexpectedly (code %s, signal %s)", codeText, sigText)
	if tail != "" {
		msg += ": " + tail
	} else {
		msg += "."
	}
	failure := &InnerRuntimeFailure{
		DomainCode: string(proxysdk.DomainRuntimeError),
		Message:    msg,
		Retryable:  true,
	}

	for _, rec := range a.registry.Records() {
		a.mu.Lock()
		proj := a.projectors[rec.NativeSessionID]
		a.mu.Unlock()
		if rec.State == StateAttaching {
			// Never emit runtime.error for an unpublished session still in adoption.
			a.registry.Quarantine(rec)
			a.turns.ForgetStream(rec.SessionID, rec.StreamID)
			continue
		}
		if rec.ActiveTurnID != "" && proj != nil {
			proj.FinalizeTurn("error_during_execution", map[string]any{"runtimeFailure": failure})
		} else {
			details := map[string]any{"exitCode": code, "signal": signal}
			if tail != "" {
				details["stderrTail"] = tail
			}
			a.emit(OuterNotification{
				Method: proxysdk.NotifyRuntimeError,
				Params: map[string]any{
					"eventId":   "runtime-exit-" + RandomID(),
					"sessionId": rec.SessionID,
					"streamId":  rec.StreamID,
					"sequence":  a.nextSequence(rec.SessionID),
					"emittedAt": NowISO(),
					"data": map[string]any{
						"domainCode": failure.DomainCode,
						"message":    failure.Message,
						"retryable":  failure.Retryable,
						"details":    details,
					},
				},
			})
		}
		a.registry.Quarantine(rec)
		a.turns.ForgetStream(rec.SessionID, rec.StreamID)
	}
	a.abortPendingInteractionsFor("", "ZCode app-server exited before the interaction was resolved.")
}

func (a *ZcodeAdapter) handleTurnTerminal(nativeSessionID string, outcome TerminalOutcome) {
	rec := a.registry.ByNativeSession(nativeSessionID)
	if rec == nil {
		return
	}
	if outcome.GianTurnID != "" && outcome.NativeTurnID != "" {
		a.mu.Lock()
		m := a.nativeToGianTurns[rec.SessionID]
		if m == nil {
			m = make(map[string]string)
			a.nativeToGianTurns[rec.SessionID] = m
		}
		m[outcome.NativeTurnID] = outcome.GianTurnID
		a.mu.Unlock()
	}
	a.clearInterruptWatchdog(rec.SessionID)
	a.abortPendingInteractionsFor(rec.SessionID, "ZCode turn ended before the interaction was resolved.")
	a.registry.MarkIdleIfActive(rec.SessionID)
}

func (a *ZcodeAdapter) abortPendingInteractionsFor(sessionID, message string) {
	a.mu.Lock()
	var toAbort []*pendingInteraction
	for iid, pend := range a.pendingInteractions {
		if sessionID != "" && pend.gianSessionID != sessionID {
			continue
		}
		if pend.resolved || pend.inFlight {
			continue
		}
		pend.resolved = true
		toAbort = append(toAbort, pend)
		delete(a.pendingInteractions, iid)
	}
	a.mu.Unlock()
	for _, pend := range toAbort {
		_ = a.transport.RespondToServer(pend.serverRequestID, nil, &InnerErrorShape{
			Code:    proxysdk.CodeInternalError,
			Message: message,
		})
	}
}

func (a *ZcodeAdapter) trackBackgroundTask(method string, params map[string]any) {
	if method != "session/event" {
		return
	}
	sid := strField(params, "sessionId")
	if sid == "" {
		return
	}
	payload, _ := params["payload"].(map[string]any)
	evType := strField(params, "type")
	if evType == "" {
		evType = strField(payload, "type")
	}
	if !strings.HasPrefix(evType, "background_task_") {
		return
	}
	taskID := strField(payload, "taskId")
	if taskID == "" {
		return
	}
	key := sid + ":" + taskID
	running := evType != "background_task_completed" && (payload["status"] == nil || payload["status"] == "running")
	a.mu.Lock()
	if running {
		a.backgroundTasks[key] = true
	} else {
		delete(a.backgroundTasks, key)
	}
	a.mu.Unlock()
}

// ProbeLiveness runs a cheap read-only session/list probe after initialize.
func (a *ZcodeAdapter) ProbeLiveness(ctx context.Context, timeout time.Duration) string {
	_, err := a.transport.Request(ctx, "session/list", map[string]any{"limit": 1}, timeout)
	if err == nil {
		return ""
	}
	if !a.transport.IsExited() {
		return ""
	}
	return fmt.Sprintf("ZCode Runtime failed to start: %s", err.Error())
}

// IsParked reports whether this adapter's app-server is idle-stopped.
func (a *ZcodeAdapter) IsParked() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.parked
}

// IsIdle reports whether this adapter can be idle-parked.
func (a *ZcodeAdapter) IsIdle(now time.Time, idleTimeout time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.parked || a.stopping || a.parkingDone != nil || a.resumingDone != nil {
		return false
	}
	if a.inflight > 0 || len(a.pendingInteractions) > 0 || len(a.backgroundTasks) > 0 {
		return false
	}
	if len(a.registry.ActiveRecords()) > 0 {
		return false
	}
	return now.Sub(a.lastActivityAt) >= idleTimeout
}

// Park stops the idle app-server while preserving Gian session attachments.
func (a *ZcodeAdapter) Park() error {
	a.mu.Lock()
	if a.parked || a.stopping {
		ch := a.parkingDone
		a.mu.Unlock()
		if ch != nil {
			<-ch
		}
		return nil
	}
	a.parked = true
	a.backgroundTasks = make(map[string]bool)
	a.runtimeHostMCP = make(map[string]string)
	done := make(chan struct{})
	a.parkingDone = done
	a.mu.Unlock()

	err := a.transport.Stop()

	a.mu.Lock()
	a.parkingDone = nil
	close(done)
	a.mu.Unlock()
	return err
}

func (a *ZcodeAdapter) ensureRunning(ctx context.Context) error {
	a.mu.Lock()
	if ch := a.resumingDone; ch != nil {
		a.mu.Unlock()
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !a.parked {
		a.mu.Unlock()
		return nil
	}
	parkCh := a.parkingDone
	resCh := make(chan struct{})
	a.resumingDone = resCh
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.resumingDone = nil
		close(resCh)
		a.mu.Unlock()
	}()

	if parkCh != nil {
		<-parkCh
	}
	if err := a.transport.Restart(); err != nil {
		return err
	}
	a.mu.Lock()
	a.parked = false
	a.mu.Unlock()

	for _, rec := range a.registry.Records() {
		if rec.State != StateIdleOwned {
			continue
		}
		resumeParams := map[string]any{"sessionId": rec.NativeSessionID}
		if len(rec.HostMCPServers) > 0 {
			resumeParams["mcpServers"] = rec.HostMCPServers
		}
		_, rerr := a.transport.Request(ctx, "session/resume", resumeParams, 30*time.Second)
		if rerr == nil {
			a.mu.Lock()
			a.runtimeHostMCP[rec.NativeSessionID] = HostMCPFingerprint(rec.HostMCPServers)
			a.mu.Unlock()
			_, rerr = a.transport.Request(ctx, "session/subscribe", map[string]any{
				"sessionId":       rec.NativeSessionID,
				"deliveryKind":    "desktop-continuous",
				"includeSnapshot": true,
			}, 20*time.Second)
		}
		if rerr != nil {
			a.registry.Quarantine(rec)
			a.emit(OuterNotification{
				Method: proxysdk.NotifyRuntimeError,
				Params: map[string]any{
					"eventId":   "idle-resume-" + RandomID(),
					"sessionId": rec.SessionID,
					"streamId":  rec.StreamID,
					"sequence":  a.nextSequence(rec.SessionID),
					"emittedAt": NowISO(),
					"data": map[string]any{
						"domainCode": string(proxysdk.DomainRuntimeError),
						"message":    fmt.Sprintf("ZCode could not reattach the session after its idle stop: %s", rerr.Error()),
						"retryable":  true,
						"details":    map[string]any{},
					},
				},
			})
		}
	}
	return nil
}

// Handle dispatches one gian.proxy RPC method on this workspace adapter.
func (a *ZcodeAdapter) Handle(ctx context.Context, method string, params map[string]any, extensions json.RawMessage) (any, error) {
	a.mu.Lock()
	a.inflight++
	a.lastActivityAt = time.Now()
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.inflight--
		a.lastActivityAt = time.Now()
		a.mu.Unlock()
	}()

	if method != proxysdk.MethodShutdown {
		if err := a.ensureRunning(ctx); err != nil {
			return nil, err
		}
	}

	a.mu.Lock()
	initd := a.initialized
	protoVer := a.protocolVersion
	a.mu.Unlock()

	if method != proxysdk.MethodInitialize && method != proxysdk.MethodShutdown && !initd {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainNotInitialized), Message: "initialize must be the first request."}
	}

	switch method {
	case proxysdk.MethodInitialize:
		return a.initialize(params)
	case proxysdk.MethodCatalogList:
		return a.catalogList(ctx)
	case proxysdk.MethodCatalogResolve:
		return a.catalogResolve(params)
	case proxysdk.MethodSessionCreate:
		return a.sessionCreate(ctx, params, extensions)
	case proxysdk.MethodSessionGet:
		return a.sessionGet(params)
	case proxysdk.MethodTurnStart:
		return a.turnStart(ctx, params)
	case proxysdk.MethodTurnInterrupt:
		return a.turnInterrupt(ctx, params)
	case proxysdk.MethodTurnSteer:
		return a.turnSteer(ctx, params)
	case proxysdk.MethodInteractionRespond:
		return a.interactionRespond(params)
	case proxysdk.MethodSessionClose:
		return a.sessionClose(params)
	case proxysdk.MethodSessionRename:
		return a.sessionRename(ctx, params)
	case proxysdk.MethodSessionFork:
		return a.sessionFork(ctx, params, extensions)
	case proxysdk.MethodSessionNativeList:
		return a.sessionNativeList(ctx, params)
	case proxysdk.MethodSessionReplay:
		return a.sessionReplay(ctx, params)
	case proxysdk.MethodRuntimeDiscover:
		if protoVer == proxysdk.ProtocolV21 {
			return nil, &ServiceError{DomainCode: "METHOD_NOT_FOUND", Message: "runtime.discover requires gian.proxy/2.2."}
		}
		return Discover(ctx, a.opts.Getenv)
	case proxysdk.MethodRuntimeProbe:
		if protoVer == proxysdk.ProtocolV21 {
			return nil, &ServiceError{DomainCode: "METHOD_NOT_FOUND", Message: "runtime.probe requires gian.proxy/2.2."}
		}
		return Probe(ctx, strField(params, "path"), a.opts.Getenv)
	case proxysdk.MethodCustomizationList:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: method + " requires gian.proxy/2.3."}
		}
		return a.customizationList(ctx, params)
	case proxysdk.MethodCustomizationDetail:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: method + " requires gian.proxy/2.3."}
		}
		return a.customizationDetail(ctx, params)
	case proxysdk.MethodShutdown:
		return a.shutdown()
	case proxysdk.MethodSidechatCreate, proxysdk.MethodSidechatResume, proxysdk.MethodSidechatClose:
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSidechatUnavailable),
			Message: "ZCode selection side chats inherit hidden parent context and restrict fork/retry; " +
				"they are not a semantic Gian Side Chat (session-fork.ts:677-693, commands/executor.ts:10-16).",
		}
	case proxysdk.MethodSessionNativeDelete:
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainCapabilityNotSupported),
			Message: "ZCode CLI supports persistent soft deletion, which this Proxy does not expose. " +
				"ZCode Proxy session.close only detaches and keeps history visible.",
		}
	default:
		return nil, &ServiceError{DomainCode: "METHOD_NOT_FOUND", Message: fmt.Sprintf("Unknown method %s.", method)}
	}
}

// RuntimeKey computes a deterministic execution-closure fingerprint of the ZCode CLI runtime.
func (a *ZcodeAdapter) RuntimeKey() (string, error) {
	a.mu.Lock()
	if a.runtimeKeyCache != "" {
		k := a.runtimeKeyCache
		a.mu.Unlock()
		return k, nil
	}
	a.mu.Unlock()

	entry, err := filepath.Abs(a.opts.RuntimeBin)
	if err != nil {
		entry = a.opts.RuntimeBin
	}
	fileHash, err := hashFileSHA256(entry)
	if err != nil {
		return "", &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: err.Error()}
	}

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00", entry, PluginVersion)
	_, _ = fmt.Fprintf(h, "launch:app-server --stdio --surface desktop\x00")
	_, _ = fmt.Fprintf(h, "file:%s\x00", fileHash)

	managedRoot := filepath.Clean(filepath.Join(filepath.Dir(entry), ".."))
	if _, serr := os.Stat(filepath.Join(managedRoot, "gian-source.json")); serr == nil {
		if th, herr := hashTreeSHA256(managedRoot); herr == nil {
			_, _ = fmt.Fprintf(h, "closure:%s\x00", th)
		}
	} else if _, serr := os.Stat(filepath.Join(filepath.Dir(entry), "packages")); serr == nil {
		if th, herr := hashTreeSHA256(filepath.Dir(entry)); herr == nil {
			_, _ = fmt.Fprintf(h, "closure:%s\x00", th)
		}
	}
	key := hex.EncodeToString(h.Sum(nil))
	a.mu.Lock()
	a.runtimeKeyCache = key
	a.mu.Unlock()
	return key, nil
}

func (a *ZcodeAdapter) initialize(params map[string]any) (any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.initialized {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainAlreadyInitialized), Message: "initialize can only be sent once."}
	}
	proto, _ := params["protocol"].(map[string]any)
	if strField(proto, "name") != proxysdk.ProtocolName {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainIncompatibleProtocol), Message: "Expected gian.proxy protocol name."}
	}
	rawVers, _ := proto["versions"].([]any)
	offered := make([]string, 0, len(rawVers))
	for _, rv := range rawVers {
		if s, ok := rv.(string); ok {
			offered = append(offered, s)
		}
	}
	selected, ok := proxysdk.NegotiateVersion(offered, []string{proxysdk.ProtocolV23, proxysdk.ProtocolV22, proxysdk.ProtocolV21})
	if !ok {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainIncompatibleProtocol), Message: "gian.proxy/2.1, 2.2, or 2.3 is required."}
	}
	a.initialized = true
	a.protocolVersion = selected
	a.catalog = BootstrapCatalog("uninitialized")
	a.catalogPresentation = nil
	a.catalogModelState = nil

	return proxysdk.InitializeResult{
		Protocol: proxysdk.ProtocolNegotiated{Name: proxysdk.ProtocolName, Version: selected},
		Plugin: proxysdk.PluginIdentity{
			ID:      PluginID,
			Name:    PluginName,
			Version: PluginVersion,
		},
		Process:      proxysdk.ProcessDescriptor{Scope: proxysdk.ProcessScopeShared},
		Capabilities: proxysdk.WithToolProfile(CapabilitiesFor(a.opts.InteractionEnabled, selected), proxysdk.BestEffort),
	}, nil
}

func (a *ZcodeAdapter) readPresentation(ctx context.Context, cwd string) (InnerPresentation, error) {
	raw, err := a.transport.Request(ctx, "workspace/readPresentation", map[string]any{
		"workspace": map[string]any{"workspacePath": cwd, "workspaceKey": cwd},
	}, 0)
	if err != nil {
		return InnerPresentation{}, err
	}
	if raw == nil {
		return InnerPresentation{}, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "workspace/readPresentation returned no presentation."}
	}
	b, _ := json.Marshal(raw)
	var pres InnerPresentation
	if err := json.Unmarshal(b, &pres); err != nil {
		return InnerPresentation{}, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "workspace/readPresentation returned invalid presentation."}
	}
	return pres, nil
}

func (a *ZcodeAdapter) readModelCatalog(ctx context.Context) (*InnerReadState, error) {
	raw, err := a.transport.Request(ctx, "gian/modelCatalog", map[string]any{}, 0)
	if err != nil {
		return nil, err
	}
	m, _ := raw.(map[string]any)
	sv, okSV := asInt(m["schemaVersion"])
	rawModels, okMod := m["models"].([]any)
	if !okSV || sv != 1 || !okMod {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode Runtime does not expose the pinned model catalog contract."}
	}
	models := make([]InnerModelInfo, 0, len(rawModels))
	for _, rm := range rawModels {
		mm, _ := rm.(map[string]any)
		refMap, _ := mm["ref"].(map[string]any)
		if strField(refMap, "providerId") == "" || strField(refMap, "modelId") == "" {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode model catalog contains an invalid model reference."}
		}
		b, _ := json.Marshal(mm)
		var info InnerModelInfo
		_ = json.Unmarshal(b, &info)
		models = append(models, info)
	}
	var current *InnerModelRef
	if rawSel, exists := m["selection"]; exists && rawSel != nil {
		sm, ok := rawSel.(map[string]any)
		if !ok || strField(sm, "providerId") == "" || strField(sm, "modelId") == "" {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode model catalog contains an invalid selection."}
		}
		b, _ := json.Marshal(sm)
		var sel InnerModelRef
		_ = json.Unmarshal(b, &sel)
		current = &sel
	}
	return &InnerReadState{
		Settings: &InnerSettings{
			Model: &struct {
				Available []InnerModelInfo `json:"available,omitempty"`
				Current   *InnerModelRef   `json:"current,omitempty"`
				LastUsed  *InnerModelRef   `json:"lastUsed,omitempty"`
			}{
				Available: models,
				Current:   current,
			},
		},
	}, nil
}

func (a *ZcodeAdapter) effectiveCatalogModelState() *InnerReadState {
	a.mu.Lock()
	full := a.catalogModelState
	a.mu.Unlock()
	if full == nil {
		return nil
	}
	if a.opts.ModelFacts == nil {
		return full
	}
	obs := a.opts.ModelFacts.Current()
	if obs == nil || obs.Settings == nil || obs.Settings.Model == nil || obs.Settings.Model.Current == nil {
		return full
	}
	cur := obs.Settings.Model.Current
	advertised := availableModelsFrom(full.Settings)
	matched := false
	for _, m := range advertised {
		if m.Ref.ProviderID == cur.ProviderID && m.Ref.ModelID == cur.ModelID {
			matched = true
			break
		}
	}
	if !matched {
		return full
	}
	merged := cloneSettings(full.Settings)
	if merged.Model != nil {
		c := *cur
		merged.Model.Current = &c
	}
	if obs.Settings.ThoughtLevel != nil {
		tl := *obs.Settings.ThoughtLevel
		merged.ThoughtLevel = &tl
	}
	return &InnerReadState{Settings: merged}
}

func (a *ZcodeAdapter) catalogList(ctx context.Context) (any, error) {
	pres, err := a.readPresentation(ctx, a.opts.CatalogWorkspace)
	if err != nil {
		return nil, err
	}
	modelState, err := a.readModelCatalog(ctx)
	if err != nil {
		return nil, err
	}
	rk, err := a.RuntimeKey()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.catalogPresentation = &pres
	a.catalogModelState = modelState
	a.mu.Unlock()

	cat, err := ProjectCatalog(rk, pres, a.effectiveCatalogModelState(), CatalogSelection{})
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.catalog = cat
	a.mu.Unlock()
	return cat, nil
}

func (a *ZcodeAdapter) catalogResolve(params map[string]any) (any, error) {
	rev := strField(params, "catalogRevision")
	a.mu.Lock()
	curCat := a.catalog
	pres := a.catalogPresentation
	a.mu.Unlock()

	if rev == "" || pres == nil {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "catalog.resolve ran before catalog.list."}
	}
	if rev != curCat.CatalogRevision {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "Unknown catalogRevision; call catalog.list again."}
	}
	rk, err := a.RuntimeKey()
	if err != nil {
		return nil, err
	}
	sessCfg, _ := params["sessionConfig"].(map[string]any)
	turnCfg, _ := params["turnConfig"].(map[string]any)
	return ResolveCatalog(rk, *pres, a.effectiveCatalogModelState(), sessCfg, turnCfg)
}

func isTranslationMode(config map[string]any, extensions json.RawMessage) bool {
	if config != nil {
		if b, ok := config["gian.translation"].(bool); ok && b {
			return true
		}
	}
	if len(extensions) > 0 {
		var ext map[string]any
		if json.Unmarshal(extensions, &ext) == nil {
			if gianMap, ok := ext["gian"].(map[string]any); ok {
				if b, ok2 := gianMap["translation"].(bool); ok2 && b {
					return true
				}
			}
			if b, ok := ext["gian.translation"].(bool); ok && b {
				return true
			}
		}
	}
	return false
}

type existingRouteExpectation struct {
	streamID        string
	nativeSessionID string
}

type existingRouteExpectationKey struct{}

func withExistingRouteExpectation(ctx context.Context, streamID, nativeSessionID string) context.Context {
	return context.WithValue(ctx, existingRouteExpectationKey{}, existingRouteExpectation{
		streamID:        streamID,
		nativeSessionID: nativeSessionID,
	})
}

func (a *ZcodeAdapter) sessionCreate(ctx context.Context, params map[string]any, extensions json.RawMessage) (any, error) {
	profile, err := proxysdk.ParseToolProfile(params)
	if err != nil {
		return nil, err
	}
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	ws, _ := params["workspace"].(map[string]any)
	cwd, err := requireStringField(ws, "cwd")
	if err != nil {
		return nil, err
	}
	cfg, _ := params["config"].(map[string]any)
	native, _ := params["nativeSession"].(map[string]any)
	nativeID := strField(native, "id")
	wantHistory := native != nil && native["history"] == "replay"
	mcpServers, err := HostServicesToMCPServers(params["hostServices"])
	if err != nil {
		return nil, err
	}

	if len(cfg) > 0 {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigBindingInvalid), Message: "ZCode v1 has no session-bound config options."}
	}
	if isTranslationMode(cfg, extensions) {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "ZCode proxy does not support gian.translation isolation mode."}
	}

	fp := FingerprintTurn(map[string]any{
		"cwd":     cwd,
		"native":  nativeID,
		"replay":  wantHistory,
		"hostMcp": HostMCPFingerprint(mcpServers),
	}, cfg)

	if err := a.registry.EnsureReady(); err != nil {
		return nil, err
	}
	existing := a.registry.Get(sessionID)
	exp, hasExp := ctx.Value(existingRouteExpectationKey{}).(existingRouteExpectation)
	if hasExp {
		if existing == nil {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainSessionStale),
				Message:    fmt.Sprintf("Session %s was closed while retrying session.create.", sessionID),
			}
		}
		if (exp.streamID != "" && existing.StreamID != exp.streamID) ||
			(exp.nativeSessionID != "" && existing.NativeSessionID != exp.nativeSessionID) {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s was replaced concurrently.", sessionID),
			}
		}
	}

	if existing != nil && existing.ToolProfile != profile {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "Cannot change the session toolProfile."}
	}
	if existing != nil {
		a.mu.Lock()
		knownFp, hasFp := a.createFingerprints[sessionID]
		_, isForked := a.forkRecords[sessionID]
		a.mu.Unlock()
		if isForked {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s already exists as a forked session.", sessionID),
			}
		}
		if hasFp && knownFp != fp {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "session.create was replayed with different parameters."}
		}
		if !hasFp {
			if hasExp {
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainConflict),
					Message:    fmt.Sprintf("Session %s already exists.", sessionID),
				}
			}
			if nativeID != "" && nativeID != existing.NativeSessionID {
				return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "Restored session id names a different native session."}
			}
			if owner := a.registry.ByNativeSession(existing.NativeSessionID); owner != nil && owner.SessionID != sessionID {
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("Native session %s is already owned by another Gian session.", existing.NativeSessionID),
				}
			}
			if a.opts.CheckNativeSessionOwner != nil {
				if err := a.opts.CheckNativeSessionOwner(existing.NativeSessionID, sessionID); err != nil {
					return nil, err
				}
			}
			rk, rkErr := a.RuntimeKey()
			if rkErr != nil {
				return nil, rkErr
			}
			a.registry.SetRuntimeKey(sessionID, rk)
			a.registry.SetHostMCPServers(sessionID, mcpServers)
			existing.RuntimeKey = rk
			existing.HostMCPServers = mcpServers
			a.registry.NewStreamID(existing)
			if err := a.adoptNativeSession(ctx, existing, existing.NativeSessionID, wantHistory); err != nil {
				a.registry.Quarantine(existing)
				return nil, err
			}
			a.mu.Lock()
			a.createFingerprints[sessionID] = fp
			a.mu.Unlock()
		}
		if latest := a.registry.Get(sessionID); latest != nil {
			existing = latest
		}
		return map[string]any{"session": a.snapshot(existing)}, nil
	}

	rk, err := a.RuntimeKey()
	if err != nil {
		return nil, err
	}

	var rec *SessionRecord
	if nativeID != "" {
		if a.opts.CheckNativeSessionOwner != nil {
			if err := a.opts.CheckNativeSessionOwner(nativeID, sessionID); err != nil {
				return nil, err
			}
		}
		rec, err = a.registry.BeginAttach(sessionID, nativeID, rk)
		if err != nil {
			return nil, err
		}
		a.registry.SetHostMCPServers(sessionID, mcpServers)
		rec.HostMCPServers = mcpServers
		if err := a.adoptNativeSession(ctx, rec, nativeID, wantHistory); err != nil {
			a.registry.DetachForce(rec)
			return nil, err
		}
	} else {
		payload := map[string]any{"workspaceId": cwd}
		if len(mcpServers) > 0 {
			payload["mcpServers"] = mcpServers
		}
		ack, err := a.v4Command(ctx, map[string]any{
			"commandId": CommandIDFor([]any{"createSession", sessionID, RandomID()}),
			"clientId":  "gian:" + sessionID,
			"sessionId": nil,
			"type":      "createSession",
			"payload":   payload,
		}, 45*time.Second)
		if err != nil {
			return nil, err
		}
		resMap, _ := ack["result"].(map[string]any)
		createdNativeID := strField(resMap, "sessionId")
		if createdNativeID == "" {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: "ZCode v4 createSession returned no native session id."}
		}
		if a.opts.CheckNativeSessionOwner != nil {
			if err := a.opts.CheckNativeSessionOwner(createdNativeID, sessionID); err != nil {
				return nil, err
			}
		}
		a.mu.Lock()
		a.runtimeHostMCP[createdNativeID] = HostMCPFingerprint(mcpServers)
		a.mu.Unlock()

		rec, err = a.registry.beginAttach(sessionID, createdNativeID, rk, profile)
		if err != nil {
			return nil, err
		}

		a.registry.SetHostMCPServers(sessionID, mcpServers)
		rec.HostMCPServers = mcpServers
		if err := a.adoptNativeSession(ctx, rec, createdNativeID, false); err != nil {
			a.registry.DetachForce(rec)
			return nil, err
		}
	}

	a.mu.Lock()
	a.createFingerprints[sessionID] = fp
	delete(a.forkRecords, sessionID)
	a.mu.Unlock()
	if latest := a.registry.Get(sessionID); latest != nil {
		rec = latest
	}
	return map[string]any{"session": a.snapshot(rec)}, nil
}

func (a *ZcodeAdapter) prepareRuntimeHostMCP(ctx context.Context, rec *SessionRecord, nativeID string) (bool, error) {
	wanted := HostMCPFingerprint(rec.HostMCPServers)
	a.mu.Lock()
	built, hasBuilt := a.runtimeHostMCP[nativeID]
	a.mu.Unlock()
	if (hasBuilt && built == wanted) || (!hasBuilt && wanted == "") {
		return false, nil
	}
	rawLifecycle, err := a.transport.Request(ctx, "session/lifecycle/getState", map[string]any{"sessionId": nativeID}, 20*time.Second)
	if err != nil {
		return true, nil
	}
	lm, _ := rawLifecycle.(map[string]any)
	state := strField(lm, "state")
	if state == "unloaded" {
		a.mu.Lock()
		delete(a.runtimeHostMCP, nativeID)
		a.mu.Unlock()
		return false, nil
	}
	if state != "ready" {
		return false, &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: "The ZCode session is starting or stopping; try again."}
	}
	rawRead, err := a.transport.Request(ctx, "session/read", map[string]any{"sessionId": nativeID}, 20*time.Second)
	if err != nil {
		return false, err
	}
	readState := decodeReadState(rawRead)
	if readState != nil && readState.Session != nil && readState.Session.Status != "" && readState.Session.Status != "idle" {
		return false, &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: "Native session is not idle; refusing to attach."}
	}
	a.mu.Lock()
	proj := a.projectors[nativeID]
	delete(a.projectors, nativeID)
	a.mu.Unlock()
	if proj != nil {
		proj.Dispose()
	}
	if _, err := a.transport.Request(ctx, "session/lifecycle/stop", map[string]any{"sessionId": nativeID}, 30*time.Second); err != nil {
		return false, err
	}
	a.mu.Lock()
	delete(a.runtimeHostMCP, nativeID)
	a.mu.Unlock()
	return false, nil
}

func (a *ZcodeAdapter) adoptNativeSession(ctx context.Context, rec *SessionRecord, nativeID string, wantHistory bool) error {
	unverified, err := a.prepareRuntimeHostMCP(ctx, rec, nativeID)
	if err != nil {
		return err
	}
	resumeParams := map[string]any{"sessionId": nativeID}
	if len(rec.HostMCPServers) > 0 {
		resumeParams["mcpServers"] = rec.HostMCPServers
	}
	a.mu.Lock()
	adoptHook := a.beforeAdoptResume
	a.mu.Unlock()
	if adoptHook != nil {
		adoptHook(rec.SessionID)
	}
	rawResumed, err := a.transport.Request(ctx, "session/resume", resumeParams, 30*time.Second)
	if err != nil {
		var innerErr *InnerError
		if errors.As(err, &innerErr) && innerErr.Code == -32004 {
			return &ServiceError{DomainCode: string(proxysdk.DomainNativeSessionNotFound), Message: "ZCode no longer has this native session."}
		}
		return err
	}
	if unverified {
		return &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: "ZCode could not confirm the Gian tools for this session."}
	}
	a.mu.Lock()
	a.runtimeHostMCP[nativeID] = HostMCPFingerprint(rec.HostMCPServers)
	a.mu.Unlock()
	if resumedState := decodeReadState(rawResumed); resumedState != nil && a.opts.ModelFacts != nil {
		a.opts.ModelFacts.Update(resumedState.Settings)
	}

	rawRead, err := a.transport.Request(ctx, "session/read", map[string]any{"sessionId": nativeID}, 20*time.Second)
	if err != nil {
		return err
	}
	readState := decodeReadState(rawRead)
	if readState == nil {
		return &ServiceError{DomainCode: string(proxysdk.DomainNativeSessionNotFound), Message: "ZCode returned no state for the native session."}
	}
	if readState.Session != nil && readState.Session.Status != "" && readState.Session.Status != "idle" {
		return &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: "Native session is not idle; refusing to attach."}
	}
	if readState.Protocol != nil {
		if readState.Protocol.Name != InnerProtocolName || readState.Protocol.Version != InnerProtocolVersion {
			return &ServiceError{
				DomainCode: string(proxysdk.DomainIncompatibleProtocol),
				Message:    fmt.Sprintf("ZCode runtime protocol must be %s/%d.", InnerProtocolName, InnerProtocolVersion),
			}
		}
	}
	confirmed := confirmedSettingsFrom(readState)
	a.registry.SetConfirmedSettings(rec.SessionID, confirmed)
	rec.ConfirmedNativeSettings = confirmed
	if a.opts.ModelFacts != nil {
		a.opts.ModelFacts.Update(readState.Settings)
	}
	if err := a.attachProjector(ctx, rec); err != nil {
		return err
	}
	// History is opt-in and belongs to the replay stream only.
	rec.ReplayHistory = wantHistory
	a.registry.MarkOwned(rec)
	return nil
}

func (a *ZcodeAdapter) attachProjector(ctx context.Context, rec *SessionRecord) error {
	proj := NewSessionProjector(ProjectorServices{
		TraceEvents:       a.opts.Getenv("GIAN_ZCODE_TRACE_EVENTS") == "1",
		GianSessionID:     rec.SessionID,
		NativeSessionID:   rec.NativeSessionID,
		NextSequence:      func() int { return a.nextSequence(rec.SessionID) },
		Emit:              func(n OuterNotification) { a.emit(n) },
		OnTerminalWriting: func(turnID string) { a.registry.SetTerminalFinalizingIfActive(rec.SessionID, turnID) },
		OnTerminal:        func(outcome TerminalOutcome) { a.handleTurnTerminal(rec.NativeSessionID, outcome) },
	})
	proj.SetStreamID(rec.StreamID)

	a.mu.Lock()
	if curProj := a.projectors[rec.NativeSessionID]; curProj != nil && curProj.services.GianSessionID != rec.SessionID {
		a.mu.Unlock()
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionBusy),
			Message:    fmt.Sprintf("Native session %s is already attached to another Gian session.", rec.NativeSessionID),
		}
	}
	a.projectors[rec.NativeSessionID] = proj
	a.mu.Unlock()

	_, err := a.transport.Request(ctx, "session/subscribe", map[string]any{
		"sessionId":       rec.NativeSessionID,
		"deliveryKind":    "desktop-continuous",
		"includeSnapshot": true,
	}, 20*time.Second)
	if err != nil {
		a.mu.Lock()
		delete(a.projectors, rec.NativeSessionID)
		a.mu.Unlock()
		return err
	}
	return nil
}

func (a *ZcodeAdapter) snapshot(rec *SessionRecord) proxysdk.Session {
	stateName := "idle"
	switch rec.State {
	case StateRunningOwned:
		stateName = "running"
	case StateWaitingInteraction:
		stateName = "waiting_interaction"
	case StateQuarantined:
		stateName = "stale"
	}
	createdAt := rec.CreatedAt
	updatedAt := rec.UpdatedAt
	if !isValidISO8601Timestamp(updatedAt) {
		updatedAt = NowISO()
	}
	if !isValidISO8601Timestamp(createdAt) {
		createdAt = updatedAt
	}
	return proxysdk.Session{
		ToolProfile:   rec.ToolProfile,
		ID:            rec.SessionID,
		NativeSession: &proxysdk.NativeSessionID{ID: rec.NativeSessionID},
		StreamID:      rec.StreamID,
		State:         stateName,
		SessionConfig: proxysdk.ConfigMap{},
		CreatedAt:     createdAt,
		UpdatedAt:     updatedAt,
	}
}

func (a *ZcodeAdapter) sessionGet(params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	rec, err := a.registry.RequireSession(sessionID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"session": a.snapshot(rec)}, nil
}

func (a *ZcodeAdapter) v4Command(ctx context.Context, env map[string]any, timeout time.Duration) (map[string]any, error) {
	req := make(map[string]any, len(env)+1)
	for k, v := range env {
		req[k] = v
	}
	req["issuedAt"] = time.Now().UnixMilli()
	raw, err := a.transport.Request(ctx, "v4/command", req, timeout)
	if err != nil {
		return nil, err
	}
	m, _ := raw.(map[string]any)
	if ack, ok := m["ack"].(map[string]any); ok {
		return ack, nil
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

func (a *ZcodeAdapter) modelVocabulary(providerID, modelID string) ([]string, string, bool) {
	a.mu.Lock()
	catState := a.catalogModelState
	a.mu.Unlock()
	var settings *InnerSettings
	if catState != nil {
		settings = catState.Settings
	} else if a.opts.ModelFacts != nil {
		if cur := a.opts.ModelFacts.Current(); cur != nil {
			settings = cur.Settings
		}
	}
	for _, m := range availableModelsFrom(settings) {
		if m.Ref.ProviderID == providerID && m.Ref.ModelID == modelID {
			if m.Reasoning != nil {
				if m.Reasoning.Enabled != nil && !*m.Reasoning.Enabled {
					return []string{}, "", true
				}
				if m.Reasoning.Levels != nil {
					levels := make([]string, 0, len(m.Reasoning.Levels))
					for _, l := range m.Reasoning.Levels {
						levels = append(levels, l.Value)
					}
					return levels, m.Reasoning.DefaultLevel, true
				}
			}
			return nil, "", false
		}
	}
	return nil, "", false
}

func hasConfirmedModel(m *ConfirmedModelRef) bool {
	return m != nil && m.ProviderID != "" && m.ModelID != "" && m.ProviderID != "zcode-unconfigured"
}

func (a *ZcodeAdapter) applyTurnConfig(ctx context.Context, rec *SessionRecord, cfg map[string]any) (ConfirmedNativeSettings, error) {
	prev := rec.ConfirmedNativeSettings.Clone()
	confirmed := prev.Clone()

	restore := func() {
		if hasConfirmedModel(prev.Model) {
			m := map[string]any{
				"providerId": prev.Model.ProviderID,
				"modelId":    prev.Model.ModelID,
			}
			if prev.ThoughtLevel != "" {
				m["options"] = map[string]any{"reasoningLevel": prev.ThoughtLevel}
			}
			_, _ = a.transport.Request(ctx, "session/setModel", map[string]any{
				"sessionId": rec.NativeSessionID,
				"model":     m,
			}, 0)
		}
		if prev.Mode != "" {
			_, _ = a.transport.Request(ctx, "session/setMode", map[string]any{
				"sessionId": rec.NativeSessionID,
				"mode":      prev.Mode,
			}, 0)
		}
	}

	rawModel, hasModel := cfg["model"]
	rawThink, hasThink := cfg["thinking"]
	fallbackApplied := false

	// Audit #1 (Signed-out session post-login recovery): if the session was opened
	// while signed out (so it has no confirmed model) and this turn did not pass
	// an explicit model, refresh/query the live model catalog and fall back to its
	// default model so session/setModel and sendText options succeed after login.
	if !hasModel && !hasConfirmedModel(confirmed.Model) {
		catState := a.effectiveCatalogModelState()
		if catState == nil || len(availableModelsFrom(catState.Settings)) == 0 {
			if loaded, lerr := a.readModelCatalog(ctx); lerr == nil && loaded != nil && len(availableModelsFrom(loaded.Settings)) > 0 {
				a.mu.Lock()
				a.catalogModelState = loaded
				a.mu.Unlock()
				if a.opts.ModelFacts != nil {
					a.opts.ModelFacts.Update(loaded.Settings)
				}
				catState = loaded
			}
		}
		if catState != nil && len(availableModelsFrom(catState.Settings)) > 0 {
			reqProv, _ := cfg["provider"].(string)
			if _, chosen, serr := selectCatalogModel(catState.Settings, CatalogSelection{ProviderID: reqProv}); serr == nil && chosen.Ref != nil {
				confirmed.Model = &ConfirmedModelRef{
					ProviderID: chosen.Ref.ProviderID,
					ModelID:    chosen.Ref.ModelID,
				}
				fallbackApplied = true
			}
		}
	}

	if hasModel || hasThink || fallbackApplied {
		var modelStr string
		if hasModel {
			s, ok := rawModel.(string)
			if !ok {
				return ConfirmedNativeSettings{}, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "model config must be a string."}
			}
			modelStr = s
		}
		var thinkStr string
		if hasThink {
			s, ok := rawThink.(string)
			if !ok || s == "" {
				return ConfirmedNativeSettings{}, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "thinking config must be a non-empty string."}
			}
			thinkStr = s
		}

		if hasModel {
			pid, mid, derr := DecodeModelValue(modelStr)
			if derr != nil {
				return ConfirmedNativeSettings{}, derr
			}
			if prov, ok := cfg["provider"].(string); ok && prov != "" && prov != pid {
				return ConfirmedNativeSettings{}, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "Provider and model config values do not match."}
			}
			a.mu.Lock()
			catState := a.catalogModelState
			a.mu.Unlock()
			if catState == nil || len(availableModelsFrom(catState.Settings)) == 0 {
				loaded, lerr := a.readModelCatalog(ctx)
				if lerr != nil {
					return ConfirmedNativeSettings{}, lerr
				}
				a.mu.Lock()
				a.catalogModelState = loaded
				a.mu.Unlock()
				if a.opts.ModelFacts != nil {
					a.opts.ModelFacts.Update(loaded.Settings)
				}
				catState = loaded
			}
			known := false
			for _, m := range availableModelsFrom(catState.Settings) {
				if m.Ref.ProviderID == pid && m.Ref.ModelID == mid {
					known = true
					break
				}
			}
			if !known {
				return ConfirmedNativeSettings{}, &ServiceError{
					DomainCode: string(proxysdk.DomainConfigValueInvalid),
					Message:    fmt.Sprintf("Unknown model %s/%s.", pid, mid),
				}
			}
			confirmed.Model = &ConfirmedModelRef{ProviderID: pid, ModelID: mid}
		}

		if !hasConfirmedModel(confirmed.Model) {
			return ConfirmedNativeSettings{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    "thinking was requested but the runtime has no current model; send model and thinking together.",
			}
		}

		levels, defLevel, hasVocab := a.modelVocabulary(confirmed.Model.ProviderID, confirmed.Model.ModelID)
		effectiveLevel := thinkStr
		if effectiveLevel == "" {
			effectiveLevel = confirmed.ThoughtLevel
		}
		if thinkStr != "" && hasVocab && !slices.Contains(levels, thinkStr) {
			return ConfirmedNativeSettings{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf(`Reasoning level "%s" is not supported by %s/%s.`, thinkStr, confirmed.Model.ProviderID, confirmed.Model.ModelID),
			}
		}
		if thinkStr == "" && (hasModel || fallbackApplied) && effectiveLevel != "" && hasVocab && !slices.Contains(levels, effectiveLevel) {
			effectiveLevel = defLevel
		}
		if effectiveLevel == "" && hasVocab && len(levels) > 0 && defLevel != "" {
			effectiveLevel = defLevel
		}
		if effectiveLevel != "" && hasVocab && !slices.Contains(levels, effectiveLevel) {
			return ConfirmedNativeSettings{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf(`Reasoning level "%s" is not supported by %s/%s.`, effectiveLevel, confirmed.Model.ProviderID, confirmed.Model.ModelID),
			}
		}

		selection := map[string]any{
			"providerId": confirmed.Model.ProviderID,
			"modelId":    confirmed.Model.ModelID,
		}
		if effectiveLevel != "" {
			selection["options"] = map[string]any{"reasoningLevel": effectiveLevel}
		}
		unchanged := hasConfirmedModel(prev.Model) &&
			prev.Model.ProviderID == confirmed.Model.ProviderID &&
			prev.Model.ModelID == confirmed.Model.ModelID &&
			prev.ThoughtLevel == effectiveLevel
		if !unchanged {
			rawSet, err := a.transport.Request(ctx, "session/setModel", map[string]any{
				"sessionId": rec.NativeSessionID,
				"model":     selection,
			}, 0)
			if err != nil {
				restore()
				var innerErr *InnerError
				if errors.As(err, &innerErr) {
					return ConfirmedNativeSettings{}, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: innerErr.Message}
				}
				return ConfirmedNativeSettings{}, err
			}
			confirmed.ThoughtLevel = effectiveLevel
			confirmed.Model.ReasoningLevel = effectiveLevel
			if setState := decodeReadState(rawSet); setState != nil && a.opts.ModelFacts != nil {
				a.opts.ModelFacts.Update(setState.Settings)
			}
		}
	}

	approval, _ := cfg["approval_mode"].(string)
	if rec.ToolProfile == proxysdk.HostOnly {
		approval = "plan"
	}
	if approval != "" && approval != confirmed.Mode {
		_, err := a.transport.Request(ctx, "session/setMode", map[string]any{
			"sessionId": rec.NativeSessionID,
			"mode":      approval,
		}, 0)
		if err != nil {
			restore()
			var innerErr *InnerError
			if errors.As(err, &innerErr) {
				return ConfirmedNativeSettings{}, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: innerErr.Message}
			}
			return ConfirmedNativeSettings{}, err
		}
		confirmed.Mode = approval
	}
	return confirmed, nil
}

func buildSendPayload(input []any) (string, []InnerAttachmentRef, error) {
	var attachments []InnerAttachmentRef
	var textParts []string
	var trailingTask string
	var pendingSkills []string

	for _, raw := range input {
		item, _ := raw.(map[string]any)
		t := strField(item, "type")
		switch t {
		case "text":
			if txt, ok := item["text"].(string); ok {
				if trailingTask == "" {
					trailingTask = txt
				} else {
					trailingTask += "\n" + txt
				}
			}
		case "skill":
			name := strField(item, "name")
			if name == "" {
				return "", nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "skill input requires a name."}
			}
			pendingSkills = append(pendingSkills, name)
		case "localImage", "localFile":
			var sz *int64
			if n, ok := nonNegInt64(item["size"]); ok {
				sz = &n
			}
			val, err := ValidateLocalAttachment(t, strField(item, "path"), strField(item, "name"), strField(item, "mime"), sz)
			if err != nil {
				return "", nil, err
			}
			attachments = append(attachments, val.Ref)
		default:
			if t == "" {
				t = "unknown"
			}
			return "", nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("Unsupported input type for ZCode: %s.", t)}
		}
	}
	for _, skill := range pendingSkills {
		textParts = append(textParts, BuildManualSkillPrompt(skill, trailingTask))
		trailingTask = ""
	}
	if trailingTask != "" {
		textParts = append(textParts, trailingTask)
	}
	text := strings.Join(textParts, "\n\n")
	if text == "" && len(attachments) == 0 {
		return "", nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "Turn input resolved to neither text nor attachments."}
	}
	return text, attachments, nil
}

func (a *ZcodeAdapter) sendTextCommand(
	ctx context.Context,
	nativeSessionID, text string,
	attachments []InnerAttachmentRef,
	delivery, commandID, clientID string,
	modelSel map[string]any,
) (map[string]any, error) {
	payload := map[string]any{
		"text":              text,
		"requestedDelivery": delivery,
	}
	if len(attachments) > 0 {
		payload["attachments"] = attachments
	}
	if modelSel != nil {
		payload["modelSelection"] = modelSel
	}
	ack, err := a.v4Command(ctx, map[string]any{
		"commandId": commandID,
		"clientId":  clientID,
		"sessionId": nativeSessionID,
		"type":      "sendText",
		"payload":   payload,
	}, 60*time.Second)
	if err != nil {
		return nil, err
	}
	status := strField(ack, "status")
	if status != "accepted" && status != "duplicate" && status != "noop" {
		rc := strField(ack, "reasonCode")
		if rc == "" {
			rc = "unknown"
		}
		if delivery == "guide" && strings.Contains(rc, "guide.attachmentsUnsupported") {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "ZCode guide routing cannot carry attachments."}
		}
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("ZCode rejected the sendText command (%s: %s).", status, rc),
			Retryable:  status == "stale",
		}
	}
	return ack, nil
}

func (a *ZcodeAdapter) turnStart(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	turnID, err := requireStringField(params, "turnId")
	if err != nil {
		return nil, err
	}
	a.registry.WaitIfTerminalFinalizing(sessionID)
	rec, err := a.registry.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}

	input, _ := params["input"].([]any)
	cfg, _ := params["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}

	// Check turn idempotency/CONFLICT before SESSION_BUSY so retrying an
	// accepted/completed turn returns idempotently and mismatched reuse fails CONFLICT.
	fp := FingerprintTurn(input, cfg)
	observed, oerr := a.turns.Observe(sessionID, streamID, turnID, fp)
	if oerr != nil {
		return nil, oerr
	}
	if observed == "duplicate" {
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
	}
	// The Host can dispatch the next queue entry as soon as it reads
	// turn.failed, before the exit callback evicts this route. Reject
	// before binding the new turn so recovery reuses its reservation.
	if rec.State == StateQuarantined || a.transport.IsProcessDead() {
		a.turns.Forget(sessionID, streamID, turnID)
		return nil, staleRuntime()
	}
	if rec.ActiveTurnID != "" {
		a.turns.Forget(sessionID, streamID, turnID)
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: "A turn is already active."}
	}

	confirmed, err := a.applyTurnConfig(ctx, rec, cfg)
	if err != nil {
		a.turns.Forget(sessionID, streamID, turnID)
		return nil, err
	}

	text, attachments, err := buildSendPayload(input)
	if err != nil {
		a.turns.Forget(sessionID, streamID, turnID)
		return nil, err
	}

	a.mu.Lock()
	proj := a.projectors[rec.NativeSessionID]
	a.mu.Unlock()
	if proj != nil {
		proj.BindTurn(turnID, "")
	}
	a.registry.MarkRunning(rec, turnID, "")

	var modelSel map[string]any
	if confirmed.Model != nil {
		modelSel = map[string]any{
			"providerId": confirmed.Model.ProviderID,
			"modelId":    confirmed.Model.ModelID,
		}
		if confirmed.ThoughtLevel != "" {
			modelSel["options"] = map[string]any{"reasoningLevel": confirmed.ThoughtLevel}
		}
	}

	_, sendErr := a.sendTextCommand(
		ctx,
		rec.NativeSessionID,
		text,
		attachments,
		"startNow",
		CommandIDFor([]any{"sendText", sessionID, turnID}),
		"gian:"+sessionID,
		modelSel,
	)
	if sendErr != nil {
		if proj != nil {
			proj.ClearTurn()
		}
		a.turns.Forget(sessionID, streamID, turnID)
		if cur := a.registry.Get(sessionID); cur != nil && cur.ActiveTurnID == turnID {
			a.registry.MarkIdle(cur)
		}
		var innerErr *InnerError
		if errors.As(sendErr, &innerErr) && innerErr.Code == -32004 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionError), Message: "ZCode reported the session as not active."}
		}
		return nil, sendErr
	}

	a.registry.SetConfirmedSettings(sessionID, confirmed)
	a.turns.MarkAccepted(sessionID, streamID, turnID)
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
}

func (a *ZcodeAdapter) clearInterruptWatchdog(sessionID string) {
	a.mu.Lock()
	if t := a.interruptWatchdogs[sessionID]; t != nil {
		t.Stop()
		delete(a.interruptWatchdogs, sessionID)
	}
	a.mu.Unlock()
}

func (a *ZcodeAdapter) turnInterrupt(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	turnID, err := requireStringField(params, "turnId")
	if err != nil {
		return nil, err
	}
	a.registry.WaitIfTerminalFinalizing(sessionID)
	rec, err := a.registry.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	if rec.ActiveTurnID != turnID {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainTurnNotFound), Message: fmt.Sprintf("Turn %s is not active.", turnID)}
	}

	a.mu.Lock()
	proj := a.projectors[rec.NativeSessionID]
	a.mu.Unlock()

	stop := func(guard string) (map[string]any, error) {
		payload := map[string]any{}
		guardTag := "unguarded"
		if guard != "" {
			payload["expectedForegroundExecutionId"] = guard
			guardTag = guard
		}
		return a.v4Command(ctx, map[string]any{
			"commandId": CommandIDFor([]any{"stop", sessionID, turnID, guardTag}),
			"clientId":  "gian:" + sessionID,
			"sessionId": rec.NativeSessionID,
			"type":      "stop",
			"payload":   payload,
		}, 20*time.Second)
	}

	if proj != nil {
		proj.MarkInterruptAccepted()
	}
	guard := ""
	if proj != nil {
		guard = proj.ActiveForegroundExecutionID()
	}
	ack, serr := stop(guard)
	if serr == nil && strField(ack, "status") == "noop" && guard != "" {
		if cur := a.registry.Get(sessionID); cur != nil && cur.ActiveTurnID == turnID {
			ack, serr = stop("")
		}
	}
	if serr != nil {
		if cur := a.registry.Get(sessionID); cur != nil && cur.ActiveTurnID == turnID && proj != nil {
			proj.ClearInterruptRequest()
		}
		return nil, serr
	}
	status := strField(ack, "status")
	if status != "accepted" && status != "duplicate" && status != "noop" {
		if cur := a.registry.Get(sessionID); cur != nil && cur.ActiveTurnID == turnID && proj != nil {
			proj.ClearInterruptRequest()
		}
		rc := strField(ack, "reasonCode")
		if rc == "" {
			rc = "unknown"
		}
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("ZCode did not stop the turn (%s: %s).", status, rc),
			Retryable:  status == "stale",
		}
	}

	if cur := a.registry.Get(sessionID); cur != nil && cur.ActiveTurnID == turnID {
		a.mu.Lock()
		if a.interruptWatchdogs[sessionID] == nil {
			nativeID := rec.NativeSessionID
			a.interruptWatchdogs[sessionID] = time.AfterFunc(a.opts.InterruptDeadline, func() {
				a.mu.Lock()
				delete(a.interruptWatchdogs, sessionID)
				a.mu.Unlock()
				latest := a.registry.Get(sessionID)
				if latest == nil || latest.ActiveTurnID != turnID {
					return
				}
				if a.opts.OnDiagnostic != nil {
					a.opts.OnDiagnostic(map[string]any{
						"kind":      "interrupt-terminal-missing",
						"sessionId": sessionID,
						"turnId":    turnID,
						"ack":       status,
					})
				}
				if proj == nil || !proj.FinalizeInterruptedLocally() {
					a.handleTurnTerminal(nativeID, TerminalOutcome{GianTurnID: turnID})
				}
			})
		}
		a.mu.Unlock()
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
}

func (a *ZcodeAdapter) turnSteer(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	turnID, err := requireStringField(params, "turnId")
	if err != nil {
		return nil, err
	}
	a.registry.WaitIfTerminalFinalizing(sessionID)
	rec, err := a.registry.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	if rec.ActiveTurnID != turnID {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainTurnNotFound),
			Message:    fmt.Sprintf("No active turn %s to steer; ZCode guide routing only applies to a running turn.", turnID),
		}
	}
	input, _ := params["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if strField(item, "type") != "text" {
			return nil, &ServiceError{
				DomainCode: "INVALID_PARAMS",
				Message:    "ZCode guide routing is text-only (guide.attachmentsUnsupported); attachments cannot steer a running turn.",
			}
		}
	}
	text, _, err := buildSendPayload(input)
	if err != nil {
		return nil, err
	}
	if text == "" {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "Steer input resolved to empty text."}
	}
	_, err = a.sendTextCommand(
		ctx,
		rec.NativeSessionID,
		text,
		nil,
		"guide",
		CommandIDFor([]any{"steer", sessionID, turnID, text}),
		"gian:"+sessionID,
		nil,
	)
	if err != nil {
		return nil, err
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
}

func (a *ZcodeAdapter) handlePermissionReverseRequest(params map[string]any, transportID string) ReverseAnswer {
	nativeSessionID := strField(params, "sessionId")
	requestID := strField(params, "requestId")
	a.mu.Lock()
	proj := a.projectors[nativeSessionID]
	a.mu.Unlock()
	if nativeSessionID == "" || proj == nil || requestID == "" {
		return ReverseAnswer{
			Error: &InnerErrorShape{
				Code:    proxysdk.CodeMethodNotFound,
				Message: "interaction/requestPermission has no relayable Gian turn.",
			},
		}
	}
	if rec := a.registry.ByNativeSession(nativeSessionID); rec != nil && rec.ToolProfile == proxysdk.HostOnly {
		decision := "deny"
		active := proj.ActiveNativeTurnID()
		name := strField(params, "toolName")
		for _, server := range rec.HostMCPServers {
			if proxysdk.HostMCPName(name, strField(server, "name")) && rec.State == StateRunningOwned && active != "" && active == strField(params, "turnId") {
				opts, _ := params["options"].([]any)
				for _, raw := range opts {
					opt, _ := raw.(map[string]any)
					resp, _ := opt["response"].(map[string]any)
					if opt["kind"] == "allow_once" && resp["decision"] == "allow" {
						decision = "allow"
						break
					}
				}
			}
		}
		return ReverseAnswer{Result: map[string]any{"decision": decision}}
	}
	entry := proj.HandlePermissionRequest(params, func(e *PendingInteractionEntry) {
		a.deferInteraction(e, nativeSessionID, proj, transportID)
	})
	if entry == nil {
		return ReverseAnswer{
			Error: &InnerErrorShape{
				Code:    proxysdk.CodeMethodNotFound,
				Message: "No faithfully round-trippable action set for this permission request.",
			},
		}
	}
	return ReverseAnswer{Defer: true}
}

func (a *ZcodeAdapter) handleUserInputReverseRequest(params map[string]any, transportID string) ReverseAnswer {
	nativeSessionID := strField(params, "sessionId")
	requestID := strField(params, "requestId")
	a.mu.Lock()
	proj := a.projectors[nativeSessionID]
	a.mu.Unlock()
	if nativeSessionID == "" || proj == nil || requestID == "" {
		return ReverseAnswer{
			Error: &InnerErrorShape{
				Code:    proxysdk.CodeMethodNotFound,
				Message: "interaction/requestUserInput has no relayable Gian turn.",
			},
		}
	}
	entry := proj.HandleUserInputRequest(params, func(e *PendingInteractionEntry) {
		a.deferInteraction(e, nativeSessionID, proj, transportID)
	})
	if entry == nil {
		return ReverseAnswer{
			Error: &InnerErrorShape{
				Code:    proxysdk.CodeMethodNotFound,
				Message: "No faithfully relayable question set for this user input request.",
			},
		}
	}
	return ReverseAnswer{Defer: true}
}

func (a *ZcodeAdapter) deferInteraction(
	entry *PendingInteractionEntry,
	nativeSessionID string,
	proj *SessionProjector,
	transportID string,
) ReverseAnswer {
	rec := a.registry.ByNativeSession(nativeSessionID)
	gianSessionID := ""
	gianStreamID := ""
	if rec != nil {
		gianSessionID = rec.SessionID
		gianStreamID = rec.StreamID
		a.registry.MarkWaitingInteraction(rec)
	}
	activeGianTurnID := entry.GianTurnID
	if activeGianTurnID == "" && proj != nil {
		activeGianTurnID = proj.ActiveGianTurnID()
	}
	key := pendingInteractionKey(gianSessionID, gianStreamID, entry.InteractionID)
	a.mu.Lock()
	a.pendingInteractions[key] = &pendingInteraction{
		gianSessionID:   gianSessionID,
		gianStreamID:    gianStreamID,
		gianTurnID:      activeGianTurnID,
		serverRequestID: transportID,
		respond:         entry.Respond,
	}
	a.mu.Unlock()
	return ReverseAnswer{Defer: true}
}

func (a *ZcodeAdapter) interactionRespond(params map[string]any) (any, error) {
	if !a.opts.InteractionEnabled {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "interaction capability is not declared."}
	}
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	turnID, err := requireStringField(params, "turnId")
	if err != nil {
		return nil, err
	}
	responseID, err := requireStringField(params, "responseId")
	if err != nil {
		return nil, err
	}
	interactionID, err := requireStringField(params, "interactionId")
	if err != nil {
		return nil, err
	}
	actionID, err := requireStringField(params, "actionId")
	if err != nil {
		return nil, err
	}
	values, _ := params["values"].(map[string]any)
	if values == nil {
		values = map[string]any{}
	}
	rec, err := a.registry.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}

	// Scope interaction response ledger per (sessionId, streamId, responseId),
	// keeping in-flight attempts separate from committed responses so a retry
	// never receives accepted:true if validation or delivery fails.
	scopedKey := sessionID + "\x00" + streamID + "\x00" + responseID
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"interactionId": interactionID,
		"turnId":        turnID,
		"actionId":      actionID,
		"values":        values,
	})
	status, prevRes, berr := a.responses.Begin(scopedKey, string(fpBytes))
	if berr != nil {
		return nil, berr
	}
	if status == "duplicate" || status == "joined" {
		return prevRes, nil
	}

	failAttempt := func(ferr error) (any, error) {
		a.responses.Abort(scopedKey, ferr)
		return nil, ferr
	}

	// Atomically validate and claim the pending interaction keyed by
	// (sessionId, streamId, interactionId) under a.mu so concurrent sessions
	// with identical interactionIds never collide and concurrent responders
	// with distinct responseIds can never double-resolve one interaction.
	pendKey := pendingInteractionKey(sessionID, streamID, interactionID)
	a.mu.Lock()
	pend := a.pendingInteractions[pendKey]
	proj := a.projectors[rec.NativeSessionID]
	if pend == nil || pend.resolved || pend.inFlight {
		a.mu.Unlock()
		return failAttempt(&ServiceError{DomainCode: string(proxysdk.DomainInteractionNotFound), Message: fmt.Sprintf("Interaction %s is not pending.", interactionID)})
	}
	if pend.gianSessionID != sessionID || pend.gianStreamID != streamID || pend.gianTurnID != turnID {
		a.mu.Unlock()
		return failAttempt(&ServiceError{DomainCode: string(proxysdk.DomainInteractionNotFound), Message: "Interaction belongs to a different session or turn."})
	}
	pend.inFlight = true
	a.mu.Unlock()

	nativeResp, rerr := pend.respond(actionID, values)
	if rerr != nil {
		a.mu.Lock()
		pend.inFlight = false
		a.mu.Unlock()
		var actErr *InteractionActionError
		if errors.As(rerr, &actErr) {
			return failAttempt(&ServiceError{DomainCode: string(proxysdk.DomainInteractionActionNotFound), Message: actErr.Message})
		}
		return failAttempt(rerr)
	}

	if err := a.transport.RespondToServer(pend.serverRequestID, nativeResp, nil); err != nil {
		a.mu.Lock()
		pend.inFlight = false
		a.mu.Unlock()
		return failAttempt(err)
	}

	// Coordinate interaction resolution atomically with turn terminalization in
	// SessionProjector: if the turn already ended while RespondToServer was in
	// flight, FinalizeTurn already emitted interaction.resolved(turn_ended) and
	// turn.completed, so we MUST NOT emit a duplicate interaction.resolved or
	// commit a stale accepted:true response.
	if proj == nil || !proj.TryResolveInteraction(interactionID, turnID, responseID, actionID) {
		a.mu.Lock()
		pend.resolved = true
		pend.inFlight = false
		delete(a.pendingInteractions, pendKey)
		a.mu.Unlock()
		return failAttempt(&ServiceError{
			DomainCode: string(proxysdk.DomainInteractionNotFound),
			Message:    fmt.Sprintf("Interaction %s was already resolved before the response completed.", interactionID),
		})
	}

	a.mu.Lock()
	pend.resolved = true
	pend.inFlight = false
	delete(a.pendingInteractions, pendKey)
	a.mu.Unlock()

	a.registry.ResumeFromWaitingInteraction(sessionID, turnID)
	res := proxysdk.InteractionRespondResult{
		Accepted:      true,
		InteractionID: interactionID,
		ResponseID:    responseID,
	}
	a.responses.Commit(scopedKey, res)
	return res, nil
}

func (a *ZcodeAdapter) nextSequence(sessionID string) int {
	a.seqMu.Lock()
	defer a.seqMu.Unlock()
	a.sessionSequence[sessionID]++
	return a.sessionSequence[sessionID]
}

func (a *ZcodeAdapter) sessionRename(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	name, ok := params["name"].(string)
	runes := []rune(name)
	if !ok || len(runes) == 0 || len(runes) > proxysdk.MaxSessionNameCodePoints {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "params.name must be 1-200 Unicode code points."}
	}
	rec, err := a.registry.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	ack, err := a.v4Command(ctx, map[string]any{
		"commandId": CommandIDFor([]any{"renameSession", sessionID, name}),
		"clientId":  "gian:" + sessionID,
		"sessionId": rec.NativeSessionID,
		"type":      "renameSession",
		"payload":   map[string]any{"title": name},
	}, 20*time.Second)
	if err != nil {
		return nil, err
	}
	status := strField(ack, "status")
	if status != "accepted" && status != "duplicate" && status != "noop" {
		rc := strField(ack, "reasonCode")
		if rc == "" {
			rc = "unknown"
		}
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: fmt.Sprintf("ZCode rejected the rename command (%s: %s).", status, rc)}
	}
	return proxysdk.OKResult{OK: true}, nil
}

type forkTarget struct {
	rowID        int
	entityID     string
	atRevision   int
	atLogEpoch   string
	nativeTurnID string
}

func (a *ZcodeAdapter) findForkRow(ctx context.Context, nativeSessionID, anchorType, sourceTurnID string) (*forkTarget, error) {
	const maxPages = 6
	var beforeRowID *int
	var scanned []map[string]any

	for page := 0; page < maxPages; page++ {
		req := map[string]any{"sessionId": nativeSessionID, "limit": 200}
		if beforeRowID != nil {
			req["beforeRowId"] = *beforeRowID
		}
		raw, err := a.transport.Request(ctx, "v4/conversation/rowsRange", req, 20*time.Second)
		if err != nil {
			return nil, err
		}
		rm, _ := raw.(map[string]any)
		rawRows, _ := rm["rows"].([]any)
		if len(rawRows) == 0 {
			break
		}
		pageRows := make([]map[string]any, 0, len(rawRows))
		for _, rr := range rawRows {
			if m, ok := rr.(map[string]any); ok {
				pageRows = append(pageRows, m)
			}
		}
		if page == 0 {
			scanned = pageRows
		} else {
			scanned = append(pageRows, scanned...)
		}
		if matchRow, matchTurn := matchForkAnchor(scanned, anchorType, sourceTurnID); matchRow != nil {
			atRev, okRev := asInt(rm["atRevision"])
			atEpoch, okEp := rm["atLogEpoch"].(string)
			if !okRev || !okEp {
				return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: "ZCode rowsRange returned no fork CAS watermark."}
			}
			rowID, _ := asInt(matchRow["rowId"])
			return &forkTarget{
				rowID:        rowID,
				entityID:     strField(matchRow, "entityId"),
				atRevision:   atRev,
				atLogEpoch:   atEpoch,
				nativeTurnID: matchTurn,
			}, nil
		}
		if hasMore, _ := rm["hasMore"].(bool); hasMore && len(pageRows) > 0 {
			if firstID, ok := asInt(pageRows[0]["rowId"]); ok {
				beforeRowID = &firstID
				continue
			}
		}
		break
	}
	msg := "No completed, forkable assistant turn was found in the conversation projection."
	if anchorType == "turn" {
		msg = fmt.Sprintf("No completed, forkable assistant turn matches sourceTurnId %s.", sourceTurnID)
	}
	return nil, &ServiceError{DomainCode: string(proxysdk.DomainForkBoundaryUnavailable), Message: msg}
}

func matchForkAnchor(rows []map[string]any, anchorType, sourceTurnID string) (map[string]any, string) {
	turnState := make(map[string]string)
	turnOf := func(row map[string]any) string {
		if pt := strField(row, "productTurnId"); pt != "" {
			return pt
		}
		return strField(row, "turnId")
	}
	for _, row := range rows {
		if strField(row, "kind") == "turnHeader" {
			if k := turnOf(row); k != "" {
				turnState[k] = strField(row, "state")
			}
		}
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if strField(row, "kind") != "assistantText" || strField(row, "state") != "complete" {
			continue
		}
		actions, _ := row["actions"].(map[string]any)
		if actions == nil || actions["canFork"] != true {
			continue
		}
		tid := turnOf(row)
		if tid == "" {
			continue
		}
		if turnState[tid] != "completedSuccess" || strField(row, "entityId") == "" {
			continue
		}
		if anchorType == "turn" {
			// v4 groups rows by the user message. A bubble identifies the
			// assistant entity, while older projections may carry both IDs.
			if sourceTurnID == "" || (sourceTurnID != tid && sourceTurnID != strField(row, "turnId") && sourceTurnID != strField(row, "entityId")) {
				continue
			}
			return row, sourceTurnID
		}
		return row, tid
	}
	return nil, ""
}

func (a *ZcodeAdapter) sessionFork(ctx context.Context, params map[string]any, extensions json.RawMessage) (any, error) {
	sourceSessionID, err := requireStringField(params, "sourceSessionId")
	if err != nil {
		return nil, err
	}
	sourceStreamID, err := requireStringField(params, "sourceStreamId")
	if err != nil {
		return nil, err
	}
	newSessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	anchorRaw, _ := params["anchor"].(map[string]any)
	anchorType := strField(anchorRaw, "type")
	if anchorType != "head" && anchorType != "turn" {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: `params.anchor.type must be "head" or "turn".`}
	}
	mcpServers, err := HostServicesToMCPServers(params["hostServices"])
	if err != nil {
		return nil, err
	}
	if isTranslationMode(nil, extensions) {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "ZCode proxy does not support gian.translation isolation mode."}
	}
	forkReqFp := FingerprintTurn(map[string]any{
		"sourceSessionId": sourceSessionID,
		"sourceStreamId":  sourceStreamID,
		"sessionId":       newSessionID,
		"anchor":          anchorRaw,
		"hostMcp":         HostMCPFingerprint(mcpServers),
	}, nil)
	if err := a.registry.EnsureReady(); err != nil {
		return nil, err
	}
	if existingChild := a.registry.Get(newSessionID); existingChild != nil {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Session %s already exists.", newSessionID),
		}
	}
	a.registry.WaitIfTerminalFinalizing(sourceSessionID)
	source, err := a.registry.RequireStream(sourceSessionID, sourceStreamID)
	if err != nil {
		return nil, err
	}
	if source.ToolProfile == proxysdk.HostOnly {
		return nil, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	if source.ActiveTurnID != "" {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: "Refusing to fork while a turn is active."}
	}
	var anchorTurnID string
	var anchorSourceTurnID string
	if anchorType == "turn" {
		anchorTurnID, err = requireStringField(anchorRaw, "turnId")
		if err != nil {
			return nil, err
		}
		anchorSourceTurnID, err = requireStringField(anchorRaw, "sourceTurnId")
		if err != nil {
			return nil, err
		}
	}

	anchorTag := "head"
	if anchorType == "turn" {
		anchorTag = anchorSourceTurnID
	}

	for attempt := 0; attempt < 2; attempt++ {
		target, err := a.findForkRow(ctx, source.NativeSessionID, anchorType, anchorSourceTurnID)
		if err != nil {
			return nil, err
		}
		ack, err := a.v4Command(ctx, map[string]any{
			"commandId":    CommandIDFor([]any{"forkAssistant", sourceSessionID, newSessionID, anchorTag}),
			"clientId":     "gian:" + sourceSessionID,
			"sessionId":    source.NativeSessionID,
			"baseRevision": target.atRevision,
			"baseLogEpoch": target.atLogEpoch,
			"type":         "forkAssistant",
			"payload": map[string]any{
				"target": map[string]any{
					"rowId":    target.rowID,
					"entityId": target.entityID,
				},
			},
		}, 30*time.Second)
		if err != nil {
			return nil, err
		}
		status := strField(ack, "status")
		if status == "stale" && attempt == 0 {
			continue
		}
		if status != "accepted" && status != "duplicate" {
			rc := strField(ack, "reasonCode")
			if rc == "" {
				rc = "unknown"
			}
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainForkBoundaryUnavailable),
				Message:    fmt.Sprintf("ZCode rejected the fork command (%s: %s).", status, rc),
			}
		}
		resMap, _ := ack["result"].(map[string]any)
		childNativeID := strField(resMap, "sessionId")
		if childNativeID == "" {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: "ZCode fork command returned no child session id."}
		}
		if a.opts.CheckNativeSessionOwner != nil {
			if err := a.opts.CheckNativeSessionOwner(childNativeID, newSessionID); err != nil {
				return nil, err
			}
		}
		a.mu.Lock()
		if _, exists := a.runtimeHostMCP[childNativeID]; !exists {
			a.runtimeHostMCP[childNativeID] = ""
		}
		a.mu.Unlock()

		rk, rkErr := a.RuntimeKey()
		if rkErr != nil {
			return nil, rkErr
		}
		rec, err := a.registry.BeginAttach(newSessionID, childNativeID, rk)
		if err != nil {
			return nil, err
		}
		a.registry.SetHostMCPServers(newSessionID, mcpServers)
		rec.HostMCPServers = mcpServers
		if err := a.adoptNativeSession(ctx, rec, childNativeID, false); err != nil {
			a.registry.DetachForce(rec)
			return nil, err
		}
		originTurnID := anchorTurnID
		if originTurnID == "" {
			a.mu.Lock()
			if m := a.nativeToGianTurns[sourceSessionID]; m != nil {
				originTurnID = m[target.nativeTurnID]
				if originTurnID == "" && m[target.entityID] != "" {
					originTurnID = m[target.entityID]
					target.nativeTurnID = target.entityID
				}
			}
			a.mu.Unlock()
		}
		if originTurnID == "" {
			originTurnID = target.nativeTurnID
		}
		origin := proxysdk.ForkOrigin{
			Kind:         "fork",
			SessionID:    sourceSessionID,
			TurnID:       originTurnID,
			SourceTurnID: target.nativeTurnID,
		}
		if latest := a.registry.Get(newSessionID); latest != nil {
			rec = latest
		}
		a.mu.Lock()
		a.forkRecords[newSessionID] = forkOriginRecord{
			fingerprint:     forkReqFp,
			origin:          origin,
			streamID:        rec.StreamID,
			nativeSessionID: rec.NativeSessionID,
		}
		a.mu.Unlock()
		return map[string]any{
			"session": a.snapshot(rec),
			"origin":  origin,
		}, nil
	}
	return nil, &ServiceError{DomainCode: string(proxysdk.DomainForkBoundaryUnavailable), Message: "ZCode fork projection moved repeatedly."}
}

func (a *ZcodeAdapter) sessionClose(params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	a.registry.WaitIfTerminalFinalizing(sessionID)
	rec, err := a.registry.Detach(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	proj := a.projectors[rec.NativeSessionID]
	delete(a.projectors, rec.NativeSessionID)
	delete(a.createFingerprints, sessionID)
	delete(a.forkRecords, sessionID)
	delete(a.nativeToGianTurns, sessionID)
	a.mu.Unlock()
	if proj != nil {
		proj.Dispose()
	}
	a.clearInterruptWatchdog(sessionID)
	a.turns.ForgetStream(sessionID, streamID)
	a.responses.ForgetStream(sessionID, streamID)
	return proxysdk.OKResult{OK: true}, nil
}

// CleanupOrphanedAttachment detaches an unpublished attachment strictly if the
// registry still holds the exact (sessionID, streamID) pair, ensuring a newer
// replacement session is never touched.
func (a *ZcodeAdapter) CleanupOrphanedAttachment(sessionID, streamID string) {
	a.cleanupOrphanedAttachment(sessionID, streamID, true)
}

func (a *ZcodeAdapter) cleanupOrphanedAttachment(sessionID, streamID string, persist bool) {
	if sessionID == "" || streamID == "" {
		return
	}
	var rec *SessionRecord
	if persist {
		rec = a.registry.DetachIfStream(sessionID, streamID)
	} else {
		rec = a.registry.DetachIfStreamNoPersist(sessionID, streamID)
	}
	if rec == nil {
		return
	}
	a.mu.Lock()
	proj := a.projectors[rec.NativeSessionID]
	a.mu.Unlock()
	if proj != nil && proj.StreamID() == streamID {
		a.mu.Lock()
		if a.projectors[rec.NativeSessionID] == proj {
			delete(a.projectors, rec.NativeSessionID)
		} else {
			proj = nil
		}
		a.mu.Unlock()
		if proj != nil {
			proj.Dispose()
		}
	}
	a.mu.Lock()
	if a.registry.Get(sessionID) == nil {
		delete(a.createFingerprints, sessionID)
		delete(a.nativeToGianTurns, sessionID)
	}
	if fr, ok := a.forkRecords[sessionID]; ok && fr.streamID == streamID {
		delete(a.forkRecords, sessionID)
	}
	a.mu.Unlock()
	a.clearInterruptWatchdog(sessionID)
	a.turns.ForgetStream(sessionID, streamID)
	a.responses.ForgetStream(sessionID, streamID)
}

func (a *ZcodeAdapter) sessionNativeList(ctx context.Context, params map[string]any) (any, error) {
	limit := 100
	if n, ok := asInt(params["limit"]); ok && n > 0 {
		limit = min(n, 500)
	}
	cursor := strField(params, "cursor")
	offset := 0
	if cursor != "" {
		dec, ok := decodeOffsetCursor(cursor)
		if !ok {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "cursor is not a valid native list cursor."}
		}
		offset = dec
	}
	req := map[string]any{"limit": 500}
	if cwd := strField(params, "cwd"); cwd != "" {
		req["workspace"] = map[string]any{"workspacePath": cwd, "workspaceKey": cwd}
	}
	raw, err := a.transport.Request(ctx, "session/list", req, 20*time.Second)
	if err != nil {
		return nil, err
	}
	rm, _ := raw.(map[string]any)
	rawSessions, _ := rm["sessions"].([]any)
	var summaries []proxysdk.NativeSessionSummary
	for _, rs := range rawSessions {
		sm, _ := rs.(map[string]any)
		if sm == nil {
			continue
		}
		if st := strField(sm, "status"); st != "" && !listableSessionStatuses[st] {
			continue
		}
		if sk := strField(sm, "sessionKind"); sk != "" && !adoptableSessionKinds[sk] {
			continue
		}
		nid := strField(sm, "sessionId")
		if a.registry.ByNativeSession(nid) != nil {
			continue
		}
		if a.opts.IsNativeSessionOwned != nil && a.opts.IsNativeSessionOwned(nid) {
			continue
		}
		entry := proxysdk.NativeSessionSummary{
			ID:          nid,
			DisplayName: strField(sm, "title"),
		}
		if ws, ok := sm["workspace"].(map[string]any); ok {
			entry.CWD = strField(ws, "workspacePath")
		}
		if ua, ok := nonNegInt64(sm["updatedAt"]); ok && ua > 0 {
			entry.UpdatedAt = time.UnixMilli(ua).UTC().Format("2006-01-02T15:04:05.000Z")
		}
		summaries = append(summaries, entry)
	}
	if offset > len(summaries) {
		offset = len(summaries)
	}
	end := min(offset+limit, len(summaries))
	page := summaries[offset:end]
	if page == nil {
		page = []proxysdk.NativeSessionSummary{}
	}
	var nextCursor *string
	if end < len(summaries) {
		c := encodeOffsetCursor(end)
		nextCursor = &c
	}
	return proxysdk.SessionNativeListResult{
		Sessions:   page,
		NextCursor: nextCursor,
	}, nil
}

func (a *ZcodeAdapter) sessionReplay(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	rec, err := a.registry.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	if !rec.ReplayHistory {
		return map[string]any{"replayStreamId": "replay:zcode:" + streamID + ":empty", "events": []any{}, "nextCursor": nil}, nil
	}
	limit := 200
	if n, ok := asInt(params["limit"]); ok && n > 0 {
		limit = min(n, 500)
	}
	cursor := strField(params, "cursor")
	offset := 0
	if cursor != "" {
		dec, ok := decodeOffsetCursor(cursor)
		if !ok {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "cursor is not a valid replay cursor."}
		}
		offset = dec
	}

	raw, err := a.transport.Request(ctx, "session/messages", map[string]any{"sessionId": rec.NativeSessionID}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	rm, _ := raw.(map[string]any)
	msgs, _ := rm["messages"].([]any)
	var lastMsg any = ""
	if len(msgs) > 0 {
		lastMsg = msgs[len(msgs)-1]
	}
	lastRaw, _ := proxysdk.MarshalCompactJSON(lastMsg)
	lastSum := sha256.Sum256(lastRaw)
	revision := fmt.Sprintf("%d:%s", len(msgs), hex.EncodeToString(lastSum[:])[:16])
	replayStreamID := fmt.Sprintf("replay:zcode:%s:%s:v1", rec.NativeSessionID, revision)

	events := BuildReplayEvents(sessionID, replayStreamID, rec.NativeSessionID, msgs, "delta")
	if offset > len(events) {
		offset = len(events)
	}
	end := min(offset+limit, len(events))
	page := events[offset:end]
	if page == nil {
		page = []map[string]any{}
	}
	var nextCursor *string
	if end < len(events) {
		c := encodeOffsetCursor(end)
		nextCursor = &c
	}
	return map[string]any{
		"replayStreamId": replayStreamID,
		"events":         page,
		"nextCursor":     nextCursor,
	}, nil
}

func (a *ZcodeAdapter) workspaceRefFor(cwd string) map[string]string {
	ws := cwd
	if ws == "" {
		ws = a.opts.CatalogWorkspace
	}
	return map[string]string{"workspacePath": ws, "workspaceKey": ws}
}

func customizationItemID(kind, name, extra string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + name + "\x00" + extra))
	return "ci1_" + hex.EncodeToString(sum[:])[:32]
}

func (a *ZcodeAdapter) customizationList(ctx context.Context, params map[string]any) (any, error) {
	kind := strField(params, "kind")
	cwd := strField(params, "cwd")
	switch kind {
	case "skill":
		return a.customizationSkills(ctx, cwd)
	case "mcp":
		return a.customizationMCP(ctx, cwd)
	case "hook":
		return proxysdk.CustomizationListResult{
			Kind:         "hook",
			Status:       "proxy_unsupported",
			Completeness: "none",
			ObservedAt:   NowISO(),
			Items:        []proxysdk.CustomizationItem{},
			Truncated:    false,
			Diagnostics: []proxysdk.CustomizationDiagnostic{{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "ZCode 0.16.9 exposes no hook enumeration method on the app-server; hook runs surface as transcript activities only.",
			}},
		}, nil
	default:
		k := kind
		if k == "" {
			k = "rule"
		}
		return proxysdk.CustomizationListResult{
			Kind:         k,
			Status:       "proxy_unsupported",
			Completeness: "none",
			ObservedAt:   NowISO(),
			Items:        []proxysdk.CustomizationItem{},
			Truncated:    false,
			Diagnostics: []proxysdk.CustomizationDiagnostic{{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: fmt.Sprintf("ZCode has no %s customization concept.", k),
			}},
		}, nil
	}
}

func (a *ZcodeAdapter) customizationSkills(ctx context.Context, cwd string) (proxysdk.CustomizationListResult, error) {
	raw, err := a.transport.Request(ctx, "skills/referenceCatalog", map[string]any{
		"workspace": a.workspaceRefFor(cwd),
	}, 20*time.Second)
	if err != nil {
		return proxysdk.CustomizationListResult{}, err
	}
	rm, _ := raw.(map[string]any)
	rawSkills, _ := rm["skills"].([]any)
	limit := min(len(rawSkills), proxysdk.MaxCustomizationItems)
	items := make([]proxysdk.CustomizationItem, 0, limit)
	for _, rs := range rawSkills[:limit] {
		sm, _ := rs.(map[string]any)
		name := strField(sm, "name")
		path := strField(sm, "path")
		rawScope := strField(sm, "scope")
		scopeLevel := "unknown"
		originKind := "user_file"
		switch rawScope {
		case "workspace":
			scopeLevel = "workspace"
			originKind = "project_file"
		case "user":
			scopeLevel = "user"
			originKind = "user_file"
		case "plugin":
			originKind = "plugin"
		}
		nativeStatus := ""
		if sm["enabled"] == false {
			nativeStatus = "disabled"
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:           customizationItemID("skill", name, path),
			Kind:         "skill",
			Name:         name,
			Description:  strField(sm, "description"),
			NativeType:   "skill",
			NativeStatus: nativeStatus,
			Activation:   "enabled",
			Scope:        proxysdk.CustomizationScope{Level: scopeLevel, Root: path},
			Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: path, Label: strField(sm, "pluginName")},
			Discovery:    proxysdk.CustomizationDiscovery{Method: "provider_api"},
			Skill: &proxysdk.SkillCustomization{
				Format:         "agent-skill",
				EntryPath:      path,
				Invocation:     name,
				UserInvocable:  proxysdk.BoolPtr(true),
				ModelInvocable: proxysdk.BoolPtr(true),
			},
		})
	}
	return proxysdk.CustomizationListResult{
		Kind:         "skill",
		Status:       "ok",
		Completeness: "effective",
		ObservedAt:   NowISO(),
		Items:        items,
		Truncated:    len(rawSkills) > len(items),
		Diagnostics:  []proxysdk.CustomizationDiagnostic{},
	}, nil
}

func (a *ZcodeAdapter) customizationMCP(ctx context.Context, cwd string) (proxysdk.CustomizationListResult, error) {
	raw, err := a.transport.Request(ctx, "mcp/list", map[string]any{
		"workspace": a.workspaceRefFor(cwd),
		"mode":      "status",
	}, 20*time.Second)
	if err != nil {
		return proxysdk.CustomizationListResult{}, err
	}
	rm, _ := raw.(map[string]any)
	statuses, _ := rm["statuses"].(map[string]any)
	names := make([]string, 0, len(statuses))
	for k := range statuses {
		names = append(names, k)
	}
	sort.Strings(names)
	limit := min(len(names), proxysdk.MaxCustomizationItems)

	activationFor := map[string]string{
		"connected":    "enabled",
		"disabled":     "disabled",
		"untrusted":    "pending_trust",
		"failed":       "invalid",
		"connecting":   "unknown",
		"disconnected": "unknown",
	}

	items := make([]proxysdk.CustomizationItem, 0, limit)
	for _, name := range names[:limit] {
		sm, _ := statuses[name].(map[string]any)
		tr := strField(sm, "transport")
		if tr == "" {
			tr = "stdio"
		}
		rawSt := strField(sm, "status")
		act := activationFor[rawSt]
		if act == "" {
			act = "unknown"
		}
		tc, hasTC := asInt(sm["toolCount"])
		var tcPtr *int
		if hasTC {
			tcPtr = &tc
		}
		mcpTr := tr
		if mcpTr == "sse" {
			mcpTr = "http"
		}
		targetSummary := ""
		if act == "enabled" {
			targetSummary = name
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:           customizationItemID("mcp", name, tr),
			Kind:         "mcp",
			Name:         name,
			Description:  fmt.Sprintf("%d tools", tc),
			NativeType:   tr,
			NativeStatus: rawSt,
			Activation:   act,
			Scope:        proxysdk.CustomizationScope{Level: "user"},
			Origin:       proxysdk.CustomizationOrigin{Kind: "unknown", Label: name},
			Discovery:    proxysdk.CustomizationDiscovery{Method: "provider_api"},
			MCP: &proxysdk.MCPCustomization{
				Transport:     mcpTr,
				TargetSummary: targetSummary,
				ToolCount:     tcPtr,
			},
		})
	}
	return proxysdk.CustomizationListResult{
		Kind:         "mcp",
		Status:       "ok",
		Completeness: "configured",
		ObservedAt:   NowISO(),
		Items:        items,
		Truncated:    len(names) > len(items),
		Diagnostics:  []proxysdk.CustomizationDiagnostic{},
	}, nil
}

func (a *ZcodeAdapter) customizationDetail(ctx context.Context, params map[string]any) (any, error) {
	kind := strField(params, "kind")
	id := strField(params, "id")
	cwd := strField(params, "cwd")
	if kind == "skill" || kind == "mcp" {
		var list proxysdk.CustomizationListResult
		var err error
		if kind == "skill" {
			list, err = a.customizationSkills(ctx, cwd)
		} else {
			list, err = a.customizationMCP(ctx, cwd)
		}
		if err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			if item.ID == id {
				raw, _ := proxysdk.MarshalCompactJSON(item)
				text := string(raw)
				trunc := len(text) > 16000
				if trunc {
					text = proxysdk.TruncateUTF8Bytes(text, 16000)
				}
				return proxysdk.CustomizationDetailResult{
					Kind:        kind,
					ID:          id,
					Status:      "ok",
					ObservedAt:  NowISO(),
					Text:        text,
					Truncated:   trunc,
					Diagnostics: []proxysdk.CustomizationDiagnostic{},
				}, nil
			}
		}
		return proxysdk.CustomizationDetailResult{
			Kind:       kind,
			ID:         id,
			Status:     "unavailable",
			ObservedAt: NowISO(),
			Text:       "",
			Truncated:  false,
			Diagnostics: []proxysdk.CustomizationDiagnostic{{
				Code:    "PROVIDER_INSPECTION_FAILED",
				Message: fmt.Sprintf("No %s customization matches %s.", kind, id),
			}},
		}, nil
	}
	k := kind
	if k == "" {
		k = "rule"
	}
	return proxysdk.CustomizationDetailResult{
		Kind:       k,
		ID:         id,
		Status:     "unavailable",
		ObservedAt: NowISO(),
		Text:       "",
		Truncated:  false,
		Diagnostics: []proxysdk.CustomizationDiagnostic{{
			Code:    "PROVIDER_INSPECTION_FAILED",
			Message: fmt.Sprintf("ZCode 0.16.9 exposes no %s detail surface.", k),
		}},
	}, nil
}

func (a *ZcodeAdapter) shutdown() (any, error) {
	a.mu.Lock()
	a.stopping = true
	for sid, t := range a.interruptWatchdogs {
		t.Stop()
		delete(a.interruptWatchdogs, sid)
	}
	projs := make([]*SessionProjector, 0, len(a.projectors))
	for k, proj := range a.projectors {
		if proj != nil {
			projs = append(projs, proj)
		}
		delete(a.projectors, k)
	}
	a.mu.Unlock()
	for _, proj := range projs {
		proj.Dispose()
	}
	a.registry.ClearAllTerminalFinalizing()
	_ = a.transport.Stop()
	return proxysdk.OKResult{OK: true}, nil
}

// ErrorMapper converts ZCode errors into canonical JSON-RPC error objects.
func ErrorMapper(err error) proxysdk.JSONRPCErrorObject {
	if err == nil {
		return proxysdk.JSONRPCErrorObject{Code: proxysdk.CodeInternalError, Message: "Unknown error."}
	}
	var wireErr *proxysdk.WireRequestError
	if errors.As(err, &wireErr) {
		return proxysdk.JSONRPCErrorObject{
			Code:    wireErr.Code,
			Message: proxysdk.RedactSensitiveText(wireErr.Message),
		}
	}
	var svcErr *ServiceError
	if errors.As(err, &svcErr) {
		if svcErr.DomainCode == "METHOD_NOT_FOUND" {
			return proxysdk.JSONRPCErrorObject{
				Code:    proxysdk.CodeMethodNotFound,
				Message: proxysdk.RedactSensitiveText(svcErr.Message),
			}
		}
		if svcErr.DomainCode == "INVALID_PARAMS" {
			return proxysdk.JSONRPCErrorObject{
				Code:    proxysdk.CodeInvalidParams,
				Message: proxysdk.RedactSensitiveText(svcErr.Message),
				Data: proxysdk.JSONRPCErrorData{
					DomainCode: "INVALID_PARAMS",
					Retryable:  false,
					Details:    map[string]any{},
				},
			}
		}
		return proxysdk.JSONRPCErrorObject{
			Code:    proxysdk.CodeDomainError,
			Message: proxysdk.RedactSensitiveText(svcErr.Message),
			Data: proxysdk.JSONRPCErrorData{
				DomainCode: proxysdk.DomainCode(svcErr.DomainCode),
				Retryable:  svcErr.Retryable,
				Details:    map[string]any{},
			},
		}
	}
	var innerErr *InnerError
	if errors.As(err, &innerErr) {
		return proxysdk.JSONRPCErrorObject{
			Code:    proxysdk.CodeDomainError,
			Message: proxysdk.RedactSensitiveText(innerErr.Message),
			Data: proxysdk.JSONRPCErrorData{
				DomainCode: proxysdk.DomainRuntimeError,
				Retryable:  false,
				Details:    map[string]any{"innerCode": innerErr.Code},
			},
		}
	}
	return proxysdk.DefaultErrorMapper(err)
}

func decodeReadState(raw any) *InnerReadState {
	if raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var rs InnerReadState
	if err := json.Unmarshal(b, &rs); err != nil {
		return nil
	}
	return &rs
}

func confirmedSettingsFrom(rs *InnerReadState) ConfirmedNativeSettings {
	var out ConfirmedNativeSettings
	if rs == nil || rs.Settings == nil {
		return out
	}
	if rs.Settings.Model != nil && rs.Settings.Model.Current != nil {
		c := rs.Settings.Model.Current
		if c.ProviderID != "" && c.ModelID != "" && c.ProviderID != "zcode-unconfigured" {
			ref := &ConfirmedModelRef{ProviderID: c.ProviderID, ModelID: c.ModelID}
			if c.Options != nil && c.Options.ReasoningLevel != "" {
				ref.ReasoningLevel = c.Options.ReasoningLevel
				out.ThoughtLevel = c.Options.ReasoningLevel
			}
			out.Model = ref
		}
	}
	if out.ThoughtLevel == "" && rs.Settings.ThoughtLevel != nil && rs.Settings.ThoughtLevel.Current != "" {
		out.ThoughtLevel = rs.Settings.ThoughtLevel.Current
	}
	if rs.Settings.Permission != nil && rs.Settings.Permission.Mode != "" {
		out.Mode = rs.Settings.Permission.Mode
	}
	return out
}

func requireStringField(m map[string]any, key string) (string, error) {
	if m == nil {
		return "", &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("params.%s must be a non-empty string.", key)}
	}
	s, ok := m[key].(string)
	if !ok || s == "" {
		return "", &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("params.%s must be a non-empty string.", key)}
	}
	return s, nil
}

func encodeOffsetCursor(offset int) string {
	raw, _ := proxysdk.MarshalCompactJSON(map[string]int{"offset": offset})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeOffsetCursor(cursor string) (int, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return -1, false
	}
	var parsed struct {
		Offset *int `json:"offset"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Offset == nil || *parsed.Offset < 0 {
		return -1, false
	}
	return *parsed.Offset, true
}

func hashFileSHA256(file string) (string, error) {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("Runtime entry %s is not a regular file.", file)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func hashTreeSHA256(root string) (string, error) {
	type fileHash struct {
		rel    string
		digest string
	}
	var files []fileHash
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(raw)
		files = append(files, fileHash{rel: filepath.ToSlash(rel), digest: hex.EncodeToString(sum[:])})
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	h := sha256.New()
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", f.rel, f.digest)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
