package grok

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// DefaultInterruptDeadline bounds how long an interrupted Grok turn may take
// to settle before the wedged child process is force-stopped.
const DefaultInterruptDeadline = 10 * time.Second

// DefaultIdleStopTimeout bounds how long an idle attached Grok child process
// stays alive before being stopped (the next turn auto-recovers via resume).
const DefaultIdleStopTimeout = 10 * time.Minute

// ProxyOptions configures the Grok Build gian.proxy handler.
type ProxyOptions struct {
	BinaryPath        string
	DataDir           string
	Env               []string
	Getenv            func(string) string
	Emit              proxysdk.NotificationSink
	InterruptDeadline time.Duration
	IdleStopTimeout   time.Duration // >0 overrides timeout; <0 disables idle stop; 0 uses env or DefaultIdleStopTimeout
}

var (
	interjectMissingRe = regexp.MustCompile(`(?i)session not found`)
	deleteParamRe      = regexp.MustCompile(`(?i)missing field.*sessionId|sessionId`)
	validSandbox       = []string{"workspace", "read-only", "strict", "off"}
	validPermMode      = []string{"default", "acceptEdits", "auto", "always_approve", "plan"}
)

type elicitField struct {
	kind     string // "string" | "boolean"
	required bool
	options  []string
	minLen   *int
	maxLen   *int
}

type grokPendingInteraction struct {
	interactionID string
	kind          string // "permission" | "question" | "plan" | "elicit"
	optionByAct   map[string]string
	elicitFields  map[string]elicitField
	permReplyCh   chan acp.PermissionResponse
	extReplyCh    chan map[string]any
	publishing    bool
	published     bool
	pubDone       chan struct{}
	resolved      bool
	resolvedEmit  bool
	cancelOutcome string
}

func grokCancelExtPayload(kind string) map[string]any {
	if kind == "elicit" {
		return map[string]any{"action": "cancel", "cancelled": true}
	}
	return map[string]any{"outcome": "cancelled", "cancelled": true}
}

// grokEarly is a part of a turn that came before turn.started was out: an
// update of the CLI, or a question or an approval.
type grokEarly struct {
	update map[string]any
	scope  proxysdk.TurnScope
	intID  string
	data   proxysdk.InteractionRequestedData
}

type grokActiveTurn struct {
	turnID             string
	sourceTurnID       string
	promptIndex        int
	contentOpen        map[string]string // active contentId -> kind
	contentText        map[string]string // active contentId -> accumulated text
	contentJSONLen     map[string]int    // active contentId -> JSON-encoded string bytes
	contentSeg         map[string]int    // base contentId -> current segment ordinal
	activityOpen       map[string]string
	interactions       map[string]*grokPendingInteraction
	cancelled          bool
	finished           bool
	publishingStart    bool
	early              []grokEarly // in the order it came; only while publishingStart
	publishingResp     int
	deferredFinish     bool
	deferredStopReason string
	deferredErr        *proxysdk.DomainError
	interruptTimer     *time.Timer
	done               chan struct{}
}

func hasPendingGrokInteractionLocked(turn *grokActiveTurn) bool {
	if turn == nil {
		return false
	}
	for _, pi := range turn.interactions {
		if !pi.resolved {
			return true
		}
	}
	return false
}

// dropEarlyLocked lets go of all that waited for a turn that never started.
func (turn *grokActiveTurn) dropEarlyLocked() {
	turn.early = nil
	for _, pi := range turn.interactions {
		pi.resolved = true
		select {
		case pi.permReplyCh <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
		select {
		case pi.extReplyCh <- grokCancelExtPayload(pi.kind):
		default:
		}
	}
}

type grokCompletedTurn struct {
	TurnID       string
	SourceTurnID string
	PromptIndex  int
}

type grokSession struct {
	id                    string
	nativeSessionID       string
	streamID              string
	cwd                   string
	state                 string
	toolProfile           proxysdk.ToolProfile
	sandboxProfile        string
	permMode              string
	model                 string
	effort                string
	client                *acp.Client
	clientGen             int64
	admittedMCP           *AdmittedHostMCP
	turnedOffMCP          []string
	blocked               bool
	blockedReason         string
	recoverable           bool
	idleStopped           bool
	reattaching           chan struct{}
	idleTimer             *time.Timer
	backgroundTasks       map[string]bool
	nativeConfigOptions   []acp.ConfigOption
	suppressLoadUpdates   bool
	configShape           string // "" | "nested" | "flat"
	createFingerprint     string
	structuralFingerprint string
	isSidechat            bool
	parentSessionID       string
	resumeRef             string
	anchor                proxysdk.SidechatAnchor
	createdAt             string
	updatedAt             string
	lastError             *string

	activeTurn     *grokActiveTurn
	promptCount    int
	finishedTurns  []grokCompletedTurn
	capturingLoad  bool
	replayStreamID string
	replayEvents   []proxysdk.ReplayEvent
	replaySeq      int
	replayTurnOpen bool
	replayTurnID   string
	closing        bool
	terminalBusy   int
	terminalDone   chan struct{}
}

type grokModel struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name"`
	Desc    string `json:"description"`
	Meta    *struct {
		ReasoningEffort  string `json:"reasoningEffort"`
		ReasoningEfforts []struct {
			ID      string `json:"id"`
			Value   string `json:"value"`
			Label   string `json:"label"`
			Default bool   `json:"default"`
		} `json:"reasoningEfforts"`
	} `json:"_meta"`
}

type grokForkEntry struct {
	fingerprint string
	result      proxysdk.SessionForkResult
}

// Proxy implements proxysdk.Handler for @gian/grok-proxy (`grok`).
type Proxy struct {
	opts              ProxyOptions
	getenv            func(string) string
	orderedSink       *eventorder.OrderedStreamSink
	notifier          *proxysdk.Notifier
	seqs              *proxysdk.StreamSequencer
	sidechat          *proxysdk.OpaqueSidechatResumeStore
	interruptDeadline time.Duration
	idleStopTimeout   time.Duration
	intSeq            atomic.Int64

	mu              sync.Mutex
	initialized     bool
	protocolVersion string
	interjectOK     bool
	renameOK        bool
	deleteOK        bool
	auxClient       *acp.Client
	models          []grokModel
	currentModel    string
	lastCatalogRev  string
	sessions        map[string]*grokSession
	byNative        map[string]*grokSession
	turnFingerpr    map[string]string
	respLedger      map[string]string
	forkLedger      map[string]grokForkEntry
	replaySnap      map[string]struct {
		streamID string
		events   []proxysdk.ReplayEvent
	}
}

// NewProxy constructs a pure-Go Grok Build proxy handler backed by internal/acp.
func NewProxy(opts ProxyOptions) (*Proxy, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	seqs := proxysdk.NewStreamSequencer()
	store, err := proxysdk.NewOpaqueSidechatResumeStore(opts.DataDir)
	if err != nil {
		return nil, err
	}
	orderedSink := eventorder.NewOrderedStreamSink(opts.Emit)
	interruptDeadline := opts.InterruptDeadline
	if interruptDeadline <= 0 {
		if raw := strings.TrimSpace(getenv("GIAN_GROK_INTERRUPT_DEADLINE_MS")); raw != "" {
			if ms, perr := strconv.Atoi(raw); perr == nil && ms > 0 {
				interruptDeadline = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if interruptDeadline <= 0 {
		interruptDeadline = DefaultInterruptDeadline
	}
	var idleStopTimeout time.Duration
	if opts.IdleStopTimeout > 0 {
		idleStopTimeout = opts.IdleStopTimeout
	} else if opts.IdleStopTimeout < 0 {
		idleStopTimeout = 0
	} else {
		idleStopTimeout = DefaultIdleStopTimeout
		if raw := strings.TrimSpace(getenv("GIAN_GROK_IDLE_TIMEOUT_MS")); raw != "" {
			if ms, perr := strconv.Atoi(raw); perr == nil && ms >= 0 {
				idleStopTimeout = time.Duration(ms) * time.Millisecond
			}
		}
	}
	return &Proxy{
		opts:              opts,
		getenv:            getenv,
		orderedSink:       orderedSink,
		notifier:          proxysdk.NewNotifier(orderedSink.Emit, seqs),
		seqs:              seqs,
		sidechat:          store,
		interruptDeadline: interruptDeadline,
		idleStopTimeout:   idleStopTimeout,
		sessions:          make(map[string]*grokSession),
		byNative:          make(map[string]*grokSession),
		turnFingerpr:      make(map[string]string),
		respLedger:        make(map[string]string),
		forkLedger:        make(map[string]grokForkEntry),
		replaySnap: make(map[string]struct {
			streamID string
			events   []proxysdk.ReplayEvent
		}),
	}, nil
}

// Dispatch handles a gian.proxy JSON-RPC 2.0 request.
func (p *Proxy) Dispatch(ctx context.Context, req proxysdk.WireRequest, respond proxysdk.RespondFunc) error {
	res, err := p.handle(ctx, req)
	respond(res, err)
	return nil
}

// Close shuts down all supervised Grok ACP children cleanly.
func (p *Proxy) Close() error {
	p.mu.Lock()
	var clients []*acp.Client
	if p.auxClient != nil {
		clients = append(clients, p.auxClient)
		p.auxClient = nil
	}
	for _, s := range p.sessions {
		p.clearIdleStopLocked(s)
		if s.activeTurn != nil && s.activeTurn.interruptTimer != nil {
			s.activeTurn.interruptTimer.Stop()
			s.activeTurn.interruptTimer = nil
		}
		if s.client != nil {
			clients = append(clients, s.client)
		}
	}
	p.sessions = make(map[string]*grokSession)
	p.byNative = make(map[string]*grokSession)
	p.mu.Unlock()

	for _, c := range clients {
		_ = c.Stop()
	}
	return nil
}

func (p *Proxy) newACPClient(cwd, sandbox string, admitted *AdmittedHostMCP, diskNames []string, restrictUserMCP bool, hostOnly bool) *acp.Client {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	var owner *acp.Client
	owner = acp.NewClient(acp.ClientOptions{
		BinaryPath: p.opts.BinaryPath,
		Args:       BuildSpawnArgsWithProfile(admitted, diskNames, restrictUserMCP, hostOnly),
		CWD:        cwd,
		Env:        ChildEnv(p.opts.Env, p.getenv, sandbox),
		ClientInfo: acp.ClientInfo{Name: OriginClientID, Version: PluginVersion},
		InitMeta:   map[string]any{"clientIdentifier": OriginClientID},
		OnSessionUpdate: func(n acp.SessionNotification) {
			p.onSessionUpdate(owner, n)
		},
		OnNotification: func(method string, rawParams json.RawMessage) {
			p.onExtNotification(owner, method, rawParams)
		},
		PermissionHandler: func(req acp.PermissionRequest) acp.PermissionResponse {
			return p.onPermissionRequest(owner, req)
		},
		RequestHandler: func(method string, params json.RawMessage) (any, error) {
			return p.onReverseRequest(owner, method, params)
		},
		OnRuntimeStopped: func(err error, tail string) {
			p.onRuntimeStopped(owner, err, tail)
		},
	})
	return owner
}

func (p *Proxy) ensureAuxClient(ctx context.Context) (*acp.Client, error) {
	p.mu.Lock()
	cli := p.auxClient
	p.mu.Unlock()
	if cli != nil && cli.Running() {
		return cli, nil
	}
	cwd, _ := os.Getwd()
	newCli := p.newACPClient(cwd, "workspace", nil, nil, true, false)
	if _, err := newCli.EnsureStarted(ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if current := p.auxClient; current != nil && current.Running() {
		p.mu.Unlock()
		_ = newCli.Stop()
		return current, nil
	}
	p.auxClient = newCli
	p.mu.Unlock()
	return newCli, nil
}

func (p *Proxy) handle(ctx context.Context, req proxysdk.WireRequest) (any, error) {
	if req.Method == proxysdk.MethodInitialize {
		return p.handleInitialize(ctx, req.Params)
	}
	if req.Method == proxysdk.MethodShutdown {
		return proxysdk.OKResult{OK: true}, nil
	}
	p.mu.Lock()
	inited := p.initialized
	protoVer := p.protocolVersion
	interjectOK := p.interjectOK
	renameOK := p.renameOK
	deleteOK := p.deleteOK
	p.mu.Unlock()
	if !inited {
		return nil, proxysdk.ErrNotInitialized("initialize must be the first request.")
	}

	switch req.Method {
	case proxysdk.MethodCatalogList:
		return p.handleCatalogList(ctx)
	case proxysdk.MethodCatalogResolve:
		return p.handleCatalogResolve(ctx, req.Params)
	case proxysdk.MethodSessionCreate:
		return p.handleSessionCreate(ctx, req)
	case proxysdk.MethodSessionGet:
		return p.handleSessionGet(req.Params)
	case proxysdk.MethodSessionClose:
		return p.handleSessionClose(ctx, req.Params)
	case proxysdk.MethodSessionRename:
		if !renameOK {
			return nil, proxysdk.ErrCapabilityNotSupported("session.rename (x.ai/session/rename) was not confirmed on this Grok runtime.")
		}
		return p.handleSessionRename(ctx, req.Params)
	case proxysdk.MethodSessionNativeDelete:
		if !deleteOK {
			return nil, proxysdk.ErrCapabilityNotSupported("session.native.delete (x.ai/session/delete) was not confirmed on this Grok runtime.")
		}
		return p.handleSessionNativeDelete(ctx, req.Params)
	case proxysdk.MethodSessionNativeList:
		return p.handleSessionNativeList(ctx, req.Params)
	case proxysdk.MethodSessionReplay:
		return p.handleSessionReplay(req.Params)
	case proxysdk.MethodTurnStart:
		return p.handleTurnStart(ctx, req.Params)
	case proxysdk.MethodTurnSteer:
		if !interjectOK {
			return nil, proxysdk.ErrCapabilityNotSupported("turn.steer (x.ai/interject) was not confirmed on this Grok runtime.")
		}
		return p.handleTurnSteer(ctx, req.Params)
	case proxysdk.MethodTurnInterrupt:
		return p.handleTurnInterrupt(req.Params)
	case proxysdk.MethodInteractionRespond:
		return p.handleInteractionRespond(req.Params)
	case proxysdk.MethodSessionFork:
		return p.handleSessionFork(ctx, req.Params)
	case proxysdk.MethodSidechatCreate:
		return p.handleSidechatCreate(ctx, req.Params)
	case proxysdk.MethodSidechatResume:
		return p.handleSidechatResume(ctx, req.Params)
	case proxysdk.MethodSidechatClose:
		return p.handleSidechatClose(ctx, req.Params)
	case proxysdk.MethodRuntimeDiscover:
		if protoVer == proxysdk.ProtocolV21 {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeMethodNotFound, Message: "runtime.discover requires gian.proxy/2.2."}
		}
		return Discover(ctx, p.getenv)
	case proxysdk.MethodRuntimeProbe:
		if protoVer == proxysdk.ProtocolV21 {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeMethodNotFound, Message: "runtime.probe requires gian.proxy/2.2."}
		}
		var params proxysdk.RuntimeProbeParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Path == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid runtime.probe params."}
		}
		return Probe(ctx, params.Path, p.getenv)
	case proxysdk.MethodCustomizationList:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("customization.list requires gian.proxy/2.3.")
		}
		var params proxysdk.CustomizationListParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Kind == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid customization.list params."}
		}
		cli, cliGen, attachedID, attachedCWD, err := p.customizationClient(ctx)
		if err != nil {
			return nil, err
		}
		return ListCustomization(ctx, cli, cliGen, attachedID, attachedCWD, params), nil
	case proxysdk.MethodCustomizationDetail:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("customization.detail requires gian.proxy/2.3.")
		}
		var params proxysdk.CustomizationDetailParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Kind == "" || params.ID == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid customization.detail params."}
		}
		cli, cliGen, attachedID, attachedCWD, err := p.customizationClient(ctx)
		if err != nil {
			return nil, err
		}
		return DetailCustomization(ctx, cli, cliGen, attachedID, attachedCWD, params)
	case proxysdk.MethodAccountQuotaRead:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("account.quota.read requires gian.proxy/2.3.")
		}
		var params proxysdk.QuotaReadParams
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params.IdentityNonce) != 64 {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid quota parameters."}
		}
		cli, err := p.ensureAuxClient(ctx)
		if err != nil {
			return quotaFailure("unavailable", nil), nil
		}
		return ReadOfficialQuota(ctx, cli, p.getenv, params), nil
	default:
		return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeMethodNotFound, Message: fmt.Sprintf("Unknown method %q.", req.Method)}
	}
}

func (p *Proxy) customizationClient(ctx context.Context) (*acp.Client, int64, string, string, error) {
	p.mu.Lock()
	for _, s := range p.sessions {
		if !s.isSidechat && !s.blocked && s.client != nil && s.clientGen > 0 && s.client.ActiveGeneration() == s.clientGen {
			cli, gen, nid, cwd := s.client, s.clientGen, s.nativeSessionID, s.cwd
			p.mu.Unlock()
			return cli, gen, nid, cwd, nil
		}
	}
	p.mu.Unlock()
	cli, err := p.ensureAuxClient(ctx)
	if err != nil {
		return nil, 0, "", "", err
	}
	return cli, 0, "", "", nil
}

func (p *Proxy) handleInitialize(ctx context.Context, raw json.RawMessage) (proxysdk.InitializeResult, error) {
	p.mu.Lock()
	if p.initialized {
		p.mu.Unlock()
		return proxysdk.InitializeResult{}, proxysdk.ErrAlreadyInitialized("initialize can only be called once.")
	}
	p.mu.Unlock()

	var params proxysdk.InitializeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return proxysdk.InitializeResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid initialize params."}
	}
	if params.Protocol.Name != proxysdk.ProtocolName {
		return proxysdk.InitializeResult{}, proxysdk.ErrIncompatibleProtocol("gian.proxy/2.1, 2.2, or 2.3 is required.")
	}
	ver, ok := proxysdk.NegotiateVersion(params.Protocol.Versions, []string{proxysdk.ProtocolV23, proxysdk.ProtocolV22, proxysdk.ProtocolV21})
	if !ok {
		return proxysdk.InitializeResult{}, proxysdk.ErrIncompatibleProtocol("gian.proxy/2.1, 2.2, or 2.3 is required.")
	}

	// Live side-effect-free probes for Grok shell extension RPCs.
	interjectConfirmed := false
	renameConfirmed := false
	deleteConfirmed := false
	if cli, err := p.ensureAuxClient(ctx); err == nil {
		if initResp := cli.Negotiated(); initResp != nil && initResp.Meta != nil {
			p.observeModelsFromInitMeta(initResp.Meta)
		}
		if initResp := cli.Negotiated(); initResp != nil && initResp.Meta != nil && initResp.Meta["grokShell"] == true {
			_, perr := cli.Call(ctx, ToWireExtMethod("x.ai/interject"), map[string]any{
				"sessionId":      "gian-probe-missing-session",
				"text":           "probe",
				"interjectionId": "gian-probe",
			}, 5*time.Second)
			var rpcErr *acp.RPCError
			if errors.As(perr, &rpcErr) && rpcErr.Code == -32602 {
				combined := rpcErr.Message + "\n" + string(rpcErr.Data)
				if interjectMissingRe.MatchString(combined) {
					interjectConfirmed = true
				}
			}

			_, rerr := cli.Call(ctx, ToWireExtMethod("x.ai/session/rename"), map[string]any{
				"sessionId": "gian-probe-missing-session",
				"title":     "probe",
			}, 5*time.Second)
			var rRPCErr *acp.RPCError
			if errors.As(rerr, &rRPCErr) && (rRPCErr.Code == -32600 || rRPCErr.Code == -32602) {
				combined := rRPCErr.Message + "\n" + string(rRPCErr.Data)
				if interjectMissingRe.MatchString(combined) {
					renameConfirmed = true
				}
			}

			_, derr := cli.Call(ctx, ToWireExtMethod("x.ai/session/delete"), map[string]any{}, 5*time.Second)
			var dRPCErr *acp.RPCError
			if errors.As(derr, &dRPCErr) && dRPCErr.Code == -32602 {
				combined := dRPCErr.Message + "\n" + string(dRPCErr.Data)
				if deleteParamRe.MatchString(combined) {
					deleteConfirmed = true
				}
			}
		}
	}

	caps := map[string]int{
		proxysdk.CapInputLocalFile:           1,
		proxysdk.CapInputLocalImage:          1,
		proxysdk.CapSessionNativeList:        1,
		proxysdk.CapSessionReplay:            1,
		proxysdk.CapCatalogResolve:           1,
		proxysdk.CapIntegrationMCPStreamable: 1,
		proxysdk.CapInteraction:              1,
		proxysdk.CapEventReasoning:           1,
		proxysdk.CapEventPlan:                1,
		proxysdk.CapEventDiff:                1,
		proxysdk.CapEventUsage:               1,
		proxysdk.CapSidechat:                 1,
		proxysdk.CapSessionFork:              1,
		proxysdk.CapSessionForkAtTurn:        1,
	}
	if interjectConfirmed {
		caps[proxysdk.CapTurnSteer] = 1
	}
	if renameConfirmed {
		caps[proxysdk.CapSessionRename] = 1
	}
	if deleteConfirmed {
		caps[proxysdk.CapSessionNativeDelete] = 1
	}
	if ver == proxysdk.ProtocolV22 || ver == proxysdk.ProtocolV23 {
		caps[proxysdk.CapRuntimeDiscover] = 1
		caps[proxysdk.CapRuntimeProbe] = 1
	}
	if ver == proxysdk.ProtocolV23 {
		caps[proxysdk.CapCustomizationList] = 1
		caps[proxysdk.CapAccountQuotaRead] = 1
	}

	p.mu.Lock()
	p.initialized = true
	p.protocolVersion = ver
	p.interjectOK = interjectConfirmed
	p.renameOK = renameConfirmed
	p.deleteOK = deleteConfirmed
	p.mu.Unlock()

	return proxysdk.InitializeResult{
		Protocol:     proxysdk.ProtocolNegotiated{Name: proxysdk.ProtocolName, Version: ver},
		Plugin:       proxysdk.PluginIdentity{ID: PluginID, Name: PluginName, Version: PluginVersion},
		Process:      proxysdk.ProcessDescriptor{Scope: proxysdk.ProcessScopeSession},
		Capabilities: proxysdk.WithToolProfile(caps, proxysdk.Strict),
	}, nil
}

func (p *Proxy) buildCatalog(turnDraft proxysdk.ConfigMap) proxysdk.CatalogResult {
	p.mu.Lock()
	res := p.buildCatalogLocked(turnDraft)
	p.lastCatalogRev = res.CatalogRevision
	p.mu.Unlock()
	return res
}

func (p *Proxy) buildCatalogLocked(turnDraft proxysdk.ConfigMap) proxysdk.CatalogResult {
	models := append([]grokModel(nil), p.models...)
	curModel := p.currentModel

	options := make([]proxysdk.ConfigOption, 0, 4)
	special := &proxysdk.SpecialCatalogs{ApprovalMode: "permission_mode"}

	if len(models) > 0 {
		if curModel == "" {
			curModel = models[0].ModelID
		}
		if dm, ok := turnDraft["model"].(string); ok && dm != "" {
			curModel = dm
		}

		modelChoices := make([]proxysdk.ConfigChoice, 0, len(models))
		var selected *grokModel
		for i := range models {
			m := &models[i]
			dn := m.Name
			if dn == "" {
				dn = m.ModelID
			}
			modelChoices = append(modelChoices, proxysdk.ConfigChoice{Value: m.ModelID, DisplayName: dn, Description: m.Desc})
			if m.ModelID == curModel {
				selected = m
			}
		}
		if selected == nil {
			selected = &models[0]
			curModel = selected.ModelID
		}
		options = append(options, proxysdk.ConfigOption{
			ID: "model", DisplayName: "Model", Binding: "turn", Control: "select",
			Required: false, DefaultValue: curModel, Choices: modelChoices,
		})
		special.Model = "model"

		if selected.Meta != nil && len(selected.Meta.ReasoningEfforts) > 0 {
			effChoices := make([]proxysdk.ConfigChoice, 0, len(selected.Meta.ReasoningEfforts))
			defEff := ""
			for _, e := range selected.Meta.ReasoningEfforts {
				val := e.Value
				if val == "" {
					val = e.ID
				}
				lbl := e.Label
				if lbl == "" {
					lbl = val
				}
				effChoices = append(effChoices, proxysdk.ConfigChoice{Value: val, DisplayName: lbl})
				if e.Default || val == selected.Meta.ReasoningEffort {
					defEff = val
				}
			}
			if defEff == "" && len(effChoices) > 0 {
				defEff = fmt.Sprint(effChoices[0].Value)
			}
			options = append(options, proxysdk.ConfigOption{
				ID: "reasoning_effort", DisplayName: "Thinking", Binding: "turn", Control: "select",
				Required: false, DefaultValue: defEff, Choices: effChoices,
			})
			special.Thinking = "reasoning_effort"
		}
	}

	defPerm := "default"
	if pm, ok := turnDraft["permission_mode"].(string); ok && slices.Contains(validPermMode, pm) {
		defPerm = pm
	}
	options = append(options, proxysdk.ConfigOption{
		ID: "permission_mode", DisplayName: "Mode",
		Description: "Applies on the next turn. It does not change the turn that is already running.",
		Binding:     "turn", Control: "select", Required: false, DefaultValue: defPerm,
		Choices:     grokPermissionModeChoices(),
	})

	options = append(options, proxysdk.ConfigOption{
		ID: "sandbox_profile", DisplayName: "Sandbox",
		Description: "Chosen when the Grok process starts and fixed for that process.",
		Binding:     "session", Control: "select", Required: false, DefaultValue: "workspace",
		Choices: []proxysdk.ConfigChoice{
			{Value: "workspace", DisplayName: "Workspace"},
			{Value: "read-only", DisplayName: "Read only"},
			{Value: "strict", DisplayName: "Strict"},
			{Value: "off", DisplayName: "Off"},
		},
	})

	res := proxysdk.CatalogResult{
		Input: []proxysdk.InputDescriptor{
			{Type: "text"},
			{Type: "localFile"},
			{Type: "localImage"},
		},
		ConfigOptions:   options,
		SpecialCatalogs: special,
		Actions: []proxysdk.CatalogActionDescriptor{
			{ID: "sidechat.create", Supported: true},
			{ID: "session.fork", Supported: true},
			{ID: "session.fork.atTurn", Supported: true},
		},
		SlashCommands: []proxysdk.SlashCommand{},
	}
	res.CatalogRevision = stableGrokID("catalog", options, 20)
	return res
}

func (p *Proxy) handleCatalogList(_ context.Context) (proxysdk.CatalogResult, error) {
	return p.buildCatalog(nil), nil
}

func (p *Proxy) handleCatalogResolve(_ context.Context, raw json.RawMessage) (proxysdk.CatalogResolveResult, error) {
	var params proxysdk.CatalogResolveParams
	if err := json.Unmarshal(raw, &params); err != nil || params.CatalogRevision == "" {
		return proxysdk.CatalogResolveResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "catalogRevision is required."}
	}
	if sb, ok := params.SessionConfig["sandbox_profile"].(string); ok && sb != "" && !slices.Contains(validSandbox, sb) {
		return proxysdk.CatalogResolveResult{}, proxysdk.ErrConfigValueInvalid("Invalid sandbox_profile.")
	}
	cat := p.buildCatalog(params.TurnConfig)
	resTurn := proxysdk.ConfigMap{}
	for _, o := range cat.ConfigOptions {
		if o.Binding == "turn" {
			if _, ok := params.TurnConfig[o.ID]; !ok && o.DefaultValue != nil {
				resTurn[o.ID] = o.DefaultValue
			}
		}
	}
	resSess := proxysdk.ConfigMap{}
	if _, ok := params.SessionConfig["sandbox_profile"]; !ok {
		resSess["sandbox_profile"] = "workspace"
	}
	return proxysdk.CatalogResolveResult{
		CatalogResult: cat,
		ResolvedDefaults: proxysdk.ResolvedDefaults{
			SessionConfig: resSess,
			TurnConfig:    resTurn,
		},
	}, nil
}

func isGrokTranslationRequested(cfg proxysdk.ConfigMap, rawExt json.RawMessage) (bool, bool) {
	if rawVal, exists := cfg["gian.translation"]; exists {
		b, ok := rawVal.(bool)
		if !ok {
			return true, true
		}
		if b {
			return true, false
		}
	}
	if len(rawExt) > 0 {
		var ext struct {
			Gian struct {
				Translation bool `json:"translation"`
			} `json:"gian"`
		}
		if json.Unmarshal(rawExt, &ext) == nil && ext.Gian.Translation {
			return true, false
		}
	}
	return false, false
}

func grokContentFormat(kind string) string {
	if kind == "text" {
		return "markdown"
	}
	return ""
}

func normalizeGrokStopReason(raw string, cancelled bool) string {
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

func (p *Proxy) handleSessionCreate(ctx context.Context, req proxysdk.WireRequest) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionCreateParams
	if err := proxysdk.DecodeSessionCreate(req.Params, &params); err != nil {
		return proxysdk.SessionResult{}, err
	}
	if params.SessionID == "" || params.Workspace.CWD == "" || len(params.Workspace.Roots) == 0 {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, workspace.cwd, and workspace.roots are required."}
	}
	if requested, invalidType := isGrokTranslationRequested(params.Config, req.Extensions); requested {
		if invalidType {
			return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("gian.translation must be a boolean.")
		}
		return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("Isolated gian.translation sessions are not supported by grok-proxy.")
	}

	sandbox := "workspace"
	if sb, ok := params.Config["sandbox_profile"].(string); ok && sb != "" {
		if !slices.Contains(validSandbox, sb) {
			return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("Invalid sandbox_profile.")
		}
		sandbox = sb
	}

	admitted, err := AdmitHostStreamableHTTP(params.HostServices)
	if err != nil {
		return proxysdk.SessionResult{}, err
	}

	// Exclude rotated hostServices auth headers from structural fingerprint (GROK-P1-4)
	// while keeping exactFP to detect when credentials rotated and require a fresh child.
	structFPMap := map[string]any{
		"cwd": params.Workspace.CWD, "native": params.NativeSession, "config": params.Config,
		"hostServices": sanitizeGrokHostServicesForFingerprint(params.HostServices),
	}
	exactFPMap := map[string]any{
		"cwd": params.Workspace.CWD, "native": params.NativeSession, "config": params.Config, "hostServices": params.HostServices,
	}
	if params.ToolProfile != "" {
		structFPMap["toolProfile"] = params.ToolProfile
		exactFPMap["toolProfile"] = params.ToolProfile
	}
	structFPBytes, _ := proxysdk.MarshalCompactJSON(structFPMap)
	structuralFP := string(structFPBytes)
	exactFPBytes, _ := proxysdk.MarshalCompactJSON(exactFPMap)
	fp := string(exactFPBytes)

	p.mu.Lock()
	var prevSession *grokSession
	var oldClientToStop *acp.Client
	if existing, ok := p.sessions[params.SessionID]; ok {
		if existing.isSidechat {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session not found.")
		}
		if existing.structuralFingerprint != structuralFP {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrConflict("Session reused with different parameters.")
		}
		// Idempotent hit only when live, non-blocked, non-recoverable, and credentials did not rotate.
		if !existing.blocked && !existing.recoverable && existing.createFingerprint == fp {
			snap := p.serializeSessionLocked(existing)
			p.mu.Unlock()
			return proxysdk.SessionResult{Session: snap}, nil
		}
		if existing.activeTurn != nil && !existing.activeTurn.finished {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrSessionBusy("Cannot refresh session while a turn is active.", true)
		}
		prevSession = existing
	}
	p.mu.Unlock()

	hostOnly := params.ToolProfile == proxysdk.HostOnly
	restrictUserMCP := hostOnly || (admitted != nil && len(admitted.Servers) > 0)
	var diskNames []string
	if restrictUserMCP {
		diskNames = ScanDiskConfiguredMCPServers(params.Workspace.CWD, p.getenv)
	}
	cli := p.newACPClient(params.Workspace.CWD, sandbox, admitted, diskNames, restrictUserMCP, hostOnly)
	if _, err := cli.EnsureStarted(ctx); err != nil {
		return proxysdk.SessionResult{}, err
	}
	if initResp := cli.Negotiated(); initResp != nil && initResp.Meta != nil {
		p.observeModelsFromInitMeta(initResp.Meta)
	}
	cliGen := cli.ActiveGeneration()

	mcpServers, turnedOff := p.buildSessionMCPServers(ctx, cli, cliGen, diskNames, admitted, restrictUserMCP)

	now := time.Now().UTC().Format(time.RFC3339Nano)
	sess := &grokSession{
		id:                    params.SessionID,
		streamID:              proxysdk.NewUUID(),
		cwd:                   params.Workspace.CWD,
		state:                 "idle",
		toolProfile:           params.ToolProfile,
		sandboxProfile:        sandbox,
		permMode:              "default",
		client:                cli,
		clientGen:             cliGen,
		admittedMCP:           admitted,
		turnedOffMCP:          turnedOff,
		createFingerprint:     fp,
		structuralFingerprint: structuralFP,
		createdAt:             now,
		updatedAt:             now,
		replayStreamID:        "replay:grok:" + proxysdk.NewUUID(),
		replayEvents:          []proxysdk.ReplayEvent{},
	}

	// Determine whether to resume an existing native session (explicit nativeSession OR
	// credential-rotation / non-blocked refresh preserving the session's native ID).
	resumeNativeID := ""
	resumeHistory := ""
	if params.NativeSession != nil && params.NativeSession.ID != "" {
		resumeNativeID = params.NativeSession.ID
		resumeHistory = params.NativeSession.History
	} else if prevSession != nil && !prevSession.blocked && prevSession.nativeSessionID != "" {
		resumeNativeID = prevSession.nativeSessionID
		sess.model = prevSession.model
		sess.effort = prevSession.effort
		sess.permMode = prevSession.permMode
		sess.promptCount = prevSession.promptCount
		sess.finishedTurns = append([]grokCompletedTurn(nil), prevSession.finishedTurns...)
	}

	var rawSessionResp json.RawMessage
	if resumeNativeID != "" {
		sess.nativeSessionID = resumeNativeID
		// Register BEFORE session/load so load-time history replay is captured in full!
		sess.capturingLoad = resumeHistory == "replay"
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byNative[sess.nativeSessionID] = sess
		p.mu.Unlock()

		method := "session/resume"
		if resumeHistory == "replay" {
			method = "session/load"
		}
		rawSessionResp, err = cli.CallOnGeneration(ctx, cliGen, method, map[string]any{
			"sessionId":  resumeNativeID,
			"cwd":        params.Workspace.CWD,
			"mcpServers": mcpServers,
			"_meta":      map[string]any{"clientIdentifier": OriginClientID, "yoloMode": false, "autoMode": false},
		}, 20*time.Second)
		p.mu.Lock()
		sess.capturingLoad = false
		if sess.replayTurnOpen {
			p.appendReplayLocked(sess, proxysdk.NotifyTurnCompleted, sess.replayTurnID, proxysdk.TurnCompletedData{StopReason: "completed"})
			sess.replayTurnOpen = false
		}
		p.mu.Unlock()
		if err != nil {
			p.mu.Lock()
			if p.byNative[sess.nativeSessionID] == sess {
				delete(p.byNative, sess.nativeSessionID)
			}
			if prevSession != nil {
				if p.sessions[sess.id] == sess {
					p.sessions[prevSession.id] = prevSession
				}
				if prevSession.nativeSessionID != "" && p.byNative[prevSession.nativeSessionID] == nil {
					p.byNative[prevSession.nativeSessionID] = prevSession
				}
			} else {
				if p.sessions[sess.id] == sess {
					delete(p.sessions, sess.id)
				}
			}
			p.mu.Unlock()
			_ = cli.Stop()
			return proxysdk.SessionResult{}, mapGrokACPError(err, true)
		}
	} else {
		rawSessionResp, err = cli.CallOnGeneration(ctx, cliGen, "session/new", map[string]any{
			"cwd":        params.Workspace.CWD,
			"mcpServers": mcpServers,
			"_meta":      map[string]any{"clientIdentifier": OriginClientID, "yoloMode": false, "autoMode": false},
		}, 20*time.Second)
		if err != nil {
			_ = cli.Stop()
			return proxysdk.SessionResult{}, mapGrokACPError(err, false)
		}
		var newRes struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(rawSessionResp, &newRes)
		if newRes.SessionID == "" {
			_ = cli.Stop()
			return proxysdk.SessionResult{}, proxysdk.ErrRuntimeError("Grok session/new returned no sessionId.", true)
		}
		sess.nativeSessionID = newRes.SessionID
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byNative[sess.nativeSessionID] = sess
		p.mu.Unlock()
	}

	// Capture advertised models and configOptions if present in session response.
	p.observeSessionResponse(sess, rawSessionResp)

	// Layer 3 fail-closed MCP verification when Host MCP is admitted.
	if admitted != nil && len(admitted.Names) > 0 {
		if err := p.verifySessionMCPBoundary(ctx, cli, cliGen, sess.nativeSessionID, admitted, turnedOff); err != nil {
			p.mu.Lock()
			// P2-1: Always delete the failed candidate's byNative entry by pointer identity
			// (even when restoring prevSession whose nativeSessionID differs).
			if p.byNative[sess.nativeSessionID] == sess {
				delete(p.byNative, sess.nativeSessionID)
			}
			if prevSession != nil {
				if p.sessions[sess.id] == sess {
					p.sessions[prevSession.id] = prevSession
				}
				if prevSession.nativeSessionID != "" && p.byNative[prevSession.nativeSessionID] == nil {
					p.byNative[prevSession.nativeSessionID] = prevSession
				}
			} else {
				if p.sessions[sess.id] == sess {
					delete(p.sessions, sess.id)
				}
			}
			p.mu.Unlock()
			_ = cli.Stop()
			return proxysdk.SessionResult{}, err
		}
	}

	p.mu.Lock()
	if prevSession != nil {
		p.clearIdleStopLocked(prevSession)
		if prevSession.client != nil && prevSession.client != cli {
			oldClientToStop = prevSession.client
			prevSession.client = nil
			prevSession.clientGen = 0
		}
		// P2-1: Remove the replaced session's stale byNative entry by pointer identity
		// when a fresh replacement succeeds with a different nativeSessionID.
		if prevSession.nativeSessionID != "" &&
			prevSession.nativeSessionID != sess.nativeSessionID &&
			p.byNative[prevSession.nativeSessionID] == prevSession {
			delete(p.byNative, prevSession.nativeSessionID)
		}
	}
	p.scheduleIdleStopLocked(sess)
	snap := p.serializeSessionLocked(sess)
	p.mu.Unlock()
	if oldClientToStop != nil {
		_ = oldClientToStop.Stop()
	}
	return proxysdk.SessionResult{Session: snap}, nil
}

// buildSessionMCPServers applies Layer 2 MCP shadowing by querying Grok's
// pre-session catalog (`x.ai/mcp/list`), combining it with disk-configured MCP
// names, and emitting dead-endpoint shadow entries for every non-admitted server.
func (p *Proxy) buildSessionMCPServers(
	ctx context.Context,
	cli *acp.Client,
	cliGen int64,
	diskNames []string,
	admitted *AdmittedHostMCP,
	restrictUserMCP bool,
) ([]map[string]any, []string) {
	if !restrictUserMCP && (admitted == nil || len(admitted.Servers) == 0) {
		return []map[string]any{}, nil
	}
	var liveNames []string
	if rawList, lerr := cli.CallOnGeneration(ctx, cliGen, ToWireExtMethod("x.ai/mcp/list"), map[string]any{}, 5*time.Second); lerr == nil {
		if reading, perr := ParseMCPListPayload(rawList); perr == nil {
			for _, srv := range reading.Servers {
				liveNames = append(liveNames, srv.Name)
			}
		}
	}
	turnedOff := MCPNamesToTurnOff([][]string{liveNames, diskNames}, admitted)
	mcpServers := make([]map[string]any, 0, len(turnedOff)+maxHostMCPServers)
	if admitted != nil {
		mcpServers = append(mcpServers, admitted.Servers...)
	}
	mcpServers = append(mcpServers, TurnedOffMCPServers(turnedOff)...)
	return mcpServers, turnedOff
}

func (p *Proxy) verifySessionMCPBoundary(ctx context.Context, cli *acp.Client, gen int64, nativeID string, admitted *AdmittedHostMCP, turnedOff []string) error {
	timeout := 10 * time.Second
	if v := p.getenv("GIAN_GROK_MCP_VERIFY_TIMEOUT_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		raw, err := cli.CallOnGeneration(ctx, gen, ToWireExtMethod("x.ai/mcp/list"), map[string]any{"sessionId": nativeID}, 5*time.Second)
		if err != nil {
			return proxysdk.ErrRuntimeError("MCP boundary verification failed: "+err.Error(), false)
		}
		reading, err := ParseMCPListPayload(raw)
		if err != nil {
			return proxysdk.ErrRuntimeError("MCP boundary verification failed: "+err.Error(), false)
		}
		unresolved := reading.Resolved != nil && !*reading.Resolved
		if (reading.Initializing || unresolved) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return VerifyMCPBoundary(reading, admitted, turnedOff...)
	}
}

func (p *Proxy) onExtNotification(owner *acp.Client, method string, _ json.RawMessage) {
	logical := FromWireExtMethod(method)
	if !strings.Contains(strings.ToLower(logical), "mcp") {
		return
	}
	p.mu.Lock()
	var owned *grokSession
	for _, s := range p.sessions {
		if s.client == owner && s.admittedMCP != nil && len(s.admittedMCP.Names) > 0 {
			owned = s
			break
		}
	}
	if owned == nil {
		p.mu.Unlock()
		return
	}
	nativeID := owned.nativeSessionID
	admitted := owned.admittedMCP
	turnedOff := append([]string(nil), owned.turnedOffMCP...)
	gen := owned.clientGen
	p.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.verifySessionMCPBoundary(ctx, owner, gen, nativeID, admitted, turnedOff); err != nil {
			// P0-1: Persist blocked/stale state and detach owner BEFORE stopping the child
			// so no subsequent turn can respawn an unverified process.
			p.retireClientSessionsWithMode(owner, err.Error(), false, true)
			_ = owner.Stop()
		}
	}()
}

func sanitizeGrokHostServicesForFingerprint(svcs []proxysdk.HostServiceDescriptor) []map[string]any {
	if len(svcs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(svcs))
	for _, hs := range svcs {
		// Exclude hs.Transport.Headers so auth header / bearer token rotation on re-attach
		// does not trigger CONFLICT (GROK-P1-4).
		out = append(out, map[string]any{
			"id":       hs.ID,
			"protocol": hs.Protocol,
			"transport": map[string]any{
				"type": hs.Transport.Type,
				"url":  hs.Transport.URL,
			},
		})
	}
	return out
}

func (p *Proxy) observeModelsFromInitMeta(meta map[string]any) {
	if meta == nil {
		return
	}
	rawMS, ok := meta["modelState"]
	if !ok || rawMS == nil {
		return
	}
	b, err := json.Marshal(map[string]any{"models": rawMS})
	if err != nil {
		return
	}
	p.observeModelsFromResponse(b)
}

func (p *Proxy) observeModelsFromResponse(raw json.RawMessage) {
	var resp struct {
		Models *struct {
			CurrentModelID  string      `json:"currentModelId"`
			AvailableModels []grokModel `json:"availableModels"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &resp) != nil || resp.Models == nil || len(resp.Models.AvailableModels) == 0 {
		return
	}
	p.mu.Lock()
	p.models = resp.Models.AvailableModels
	if resp.Models.CurrentModelID != "" {
		p.currentModel = resp.Models.CurrentModelID
	}
	p.mu.Unlock()
}

type grokFlatChoice struct {
	Value       string
	Name        string
	Description string
}

func flattenGrokACPChoices(raw json.RawMessage) []grokFlatChoice {
	if len(raw) == 0 {
		return nil
	}
	var items []map[string]any
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	out := make([]grokFlatChoice, 0, len(items))
	seen := make(map[string]bool)
	push := func(m map[string]any) {
		val, _ := m["value"].(string)
		if val == "" {
			val, _ = m["id"].(string)
		}
		if val == "" || seen[val] {
			return
		}
		seen[val] = true
		name, _ := m["name"].(string)
		if name == "" {
			name, _ = m["label"].(string)
		}
		if name == "" {
			name = val
		}
		desc, _ := m["description"].(string)
		out = append(out, grokFlatChoice{Value: val, Name: name, Description: desc})
	}
	for _, it := range items {
		if nested, ok := it["options"].([]any); ok {
			for _, sub := range nested {
				if sm, ok := sub.(map[string]any); ok {
					push(sm)
				}
			}
			continue
		}
		push(it)
	}
	return out
}

func isGrokModelOpt(o acp.ConfigOption) bool {
	return o.ID == "model" || o.Category == "model"
}

func isGrokEffortOpt(o acp.ConfigOption) bool {
	return o.ID == "reasoning_effort" || o.Category == "reasoning_effort" || o.Category == "thought_level"
}

func (p *Proxy) adoptNativeConfigLocked(s *grokSession, opts []acp.ConfigOption) (bool, string) {
	prevCatRev := p.lastCatalogRev
	if prevCatRev == "" {
		prevCatRev = p.buildCatalogLocked(nil).CatalogRevision
	}

	cloned := make([]acp.ConfigOption, len(opts))
	copy(cloned, opts)
	s.nativeConfigOptions = cloned

	var modelOpt *acp.ConfigOption
	var effortOpt *acp.ConfigOption
	for i := range cloned {
		if isGrokModelOpt(cloned[i]) {
			modelOpt = &cloned[i]
		} else if isGrokEffortOpt(cloned[i]) {
			effortOpt = &cloned[i]
		}
	}

	if modelOpt != nil {
		if cur, ok := modelOpt.CurrentValue.(string); ok && cur != "" {
			s.model = cur
			p.currentModel = cur
		}
		choices := flattenGrokACPChoices(modelOpt.Options)
		if len(choices) > 0 {
			existingByID := make(map[string]grokModel, len(p.models))
			for _, m := range p.models {
				existingByID[m.ModelID] = m
			}
			merged := make([]grokModel, 0, len(choices))
			for _, c := range choices {
				gm, ok := existingByID[c.Value]
				if !ok {
					gm = grokModel{ModelID: c.Value, Name: c.Name, Desc: c.Description}
				} else {
					if c.Name != "" {
						gm.Name = c.Name
					}
					if c.Description != "" {
						gm.Desc = c.Description
					}
				}
				merged = append(merged, gm)
			}
			p.models = merged
		}
	}
	if effortOpt != nil {
		effCur, _ := effortOpt.CurrentValue.(string)
		s.effort = effCur
		effChoices := flattenGrokACPChoices(effortOpt.Options)
		if s.model != "" && len(effChoices) > 0 {
			for i := range p.models {
				if p.models[i].ModelID != s.model {
					continue
				}
				meta := &struct {
					ReasoningEffort  string `json:"reasoningEffort"`
					ReasoningEfforts []struct {
						ID      string `json:"id"`
						Value   string `json:"value"`
						Label   string `json:"label"`
						Default bool   `json:"default"`
					} `json:"reasoningEfforts"`
				}{ReasoningEffort: effCur}
				for _, ec := range effChoices {
					meta.ReasoningEfforts = append(meta.ReasoningEfforts, struct {
						ID      string `json:"id"`
						Value   string `json:"value"`
						Label   string `json:"label"`
						Default bool   `json:"default"`
					}{
						ID:      ec.Value,
						Value:   ec.Value,
						Label:   ec.Name,
						Default: ec.Value == effCur,
					})
				}
				p.models[i].Meta = meta
			}
		}
	} else if modelOpt != nil {
		// BYOK or non-reasoning model: clear effort when configOptions explicitly omits reasoning_effort.
		s.effort = ""
	}

	newCatRev := p.buildCatalogLocked(nil).CatalogRevision
	p.lastCatalogRev = newCatRev
	return newCatRev != prevCatRev, newCatRev
}

func (p *Proxy) observeSessionResponse(s *grokSession, raw json.RawMessage) {
	p.observeModelsFromResponse(raw)
	var resp struct {
		ConfigOptions []acp.ConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(raw, &resp) == nil && len(resp.ConfigOptions) > 0 {
		p.mu.Lock()
		p.adoptNativeConfigLocked(s, resp.ConfigOptions)
		p.mu.Unlock()
	}
}

func (p *Proxy) projectTurnConfigLocked(s *grokSession) ([]proxysdk.ConfigOption, string) {
	if s == nil {
		return nil, ""
	}
	if len(s.nativeConfigOptions) > 0 {
		var turnOpts []proxysdk.ConfigOption
		for _, o := range s.nativeConfigOptions {
			if o.Type != "" && o.Type != "select" {
				continue
			}
			flat := flattenGrokACPChoices(o.Options)
			if len(flat) == 0 {
				continue
			}
			choices := make([]proxysdk.ConfigChoice, 0, len(flat))
			valid := make(map[string]bool, len(flat))
			for _, fc := range flat {
				valid[fc.Value] = true
				choices = append(choices, proxysdk.ConfigChoice{
					Value:       fc.Value,
					DisplayName: fc.Name,
					Description: fc.Description,
				})
			}
			outID := o.ID
			disp := o.Name
			if isGrokModelOpt(o) {
				outID = "model"
				if disp == "" {
					disp = "Model"
				}
			} else if isGrokEffortOpt(o) {
				outID = "reasoning_effort"
				if disp == "" {
					disp = "Thinking"
				}
			}
			var defVal any
			if cur, ok := o.CurrentValue.(string); ok && valid[cur] {
				defVal = cur
			} else if len(choices) > 0 {
				defVal = choices[0].Value
			}
			turnOpts = append(turnOpts, proxysdk.ConfigOption{
				ID:           outID,
				DisplayName:  disp,
				Description:  o.Description,
				Binding:      "turn",
				Control:      "select",
				Required:     false,
				DefaultValue: defVal,
				Choices:      choices,
			})
		}
		defPerm := s.permMode
		if defPerm == "" {
			defPerm = "default"
		}
		turnOpts = append(turnOpts, proxysdk.ConfigOption{
			ID: "permission_mode", DisplayName: "Mode",
			Description: "Applies on the next turn. It does not change the turn that is already running.",
			Binding:     "turn", Control: "select", Required: false, DefaultValue: defPerm,
			Choices:     grokPermissionModeChoices(),
		})
		return turnOpts, stableGrokID("turn-cfg", turnOpts, 20)
	}
	draft := proxysdk.ConfigMap{}
	if s.model != "" {
		draft["model"] = s.model
	}
	if s.permMode != "" {
		draft["permission_mode"] = s.permMode
	}
	cat := p.buildCatalogLocked(draft)
	var turnOpts []proxysdk.ConfigOption
	for _, o := range cat.ConfigOptions {
		if o.Binding == "turn" {
			if o.ID == "reasoning_effort" && s.effort != "" {
				o.DefaultValue = s.effort
			}
			turnOpts = append(turnOpts, o)
		}
	}
	if len(turnOpts) == 0 {
		return nil, ""
	}
	return turnOpts, stableGrokID("turn-cfg", turnOpts, 20)
}

func grokPermissionModeChoices() []proxysdk.ConfigChoice {
	return []proxysdk.ConfigChoice{
		{Value: "default", DisplayName: "Default", Description: "Ask before running tools."},
		{Value: "acceptEdits", DisplayName: "Accept edits", Description: "Approve file edits automatically while asking before running commands."},
		{Value: "auto", DisplayName: "Auto", Description: "Approve safe tools automatically."},
		{Value: "always_approve", DisplayName: "Always approve", Description: "Skip tool permission prompts."},
		{Value: "plan", DisplayName: "Plan", Description: "Plan changes without editing code until approved."},
	}
}

func grokWirePermissionMode(pm string) string {
	if pm == "always_approve" {
		return "always-approve"
	}
	return pm
}

func (p *Proxy) applyGrokPermissionMode(ctx context.Context, cli *acp.Client, cliGen int64, nativeID, prevMode, nextMode string) {
	wireMode := grokWirePermissionMode(nextMode)
	_ = cli.NotifyOnGeneration(cliGen, ToWireExtMethod("x.ai/yolo_mode_changed"), map[string]any{
		"sessionId":        nativeID,
		"clientIdentifier": OriginClientID,
		"permission_mode":  wireMode,
		"yolo_mode":        nextMode == "always_approve",
		"auto_mode":        nextMode == "auto",
		"plan_mode":        nextMode == "plan",
	})
	if nextMode == "plan" || prevMode == "plan" {
		_, _ = cli.CallOnGeneration(ctx, cliGen, "session/set_mode", map[string]any{
			"sessionId": nativeID,
			"modeId":    wireMode,
		}, 5*time.Second)
	}
}

func (p *Proxy) handleSessionRename(ctx context.Context, raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionRenameParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId and streamId are required."}
	}
	if utf8.RuneCountInString(params.Name) > proxysdk.MaxSessionNameCodePoints {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Session name exceeds 200 Unicode code points."}
	}
	name := strings.TrimSpace(params.Name)
	s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	if name == "" {
		return proxysdk.OKResult{OK: true}, nil
	}
	cli, cliGen, err := p.ensureAttached(ctx, s)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	p.mu.Lock()
	nativeID := s.nativeSessionID
	p.mu.Unlock()
	rawResp, err := cli.CallOnGeneration(ctx, cliGen, ToWireExtMethod("x.ai/session/rename"), map[string]any{
		"sessionId": nativeID,
		"title":     name,
	}, 10*time.Second)
	if err != nil {
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.OKResult{}, proxysdk.ErrSessionStale("Grok runtime generation retired.")
		}
		return proxysdk.OKResult{}, mapGrokACPError(err, true)
	}
	if _, err := UnwrapExtMethodResult("x.ai/session/rename", rawResp); err != nil {
		return proxysdk.OKResult{}, err
	}
	return proxysdk.OKResult{OK: true}, nil
}

func (p *Proxy) handleSessionNativeDelete(ctx context.Context, raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionNativeDeleteParams
	if err := json.Unmarshal(raw, &params); err != nil || strings.TrimSpace(params.NativeSessionID) == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "nativeSessionId is required."}
	}
	nativeID := strings.TrimSpace(params.NativeSessionID)
	p.mu.Lock()
	if s, ok := p.byNative[nativeID]; ok && s != nil && !s.closing {
		p.mu.Unlock()
		return proxysdk.OKResult{}, proxysdk.ErrSessionBusy("Native session is attached; close it before deleting.", false)
	}
	p.mu.Unlock()

	cli, err := p.ensureAuxClient(ctx)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	rawResp, err := cli.Call(ctx, ToWireExtMethod("x.ai/session/delete"), map[string]any{
		"sessionId": nativeID,
	}, 15*time.Second)
	if err != nil {
		return proxysdk.OKResult{}, mapGrokACPError(err, true)
	}
	if _, err := UnwrapExtMethodResult("x.ai/session/delete", rawResp); err != nil {
		return proxysdk.OKResult{}, err
	}
	return proxysdk.OKResult{OK: true}, nil
}

func (p *Proxy) handleSessionGet(raw json.RawMessage) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionGetParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId is required."}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[params.SessionID]
	if !ok || s.isSidechat {
		return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	return proxysdk.SessionResult{Session: p.serializeSessionLocked(s)}, nil
}

func (p *Proxy) beginGrokTerminalPubLocked(s *grokSession) {
	s.terminalBusy++
	if s.terminalDone == nil {
		s.terminalDone = make(chan struct{})
	}
}

func (p *Proxy) endGrokTerminalPub(s *grokSession) {
	p.mu.Lock()
	s.terminalBusy--
	if s.terminalBusy <= 0 {
		s.terminalBusy = 0
		if s.terminalDone != nil {
			close(s.terminalDone)
			s.terminalDone = nil
		}
	}
	p.mu.Unlock()
}

func (p *Proxy) handleSessionClose(ctx context.Context, raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionCloseParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId and streamId are required."}
	}
	for {
		s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
		if err != nil {
			return proxysdk.OKResult{}, err
		}
		p.mu.Lock()
		if p.sessions[s.id] != s {
			p.mu.Unlock()
			return proxysdk.OKResult{}, proxysdk.ErrSessionNotFound("Session is not attached.")
		}
		if s.activeTurn != nil && !s.activeTurn.finished {
			p.mu.Unlock()
			return proxysdk.OKResult{}, proxysdk.ErrSessionBusy("Cannot close while a turn is active.", false)
		}
		// P1-4: Fence session.close through active terminal turn publication before
		// tearing down stream sequencer and orderedSink state.
		if s.terminalBusy > 0 && s.terminalDone != nil {
			doneCh := s.terminalDone
			p.mu.Unlock()
			select {
			case <-doneCh:
				continue
			case <-ctx.Done():
				return proxysdk.OKResult{}, proxysdk.ErrCancelled("Session close cancelled while draining terminal notifications.")
			}
		}
		p.clearIdleStopLocked(s)
		s.closing = true
		cli := s.client
		gen := s.clientGen
		nativeID := s.nativeSessionID
		streamID := s.streamID
		if p.sessions[s.id] == s {
			delete(p.sessions, s.id)
		}
		// P1-1: Only delete byNative when it still points to this exact closing session.
		if p.byNative[nativeID] == s {
			delete(p.byNative, nativeID)
		}
		delete(p.replaySnap, s.id)
		p.mu.Unlock()

		if cli != nil {
			if gen > 0 {
				_, _ = cli.CallOnGeneration(ctx, gen, "session/close", map[string]any{"sessionId": nativeID}, 5*time.Second)
			}
			_ = cli.Stop()
		}
		p.orderedSink.WaitDrained(streamID)
		p.orderedSink.Delete(streamID)
		p.seqs.Delete(streamID)
		return proxysdk.OKResult{OK: true}, nil
	}
}

func (p *Proxy) handleSessionNativeList(ctx context.Context, raw json.RawMessage) (proxysdk.SessionNativeListResult, error) {
	var params proxysdk.SessionNativeListParams
	_ = json.Unmarshal(raw, &params)
	cli, err := p.ensureAuxClient(ctx)
	if err != nil {
		return proxysdk.SessionNativeListResult{}, err
	}
	req := map[string]any{}
	if params.CWD != "" {
		req["cwd"] = params.CWD
	}
	if params.Cursor != nil && *params.Cursor != "" {
		req["cursor"] = *params.Cursor
	}
	rawResp, err := cli.Call(ctx, "session/list", req, 15*time.Second)
	if err != nil {
		return proxysdk.SessionNativeListResult{}, mapGrokACPError(err, false)
	}
	var resp struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
			Title     string `json:"title"`
			CWD       string `json:"cwd"`
			UpdatedAt string `json:"updatedAt"`
		} `json:"sessions"`
		NextCursor *string `json:"nextCursor"`
	}
	_ = json.Unmarshal(rawResp, &resp)
	out := make([]proxysdk.NativeSessionSummary, 0, len(resp.Sessions))
	for _, s := range resp.Sessions {
		out = append(out, proxysdk.NativeSessionSummary{
			ID:          s.SessionID,
			DisplayName: s.Title,
			CWD:         s.CWD,
			UpdatedAt:   s.UpdatedAt,
		})
	}
	return proxysdk.SessionNativeListResult{Sessions: out, NextCursor: resp.NextCursor}, nil
}

func (p *Proxy) handleSessionReplay(raw json.RawMessage) (proxysdk.SessionReplayResult, error) {
	var params proxysdk.SessionReplayParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId and streamId are required."}
	}
	s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.SessionReplayResult{}, err
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 200
	}

	p.mu.Lock()
	var streamID string
	var events []proxysdk.ReplayEvent
	if params.Cursor == nil {
		streamID = s.replayStreamID
		events = make([]proxysdk.ReplayEvent, len(s.replayEvents))
		copy(events, s.replayEvents)
		p.replaySnap[s.id] = struct {
			streamID string
			events   []proxysdk.ReplayEvent
		}{streamID: streamID, events: events}
	} else {
		snap, ok := p.replaySnap[s.id]
		if !ok {
			p.mu.Unlock()
			return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Replay cursor has no active snapshot."}
		}
		streamID = snap.streamID
		events = snap.events
	}
	p.mu.Unlock()

	offset := 0
	if params.Cursor != nil {
		n, err := strconv.Atoi(*params.Cursor)
		if err != nil || n < 0 || n > len(events) {
			return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid replay cursor."}
		}
		offset = n
	}
	end := offset + limit
	if end > len(events) {
		end = len(events)
	}
	var next *string
	if end < len(events) {
		ns := strconv.Itoa(end)
		next = &ns
	} else {
		p.mu.Lock()
		delete(p.replaySnap, s.id)
		p.mu.Unlock()
	}
	page := events[offset:end]
	if page == nil {
		page = []proxysdk.ReplayEvent{}
	}
	return proxysdk.SessionReplayResult{ReplayStreamID: streamID, Events: page, NextCursor: next}, nil
}

func (p *Proxy) applyConfigOptionResponseLocked(s *grokSession, raw json.RawMessage) (adopted bool, catChanged bool, newCatRev string, turnOpts []proxysdk.ConfigOption, turnRev string, now string, scope proxysdk.SessionScope, state string) {
	if s == nil || len(raw) == 0 {
		return false, false, "", nil, "", "", proxysdk.SessionScope{}, ""
	}
	var resp struct {
		ConfigOptions []acp.ConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.ConfigOptions) == 0 {
		return false, false, "", nil, "", "", proxysdk.SessionScope{}, ""
	}
	catChanged, newCatRev = p.adoptNativeConfigLocked(s, resp.ConfigOptions)
	now = time.Now().UTC().Format(time.RFC3339Nano)
	s.updatedAt = now
	turnOpts, turnRev = p.projectTurnConfigLocked(s)
	scope = proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}
	state = s.state
	return true, catChanged, newCatRev, turnOpts, turnRev, now, scope, state
}

func (p *Proxy) emitAdoptedConfigUpdate(catChanged bool, newCatRev string, turnOpts []proxysdk.ConfigOption, turnRev string, now string, scope proxysdk.SessionScope, state string) {
	if p.notifier == nil {
		return
	}
	p.notifier.SessionUpdated(scope, proxysdk.SessionUpdatedData{
		State:              state,
		TurnConfigOptions:  turnOpts,
		TurnConfigRevision: turnRev,
		UpdatedAt:          now,
	})
	if catChanged {
		p.notifier.CatalogChanged("updated", newCatRev)
	}
}

func grokEffortOptionLocked(s *grokSession) (*acp.ConfigOption, bool) {
	if s == nil || len(s.nativeConfigOptions) == 0 {
		return nil, false
	}
	var effortOpt *acp.ConfigOption
	hasModelOpt := false
	for i := range s.nativeConfigOptions {
		if isGrokModelOpt(s.nativeConfigOptions[i]) {
			hasModelOpt = true
		} else if isGrokEffortOpt(s.nativeConfigOptions[i]) {
			effortOpt = &s.nativeConfigOptions[i]
		}
	}
	return effortOpt, hasModelOpt
}

func (p *Proxy) setConfigOption(ctx context.Context, cli *acp.Client, gen int64, s *grokSession, configID, value string) (json.RawMessage, error) {
	shapes := []string{"nested", "flat"}
	p.mu.Lock()
	if s.configShape == "flat" {
		shapes = []string{"flat", "nested"}
	}
	nativeID := s.nativeSessionID
	p.mu.Unlock()
	var lastErr error
	for _, shape := range shapes {
		var val any = value
		if shape == "nested" {
			val = map[string]any{"value": value}
		}
		raw, err := cli.CallOnGeneration(ctx, gen, "session/set_config_option", map[string]any{
			"sessionId": nativeID,
			"configId":  configID,
			"value":     val,
		}, 15*time.Second)
		if err == nil {
			p.mu.Lock()
			s.configShape = shape
			p.mu.Unlock()
			return raw, nil
		}
		if errors.Is(err, acp.ErrGenerationRetired) {
			return nil, proxysdk.ErrSessionStale("Grok runtime attachment is stale; re-attach with a fresh verified session.")
		}
		var rpcErr *acp.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
			return nil, mapGrokACPError(err, false)
		}
		lastErr = err
	}
	return nil, mapGrokACPError(lastErr, false)
}

func (p *Proxy) handleTurnStart(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnStartParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	blocks, err := buildGrokPromptBlocks(params.Input, s.cwd, false)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}

	turnKey := s.id + "\x00" + s.streamID + "\x00" + params.TurnID
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{"input": params.Input, "config": params.Config})
	fp := string(fpBytes)

	p.mu.Lock()
	if prevFP, exists := p.turnFingerpr[turnKey]; exists {
		p.mu.Unlock()
		if prevFP != fp {
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict("Turn reused with different input.")
		}
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}
	if s.closing {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Session is closing.")
	}
	if s.activeTurn != nil && !s.activeTurn.finished {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Session already has an active turn.", true)
	}
	p.clearIdleStopLocked(s)
	p.turnFingerpr[turnKey] = fp
	p.mu.Unlock()

	cli, cliGen, cerr := p.ensureAttached(ctx, s)
	if cerr != nil {
		p.mu.Lock()
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, cerr
	}
	p.mu.Lock()
	if s.activeTurn != nil && !s.activeTurn.finished {
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Session already has an active turn.", true)
	}
	curModel := s.model
	curPerm := s.permMode
	nativeID := s.nativeSessionID
	p.mu.Unlock()

	// Apply turn config options before dispatching prompt.
	if m, ok := params.Config["model"].(string); ok && m != "" && m != curModel {
		setRaw, err := p.setConfigOption(ctx, cli, cliGen, s, "model", m)
		if err != nil {
			p.mu.Lock()
			delete(p.turnFingerpr, turnKey)
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, err
		}
		p.mu.Lock()
		s.model = m
		adopted, catChanged, newCatRev, turnOpts, turnRev, now, scope, state := p.applyConfigOptionResponseLocked(s, setRaw)
		if !adopted {
			// Model switch succeeded without returning updated configOptions;
			// clear stale pre-switch effort and cached native options so
			// reasoning_effort is not skipped or validated against the old model.
			s.effort = ""
			s.nativeConfigOptions = nil
		}
		p.mu.Unlock()
		if adopted {
			p.emitAdoptedConfigUpdate(catChanged, newCatRev, turnOpts, turnRev, now, scope, state)
		}
	}
	if eff, ok := params.Config["reasoning_effort"].(string); ok && eff != "" {
		p.mu.Lock()
		curEffort := s.effort
		effortOpt, hasModelOpt := grokEffortOptionLocked(s)
		activeModel := s.model
		p.mu.Unlock()
		if hasModelOpt && effortOpt == nil {
			p.mu.Lock()
			delete(p.turnFingerpr, turnKey)
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("The current Grok model %s does not offer a thinking level.", activeModel))
		}
		effortID := "reasoning_effort"
		if effortOpt != nil {
			if effortOpt.ID != "" {
				effortID = effortOpt.ID
			}
			choices := flattenGrokACPChoices(effortOpt.Options)
			if len(choices) > 0 {
				allowed := false
				for _, c := range choices {
					if c.Value == eff {
						allowed = true
						break
					}
				}
				if !allowed {
					p.mu.Lock()
					delete(p.turnFingerpr, turnKey)
					p.mu.Unlock()
					return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown Grok reasoning effort %q for model %s.", eff, activeModel))
				}
			}
		}
		if eff != curEffort {
			setRaw, err := p.setConfigOption(ctx, cli, cliGen, s, effortID, eff)
			if err != nil {
				p.mu.Lock()
				delete(p.turnFingerpr, turnKey)
				p.mu.Unlock()
				return proxysdk.AcceptedTurnResult{}, err
			}
			p.mu.Lock()
			s.effort = eff
			adopted, catChanged, newCatRev, turnOpts, turnRev, now, scope, state := p.applyConfigOptionResponseLocked(s, setRaw)
			p.mu.Unlock()
			if adopted {
				p.emitAdoptedConfigUpdate(catChanged, newCatRev, turnOpts, turnRev, now, scope, state)
			}
		}
	}
	pm, _ := params.Config["permission_mode"].(string)
	p.mu.Lock()
	hostOnly := s.toolProfile == proxysdk.HostOnly
	p.mu.Unlock()
	if hostOnly {
		pm = "default"
	}
	if pm != "" {
		if !slices.Contains(validPermMode, pm) {
			p.mu.Lock()
			delete(p.turnFingerpr, turnKey)
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConfigValueInvalid("Invalid permission_mode.")
		}
		if pm != curPerm {
			p.applyGrokPermissionMode(ctx, cli, cliGen, nativeID, curPerm, pm)
			p.mu.Lock()
			s.permMode = pm
			p.mu.Unlock()
		}
	}

	p.mu.Lock()
	if s.closing {
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Session is closing.")
	}
	// P0-1: Re-verify active client generation before registering the turn and dispatching prompt.
	activeCli, activeGen, cerr := p.activeClientLocked(s)
	if cerr != nil || activeCli != cli || activeGen != cliGen {
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		if cerr == nil {
			cerr = proxysdk.ErrSessionStale("Session runtime attachment changed.")
		}
		return proxysdk.AcceptedTurnResult{}, cerr
	}
	promptIdx := s.promptCount
	s.promptCount++
	srcTurnID := stableGrokID("grok-turn", []any{s.nativeSessionID, promptIdx, params.TurnID}, 24)
	turn := &grokActiveTurn{
		turnID:          params.TurnID,
		sourceTurnID:    srcTurnID,
		promptIndex:     promptIdx,
		contentOpen:     make(map[string]string),
		contentText:     make(map[string]string),
		activityOpen:    make(map[string]string),
		interactions:    make(map[string]*grokPendingInteraction),
		publishingStart: true,
		done:            make(chan struct{}),
	}
	s.activeTurn = turn
	s.state = "running"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	p.appendReplayLocked(s, proxysdk.NotifyTurnStarted, srcTurnID, map[string]any{})
	p.appendReplayLocked(s, proxysdk.NotifyInputRecorded, srcTurnID, proxysdk.InputRecordedData{Input: params.Input})
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	nativeID = s.nativeSessionID
	p.mu.Unlock()

	// P0-1: Dispatch strictly on the verified live generation; NEVER call EnsureStarted to respawn.
	outcomeCh, err := cli.DispatchLongOnGeneration(ctx, cliGen, "session/prompt", map[string]any{
		"sessionId": nativeID,
		"prompt":    blocks,
	})
	if err != nil {
		p.mu.Lock()
		turn.publishingStart = false
		turn.finished = true
		turn.dropEarlyLocked()
		if s.activeTurn == turn {
			s.activeTurn = nil
			if errors.Is(err, acp.ErrGenerationRetired) {
				s.blocked = true
				if s.blockedReason == "" {
					s.blockedReason = "Grok runtime generation retired; re-attach with a fresh verified session."
				}
				s.client = nil
				s.clientGen = 0
				s.state = "stale"
			} else if s.blocked {
				s.state = "stale"
			} else {
				s.state = "idle"
			}
		}
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		close(turn.done)
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Grok runtime generation retired; re-attach with a fresh verified session.")
		}
		return proxysdk.AcceptedTurnResult{}, mapGrokACPError(err, false)
	}

	// R12-P1-4: Fence TurnStarted + SessionUpdated(running) against early interactions
	// (x.ai/elicit, x.ai/ask_user_question, session/request_permission) and retirement
	// via turn.publishingStart so session.updated:running can NEVER overwrite
	// waiting_interaction or stale.
	p.notifier.TurnStarted(scope)
	p.mu.Lock()
	canEmitRunning := s.activeTurn == turn && !turn.finished && !turn.cancelled && !s.blocked && !turn.deferredFinish &&
		s.state == "running" && !hasPendingGrokInteractionLocked(turn)
	p.mu.Unlock()
	if canEmitRunning {
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:     "running",
			UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	// Then all that came before it, in the order it came.
	for {
		p.mu.Lock()
		if len(turn.early) == 0 {
			turn.early = nil
			turn.publishingStart = false
			runStartDeferred := turn.publishingResp == 0 && turn.deferredFinish && !turn.finished && s.activeTurn == turn
			startDefStop := turn.deferredStopReason
			startDefErr := turn.deferredErr
			p.mu.Unlock()
			if runStartDeferred {
				p.finishTurn(s, turn, startDefStop, startDefErr)
			}
			break
		}
		di := turn.early[0]
		turn.early[0] = grokEarly{}
		turn.early = turn.early[1:]
		if di.update != nil {
			p.mu.Unlock()
			p.publishTurnUpdate(s, turn, di.update)
			continue
		}
		pi := turn.interactions[di.intID]
		if pi == nil || pi.resolved || turn.cancelled || turn.finished || turn.deferredFinish || s.blocked || s.activeTurn != turn {
			var pCh chan acp.PermissionResponse
			var eCh chan map[string]any
			if pi != nil && !pi.resolved {
				pi.resolved = true
				pCh = pi.permReplyCh
				eCh = pi.extReplyCh
			}
			p.mu.Unlock()
			if pCh != nil {
				select {
				case pCh <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
				default:
				}
			}
			if eCh != nil {
				select {
				case eCh <- map[string]any{"cancelled": true}:
				default:
				}
			}
			continue
		}
		pi.publishing = true
		if pi.pubDone == nil {
			pi.pubDone = make(chan struct{})
		}
		pubDone := pi.pubDone
		p.mu.Unlock()

		p.notifier.InteractionRequested(di.scope, di.data)
		p.mu.Lock()
		pi.publishing = false
		pi.published = true
		close(pubDone)
		emitDeferredCancel := pi.resolved && !pi.resolvedEmit
		cancelOutcome := pi.cancelOutcome
		if emitDeferredCancel {
			pi.resolvedEmit = true
			if cancelOutcome == "" {
				cancelOutcome = "cancelled"
			}
		}
		emitWaiting := !emitDeferredCancel && s.activeTurn == turn && !turn.finished && !turn.cancelled && !s.blocked && !turn.deferredFinish &&
			s.state == "waiting_interaction" && hasPendingGrokInteractionLocked(turn)
		pCh := pi.permReplyCh
		eCh := pi.extReplyCh
		p.mu.Unlock()
		if emitDeferredCancel {
			p.notifier.InteractionResolved(di.scope, proxysdk.InteractionResolvedData{
				InteractionID: di.intID,
				Outcome:       cancelOutcome,
			})
			p.orderedSink.WaitPublished(s.streamID)
			if pCh != nil {
				select {
				case pCh <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
				default:
				}
			}
			if eCh != nil {
				select {
				case eCh <- map[string]any{"cancelled": true}:
				default:
				}
			}
		} else if emitWaiting {
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:     "waiting_interaction",
				UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}

	go func() {
		out := <-outcomeCh
		if out.Err != nil {
			p.finishTurn(s, turn, "", mapGrokACPError(out.Err, false))
			return
		}
		var resp struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal(out.Result, &resp)
		if usage := proxysdk.PromptUsage(out.Result); usage != nil {
			p.notifier.TurnUsageUpdated(scope, proxysdk.UsageUpdatedData{Conversation: usage})
		}
		p.mu.Lock()
		cancelled := turn.cancelled
		p.mu.Unlock()
		p.finishTurn(s, turn, normalizeGrokStopReason(resp.StopReason, cancelled), nil)
	}()

	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) handleTurnSteer(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnSteerParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	blocks, err := buildGrokPromptBlocks(params.Input, s.cwd, true)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	var textParts []string
	for _, b := range blocks {
		if t, ok := b["text"].(string); ok && t != "" {
			textParts = append(textParts, t)
		}
	}
	p.mu.Lock()
	if s.closing {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Session is closing.")
	}
	cli, cliGen, cerr := p.activeClientLocked(s)
	if cerr != nil {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, cerr
	}
	turn := s.activeTurn
	nativeID := s.nativeSessionID
	active := turn != nil && !turn.finished && turn.turnID == params.TurnID
	p.mu.Unlock()
	if !active {
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("No active turn to steer.")
	}
	rawResp, err := cli.CallOnGeneration(ctx, cliGen, ToWireExtMethod("x.ai/interject"), map[string]any{
		"sessionId":      nativeID,
		"text":           strings.Join(textParts, "\n"),
		"interjectionId": proxysdk.NewUUID(),
		"content":        blocks,
	}, 10*time.Second)
	if err != nil {
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Grok runtime generation retired.")
		}
		return proxysdk.AcceptedTurnResult{}, mapGrokSteerError(err)
	}
	body, err := UnwrapExtMethodResult("x.ai/interject", rawResp)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, mapGrokSteerError(err)
	}
	var res struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &res)
	if res.Status != "queued" {
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Grok refused steering while the session is busy.", true)
	}
	p.rotateOpenContentForSteer(s, turn)
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func mapGrokSteerError(err error) error {
	if err == nil {
		return nil
	}
	var wireErr *proxysdk.WireRequestError
	if errors.As(err, &wireErr) {
		return wireErr
	}
	var domErr *proxysdk.DomainError
	if errors.As(err, &domErr) {
		switch domErr.Code {
		case proxysdk.DomainRuntimeUnavailable,
			proxysdk.DomainSessionBusy,
			proxysdk.DomainTurnNotFound,
			proxysdk.DomainRuntimeAuthRequired,
			proxysdk.DomainSessionStale,
			proxysdk.DomainSessionNotFound,
			proxysdk.DomainSessionClosed,
			proxysdk.DomainConfigValueInvalid,
			proxysdk.DomainCapabilityNotSupported,
			proxysdk.DomainNativeSessionNotFound,
			proxysdk.DomainConflict,
			proxysdk.DomainCancelled:
			return domErr
		default:
			if isGrokSteerTransportMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, domErr.Message, true, domErr.Details)
			}
			if isGrokAuthMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainRuntimeAuthRequired, domErr.Message, false, domErr.Details)
			}
			if isGrokTurnEndedMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainTurnNotFound, domErr.Message, false, domErr.Details)
			}
			if isGrokSteerRefusedMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainSessionBusy, domErr.Message, true, domErr.Details)
			}
			return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, domErr.Message, true, domErr.Details)
		}
	}
	var toErr *acp.TimeoutError
	if errors.As(err, &toErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
	}
	if isGrokSteerTransportErr(err) {
		return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
	}
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) {
		details := map[string]any{"acpCode": rpcErr.Code}
		combined := rpcErr.Message + "\n" + string(rpcErr.Data)
		if isGrokAuthMsg(combined) {
			return proxysdk.NewDomainError(proxysdk.DomainRuntimeAuthRequired, rpcErr.Message, false, details)
		}
		if isGrokTurnEndedMsg(combined) {
			return proxysdk.NewDomainError(proxysdk.DomainTurnNotFound, rpcErr.Message, false, details)
		}
		if isGrokSteerRefusedMsg(combined) {
			return proxysdk.NewDomainError(proxysdk.DomainSessionBusy, rpcErr.Message, true, details)
		}
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, rpcErr.Message, true, details)
	}
	return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
}

func isGrokSteerTransportErr(err error) bool {
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) {
		return true
	}
	return isGrokSteerTransportMsg(err.Error())
}

func isGrokSteerTransportMsg(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"broken pipe",
		"connection closed",
		"connection reset",
		"connection refused",
		"use of closed network connection",
		"file already closed",
		"process exited",
		"client closed",
		"runtime closed",
		"runtime stopped",
		"runtime exited",
		"transport closed",
		"pipe closed",
		"unexpected eof",
		"context deadline exceeded",
		"context canceled",
		"timed out",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isGrokSteerRefusedMsg(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"busy",
		"cannot steer",
		"can't steer",
		"cannot interject",
		"can't interject",
		"steer refused",
		"steer rejected",
		"steering refused",
		"steering rejected",
		"interject refused",
		"interject rejected",
		"turn in progress",
		"already steering",
		"not ready for steer",
		"queue full",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isGrokAuthMsg(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "sign in") ||
		strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "grok login")
}

func isGrokTurnEndedMsg(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"no active turn",
		"turn not found",
		"turn already ended",
		"already completed",
		"not running",
		"session not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (p *Proxy) rotateOpenContentForSteer(s *grokSession, turn *grokActiveTurn) {
	type closedSeg struct {
		cid  string
		kind string
		text string
	}
	var (
		toClose []closedSeg
		scope   proxysdk.TurnScope
	)
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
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
		p.appendReplayLocked(s, proxysdk.NotifyContentCompleted, turn.sourceTurnID, proxysdk.ContentCompletedData{
			ContentID: cid, Kind: kind, Format: grokContentFormat(kind), Content: text,
		})
		toClose = append(toClose, closedSeg{cid: cid, kind: kind, text: text})
	}
	p.mu.Unlock()

	for _, item := range toClose {
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: item.cid, Kind: item.kind, Format: grokContentFormat(item.kind), Content: item.text,
		})
	}
	if len(toClose) > 0 {
		p.orderedSink.WaitPublished(s.streamID)
	}
}

func (p *Proxy) handleTurnInterrupt(raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnInterruptParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	p.mu.Lock()
	turn := s.activeTurn
	cli := s.client
	cliGen := s.clientGen
	nativeID := s.nativeSessionID
	if turn == nil || turn.finished || turn.turnID != params.TurnID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("Turn is not active.")
	}
	turn.cancelled = true
	turn.publishingResp++
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	var toResolve []string
	var cancelPermChs []chan acp.PermissionResponse
	var cancelExtChs []chan map[string]any
	for _, pi := range turn.interactions {
		if !pi.resolved {
			pi.resolved = true
			if !(pi.publishing && !pi.published) {
				if pi.permReplyCh != nil {
					cancelPermChs = append(cancelPermChs, pi.permReplyCh)
				}
				if pi.extReplyCh != nil {
					cancelExtChs = append(cancelExtChs, pi.extReplyCh)
				}
			}
		}
		if pi.published && !pi.resolvedEmit {
			pi.resolvedEmit = true
			toResolve = append(toResolve, pi.interactionID)
		} else if pi.publishing && !pi.published {
			// P1-1 & R11-P1-3: Defer both interaction.resolved AND native reply-channel
			// release to the in-flight request publisher so interaction.resolved never
			// precedes interaction.requested and callbacks wait for actual delivery.
			pi.cancelOutcome = "cancelled"
		}
	}
	slices.Sort(toResolve)
	if len(toResolve) > 0 && !s.blocked && s.state == "waiting_interaction" {
		s.state = "running"
		s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	p.mu.Unlock()

	// R9-P1-5 & R11-P1-3: Emit interaction.resolved strictly once for every published open
	// interaction and wait for actual sink publication BEFORE releasing pending reverse-RPC
	// callbacks or sending session/cancel.
	for _, intID := range toResolve {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       "cancelled",
		})
	}
	if len(toResolve) > 0 {
		p.orderedSink.WaitPublished(s.streamID)
	}

	p.mu.Lock()
	turn.publishingResp--
	runDeferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredFinish && !turn.finished && s.activeTurn == turn
	defStop := turn.deferredStopReason
	defErr := turn.deferredErr
	p.mu.Unlock()

	for _, ch := range cancelPermChs {
		select {
		case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	}
	for _, ch := range cancelExtChs {
		select {
		case ch <- map[string]any{"cancelled": true}:
		default:
		}
	}
	if runDeferred {
		p.finishTurn(s, turn, defStop, defErr)
	}

	if cli == nil || cliGen <= 0 {
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeUnavailable("Grok runtime is not running.", true)
	}
	// Arm the bounded interrupt watchdog so a wedged Grok turn is force-terminated
	// and cleaned up cleanly if it does not settle within interruptDeadline (10s default).
	p.armInterruptWatchdog(s, turn, cli, cliGen)

	// Strictly notification (no id, no reply awaited).
	if err := cli.NotifyOnGeneration(cliGen, "session/cancel", map[string]any{
		"sessionId": nativeID,
		"_meta": map[string]any{
			"rewindIfNoOutput": false,
			"rewindIfPristine": false,
			"cancelSubagents":  true,
		},
	}); err != nil {
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Grok runtime generation retired.")
		}
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeError(err.Error(), true)
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) armInterruptWatchdog(s *grokSession, turn *grokActiveTurn, cli *acp.Client, cliGen int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.activeTurn != turn || turn.finished || turn.interruptTimer != nil {
		return
	}
	deadline := p.interruptDeadline
	if deadline <= 0 {
		deadline = DefaultInterruptDeadline
	}
	turn.interruptTimer = time.AfterFunc(deadline, func() {
		p.forceStopInterruptedTurn(s, turn, cli, cliGen, deadline)
	})
}

func (p *Proxy) forceStopInterruptedTurn(s *grokSession, turn *grokActiveTurn, cli *acp.Client, cliGen int64, deadline time.Duration) {
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	turn.interruptTimer = nil
	reason := fmt.Sprintf("Grok did not stop the interrupted turn within %d s, so its process was stopped.", int(math.Round(deadline.Seconds())))
	if deadline < time.Second {
		reason = fmt.Sprintf("Grok did not stop the interrupted turn within %dms, so its process was stopped.", deadline.Milliseconds())
	}
	// Mark the wedged client retired BEFORE stopping so the child's exit cannot
	// turn the interrupted completion into a turn.failed.
	if s.client == cli && s.clientGen == cliGen {
		p.clearIdleStopLocked(s)
		s.backgroundTasks = nil
		if s.admittedMCP != nil && len(s.admittedMCP.Names) > 0 {
			s.blocked = true
			s.recoverable = false
		} else {
			s.blocked = false
			s.recoverable = true
		}
		s.blockedReason = reason
		msg := reason
		s.lastError = &msg
		s.client = nil
		s.clientGen = 0
	}
	p.mu.Unlock()

	p.finishTurn(s, turn, "interrupted", nil)

	if cli != nil {
		p.retireClientSessions(cli, reason, true)
		_ = cli.Stop()
	}
}

func (p *Proxy) handleInteractionRespond(raw json.RawMessage) (proxysdk.InteractionRespondResult, error) {
	var params proxysdk.InteractionRespondParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" ||
		params.TurnID == "" || params.ResponseID == "" || params.InteractionID == "" || params.ActionID == "" {
		return proxysdk.InteractionRespondResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid interaction.respond params."}
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.InteractionRespondResult{}, err
	}

	respKey := params.SessionID + "\x00" + params.ResponseID
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"interactionId": params.InteractionID, "actionId": params.ActionID, "values": params.Values,
	})
	fp := string(fpBytes)

	var (
		turn        *grokActiveTurn
		pi          *grokPendingInteraction
		optID       string
		extPayload  map[string]any
		emitRunning bool
		scope       proxysdk.TurnScope
	)
	for {
		p.mu.Lock()
		if prev, ok := p.respLedger[respKey]; ok {
			p.mu.Unlock()
			if prev != fp {
				return proxysdk.InteractionRespondResult{}, proxysdk.ErrConflict("responseId reused with different payload.")
			}
			return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
		}
		turn = s.activeTurn
		if turn == nil || turn.finished || turn.turnID != params.TurnID {
			p.mu.Unlock()
			return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionNotFound("Interaction is not pending.")
		}
		var ok bool
		pi, ok = turn.interactions[params.InteractionID]
		if !ok || pi.resolved {
			p.mu.Unlock()
			return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionNotFound("Interaction is not pending.")
		}
		if pi.publishing && !pi.published && pi.pubDone != nil {
			pubDone := pi.pubDone
			p.mu.Unlock()
			<-pubDone
			continue
		}
		if !pi.published {
			p.mu.Unlock()
			return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionNotFound("Interaction is not pending.")
		}
		optID, ok = pi.optionByAct[params.ActionID]
		if !ok {
			p.mu.Unlock()
			return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionActionNotFound("Action was not advertised.")
		}
		if pi.kind != "permission" {
			var berr error
			extPayload, berr = buildGrokExtInteractionResponse(pi, params.ActionID, params.Values)
			if berr != nil {
				p.mu.Unlock()
				return proxysdk.InteractionRespondResult{}, berr
			}
		}
		pi.resolved = true
		pi.resolvedEmit = true
		turn.publishingResp++
		p.respLedger[respKey] = fp
		remainingPending := hasPendingGrokInteractionLocked(turn)
		emitRunning = !remainingPending && !turn.finished && !turn.cancelled && !s.blocked && !turn.deferredFinish
		if emitRunning {
			s.state = "running"
		} else if remainingPending && !s.blocked {
			s.state = "waiting_interaction"
		}
		s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		p.mu.Unlock()
		break
	}

	resolved := proxysdk.InteractionResolvedData{
		InteractionID: params.InteractionID,
		Outcome:       "submitted",
		ActionID:      params.ActionID,
	}
	if pi.kind != "permission" && (params.ActionID == "decline" || params.ActionID == "reject" || params.ActionID == "cancel") {
		resolved.Outcome = "cancelled"
		resolved.ActionID = ""
	}
	// Publish interaction.resolved (and session.updated:running only when zero pending
	// interactions remain) strictly BEFORE releasing reverse-RPC reply channels.
	p.notifier.InteractionResolved(scope, resolved)
	if emitRunning {
		p.mu.Lock()
		stillRunning := s.activeTurn == turn && !turn.finished && !turn.cancelled && !s.blocked && !turn.deferredFinish &&
			s.state == "running" && !hasPendingGrokInteractionLocked(turn)
		p.mu.Unlock()
		if stillRunning {
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:     "running",
				UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}

	// R11-P1-3: Wait for actual sink delivery of interaction.resolved (and any
	// session.updated:running) without holding p.mu BEFORE releasing native callbacks.
	p.orderedSink.WaitPublished(s.streamID)

	p.mu.Lock()
	turn.publishingResp--
	runDeferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredFinish && !turn.finished && s.activeTurn == turn
	defStop := turn.deferredStopReason
	defErr := turn.deferredErr
	p.mu.Unlock()

	if pi.kind == "permission" && pi.permReplyCh != nil {
		select {
		case pi.permReplyCh <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "selected", "optionId": optID}}:
		default:
		}
	} else if pi.extReplyCh != nil {
		select {
		case pi.extReplyCh <- extPayload:
		default:
		}
	}
	if runDeferred {
		p.finishTurn(s, turn, defStop, defErr)
	}
	return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
}

func (p *Proxy) handleSessionFork(ctx context.Context, raw json.RawMessage) (proxysdk.SessionForkResult, error) {
	var params proxysdk.SessionForkParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SourceSessionID == "" || params.SourceStreamID == "" || params.SessionID == "" {
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sourceSessionId, sourceStreamId, and sessionId are required."}
	}
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"sourceSessionId": params.SourceSessionID, "sourceStreamId": params.SourceStreamID, "anchor": params.Anchor, "hostServices": params.HostServices,
	})
	fp := string(fpBytes)

	p.mu.Lock()
	if prev, ok := p.forkLedger[params.SessionID]; ok {
		p.mu.Unlock()
		if prev.fingerprint != fp {
			return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("Fork target sessionId reused with different parameters.")
		}
		return prev.result, nil
	}
	if _, exists := p.sessions[params.SessionID]; exists {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("sessionId already belongs to an existing session.")
	}
	p.mu.Unlock()

	src, err := p.requireOrdinaryStream(params.SourceSessionID, params.SourceStreamID)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	srcCli, srcGen, cerr := p.ensureAttached(ctx, src)
	if cerr != nil {
		return proxysdk.SessionForkResult{}, cerr
	}
	p.mu.Lock()
	if src.activeTurn != nil && !src.activeTurn.finished {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrSessionBusy("Cannot fork while a turn is active.", true)
	}
	var origin proxysdk.ForkOrigin
	var inheritedPromptCount int
	var inheritedTurns []grokCompletedTurn
	forkReq := map[string]any{
		"sourceSessionId": src.nativeSessionID,
		"sourceCwd":       src.cwd,
		"newCwd":          src.cwd,
	}
	switch params.Anchor.Type {
	case "head":
		if len(src.finishedTurns) == 0 {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("Source session has no completed turn to fork from.")
		}
		last := src.finishedTurns[len(src.finishedTurns)-1]
		origin = proxysdk.ForkOrigin{Kind: "fork", SessionID: src.id, TurnID: last.TurnID, SourceTurnID: last.SourceTurnID}
		inheritedPromptCount = src.promptCount
		if inheritedPromptCount <= last.PromptIndex {
			inheritedPromptCount = last.PromptIndex + 1
		}
		inheritedTurns = append([]grokCompletedTurn(nil), src.finishedTurns...)
	case "turn":
		if params.Anchor.TurnID == "" || params.Anchor.SourceTurnID == "" {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "anchor.turnId and anchor.sourceTurnId are required."}
		}
		targetIdx := -1
		for _, ft := range src.finishedTurns {
			if ft.SourceTurnID == params.Anchor.SourceTurnID {
				targetIdx = ft.PromptIndex
				break
			}
		}
		if targetIdx < 0 {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("Requested fork turn boundary is unavailable.")
		}
		forkReq["targetPromptIndex"] = targetIdx
		origin = proxysdk.ForkOrigin{Kind: "fork", SessionID: src.id, TurnID: params.Anchor.TurnID, SourceTurnID: params.Anchor.SourceTurnID}
		inheritedPromptCount = targetIdx + 1
		for _, ft := range src.finishedTurns {
			if ft.PromptIndex <= targetIdx {
				inheritedTurns = append(inheritedTurns, ft)
			}
		}
	default:
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "anchor.type must be head or turn."}
	}
	cwd := src.cwd
	sandbox := src.sandboxProfile
	srcToolProfile := src.toolProfile
	p.mu.Unlock()

	rawFork, err := srcCli.CallOnGeneration(ctx, srcGen, ToWireExtMethod("x.ai/session/fork"), forkReq, 20*time.Second)
	if err != nil {
		if errors.Is(err, acp.ErrGenerationRetired) {
			return proxysdk.SessionForkResult{}, proxysdk.ErrSessionStale("Source Grok session runtime generation retired.")
		}
		return proxysdk.SessionForkResult{}, mapGrokACPError(err, false)
	}
	body, err := UnwrapExtMethodResult("x.ai/session/fork", rawFork)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	var forkResp struct {
		NewSessionID string `json:"newSessionId"`
	}
	_ = json.Unmarshal(body, &forkResp)
	if forkResp.NewSessionID == "" {
		return proxysdk.SessionForkResult{}, proxysdk.ErrRuntimeError("x.ai/session/fork did not return newSessionId.", true)
	}

	admitted, err := AdmitHostStreamableHTTP(params.HostServices)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	hostOnly := srcToolProfile == proxysdk.HostOnly
	restrictUserMCP := hostOnly || (admitted != nil && len(admitted.Servers) > 0)
	var diskNames []string
	if restrictUserMCP {
		diskNames = ScanDiskConfiguredMCPServers(cwd, p.getenv)
	}
	cli := p.newACPClient(cwd, sandbox, admitted, diskNames, restrictUserMCP, hostOnly)
	if _, err := cli.EnsureStarted(ctx); err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	cliGen := cli.ActiveGeneration()
	mcpServers, turnedOff := p.buildSessionMCPServers(ctx, cli, cliGen, diskNames, admitted, restrictUserMCP)
	rawForkResume, err := cli.CallOnGeneration(ctx, cliGen, "session/resume", map[string]any{
		"sessionId": forkResp.NewSessionID, "cwd": cwd, "mcpServers": mcpServers,
		"_meta": map[string]any{"clientIdentifier": OriginClientID},
	}, 20*time.Second)
	if err != nil {
		_ = cli.Stop()
		return proxysdk.SessionForkResult{}, mapGrokACPError(err, true)
	}
	// Layer 3 fail-closed MCP verification on fork resume as well!
	if admitted != nil && len(admitted.Names) > 0 {
		if err := p.verifySessionMCPBoundary(ctx, cli, cliGen, forkResp.NewSessionID, admitted, turnedOff); err != nil {
			_ = cli.Stop()
			return proxysdk.SessionForkResult{}, err
		}
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	forked := &grokSession{
		id:              params.SessionID,
		nativeSessionID: forkResp.NewSessionID,
		streamID:        proxysdk.NewUUID(),
		cwd:             cwd,
		state:           "idle",
		toolProfile:     srcToolProfile,
		sandboxProfile:  sandbox,
		permMode:        "default",
		client:          cli,
		clientGen:       cliGen,
		admittedMCP:     admitted,
		turnedOffMCP:    turnedOff,
		promptCount:     inheritedPromptCount,
		finishedTurns:   inheritedTurns,
		createdAt:       now,
		updatedAt:       now,
		replayStreamID:  "replay:grok:" + proxysdk.NewUUID(),
		replayEvents:    []proxysdk.ReplayEvent{},
	}
	p.observeSessionResponse(forked, rawForkResume)
	p.mu.Lock()
	p.sessions[forked.id] = forked
	p.byNative[forked.nativeSessionID] = forked
	p.scheduleIdleStopLocked(forked)
	res := proxysdk.SessionForkResult{Session: p.serializeSessionLocked(forked), Origin: origin}
	p.forkLedger[forked.id] = grokForkEntry{fingerprint: fp, result: res}
	p.mu.Unlock()
	return res, nil
}

func (p *Proxy) handleSidechatCreate(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatCreateParams
	if err := json.Unmarshal(raw, &params); err != nil || params.ParentSessionID == "" || params.ParentStreamID == "" || params.SidechatID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "parentSessionId, parentStreamId, and sidechatId are required."}
	}
	parent, err := p.requireOrdinaryStream(params.ParentSessionID, params.ParentStreamID)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	srcCli, srcGen, cerr := p.ensureAttached(ctx, parent)
	if cerr != nil {
		return proxysdk.SidechatResult{}, cerr
	}
	p.mu.Lock()
	anchor := proxysdk.SidechatAnchor{Type: "empty"}
	if len(parent.finishedTurns) > 0 {
		last := parent.finishedTurns[len(parent.finishedTurns)-1]
		anchor = proxysdk.SidechatAnchor{Type: "turn", TurnID: last.TurnID, SourceTurnID: last.SourceTurnID}
	}
	parentNative := parent.nativeSessionID
	cwd := parent.cwd
	sandbox := parent.sandboxProfile
	p.mu.Unlock()

	var targetNativeID string
	if anchor.Type == "turn" {
		rawFork, err := srcCli.CallOnGeneration(ctx, srcGen, ToWireExtMethod("x.ai/session/fork"), map[string]any{
			"sourceSessionId": parentNative, "sourceCwd": cwd, "newCwd": cwd,
		}, 20*time.Second)
		if err != nil {
			if errors.Is(err, acp.ErrGenerationRetired) {
				return proxysdk.SidechatResult{}, proxysdk.ErrSessionStale("Parent Grok session runtime generation retired.")
			}
			return proxysdk.SidechatResult{}, mapGrokACPError(err, false)
		}
		body, err := UnwrapExtMethodResult("x.ai/session/fork", rawFork)
		if err != nil {
			return proxysdk.SidechatResult{}, err
		}
		var fr struct {
			NewSessionID string `json:"newSessionId"`
		}
		_ = json.Unmarshal(body, &fr)
		targetNativeID = fr.NewSessionID
	}

	// Layer 2 MCP shadowing for Side Chats: populate diskNames and shadow every
	// configured MCP server via the dead-endpoint shadow server just like main sessions.
	diskNames := ScanDiskConfiguredMCPServers(cwd, p.getenv)
	cli := p.newACPClient(cwd, sandbox, nil, diskNames, true, false)
	if _, err := cli.EnsureStarted(ctx); err != nil {
		return proxysdk.SidechatResult{}, err
	}
	cliGen := cli.ActiveGeneration()
	mcpServers, turnedOff := p.buildSessionMCPServers(ctx, cli, cliGen, diskNames, nil, true)
	if targetNativeID != "" {
		if _, err := cli.CallOnGeneration(ctx, cliGen, "session/resume", map[string]any{
			"sessionId": targetNativeID, "cwd": cwd, "mcpServers": mcpServers,
		}, 20*time.Second); err != nil {
			_ = cli.Stop()
			return proxysdk.SidechatResult{}, mapGrokACPError(err, true)
		}
	} else {
		rawNew, err := cli.CallOnGeneration(ctx, cliGen, "session/new", map[string]any{"cwd": cwd, "mcpServers": mcpServers}, 20*time.Second)
		if err != nil {
			_ = cli.Stop()
			return proxysdk.SidechatResult{}, mapGrokACPError(err, false)
		}
		var nr struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(rawNew, &nr)
		targetNativeID = nr.SessionID
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	token, err := p.sidechat.Seal(proxysdk.SidechatResumeRecord{
		SidechatID:      params.SidechatID,
		ParentSessionID: params.ParentSessionID,
		NativeSessionID: targetNativeID,
		Anchor:          anchor,
		SessionConfig:   proxysdk.ConfigMap{"cwd": cwd, "sandbox_profile": sandbox},
		CreatedAt:       now,
	})
	if err != nil {
		_ = cli.Stop()
		return proxysdk.SidechatResult{}, err
	}
	sc := &grokSession{
		id:              params.SidechatID,
		nativeSessionID: targetNativeID,
		streamID:        proxysdk.NewUUID(),
		cwd:             cwd,
		state:           "idle",
		sandboxProfile:  sandbox,
		permMode:        "default",
		client:          cli,
		clientGen:       cliGen,
		turnedOffMCP:    turnedOff,
		isSidechat:      true,
		parentSessionID: params.ParentSessionID,
		resumeRef:       token,
		anchor:          anchor,
		createdAt:       now,
		updatedAt:       now,
	}
	return p.installSidechat(sc)
}

func (p *Proxy) handleSidechatResume(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatResumeParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SidechatID == "" || params.ParentSessionID == "" || params.ResumeRef.ID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sidechatId, parentSessionId, and resumeRef.id are required."}
	}
	rec, isClosed, err := p.sidechat.Unseal(params.ResumeRef.ID)
	if isClosed {
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("This Side Chat was permanently closed.")
	}
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	cwd, _ := rec.SessionConfig["cwd"].(string)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	sandbox, _ := rec.SessionConfig["sandbox_profile"].(string)
	if sandbox == "" {
		sandbox = "workspace"
	}
	diskNames := ScanDiskConfiguredMCPServers(cwd, p.getenv)
	cli := p.newACPClient(cwd, sandbox, nil, diskNames, true, false)
	if _, err := cli.EnsureStarted(ctx); err != nil {
		return proxysdk.SidechatResult{}, err
	}
	cliGen := cli.ActiveGeneration()
	mcpServers, turnedOff := p.buildSessionMCPServers(ctx, cli, cliGen, diskNames, nil, true)
	if _, err := cli.CallOnGeneration(ctx, cliGen, "session/resume", map[string]any{
		"sessionId": rec.NativeSessionID, "cwd": cwd, "mcpServers": mcpServers,
	}, 20*time.Second); err != nil {
		_ = cli.Stop()
		return proxysdk.SidechatResult{}, mapGrokACPError(err, true)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sc := &grokSession{
		id:              params.SidechatID,
		nativeSessionID: rec.NativeSessionID,
		streamID:        proxysdk.NewUUID(),
		cwd:             cwd,
		state:           "idle",
		sandboxProfile:  sandbox,
		permMode:        "default",
		client:          cli,
		clientGen:       cliGen,
		turnedOffMCP:    turnedOff,
		isSidechat:      true,
		parentSessionID: params.ParentSessionID,
		resumeRef:       params.ResumeRef.ID,
		anchor:          rec.Anchor,
		createdAt:       rec.CreatedAt,
		updatedAt:       now,
	}
	return p.installSidechat(sc)
}

func (p *Proxy) installSidechat(sc *grokSession) (proxysdk.SidechatResult, error) {
	p.mu.Lock()
	var previous *acp.Client
	if old := p.sessions[sc.id]; old != nil {
		if !old.isSidechat || old.closing || old.activeTurn != nil || old.terminalBusy > 0 || old.reattaching != nil {
			p.mu.Unlock()
			_ = sc.client.Stop()
			return proxysdk.SidechatResult{}, proxysdk.ErrSessionBusy("Cannot replace an active session.", true)
		}
		p.clearIdleStopLocked(old)
		old.closing = true
		previous = old.client
		if p.byNative[old.nativeSessionID] == old {
			delete(p.byNative, old.nativeSessionID)
		}
	}
	p.sessions[sc.id] = sc
	p.byNative[sc.nativeSessionID] = sc
	snap := p.serializeSidechatLocked(sc)
	p.mu.Unlock()
	if previous != nil {
		_ = previous.Stop()
	}
	return proxysdk.SidechatResult{Sidechat: snap}, nil
}

func (p *Proxy) handleSidechatClose(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatCloseResult, error) {
	var params proxysdk.SidechatCloseParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SidechatID == "" || params.ResumeRef.ID == "" {
		return proxysdk.SidechatCloseResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sidechatId and resumeRef.id are required."}
	}
	if closed, deleted, closedID := p.sidechat.IsClosed(params.ResumeRef.ID); closed {
		if closedID != "" && closedID != params.SidechatID {
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSidechatUnavailable("Side Chat resume reference belongs to another Side Chat.")
		}
		return proxysdk.SidechatCloseResult{OK: true, SidechatID: params.SidechatID, ProviderDataDeleted: deleted}, nil
	}
	var cli *acp.Client
	var cliGen int64
	var nativeID string
	var streamID string
	for {
		p.mu.Lock()
		sc := p.sessions[params.SidechatID]
		if sc == nil {
			p.mu.Unlock()
			break
		}
		if !sc.isSidechat {
			p.mu.Unlock()
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSessionStale("Target is not a Side Chat.")
		}
		sc.closing = true
		// R11-P1-2: If a sidechat turn is active, stop the client / finish the active turn
		// and wait for terminal publication BEFORE deleting stream sequencing state.
		if sc.activeTurn != nil && !sc.activeTurn.finished {
			turn := sc.activeTurn
			doneCh := turn.done
			stopCli := sc.client
			stopGen := sc.clientGen
			stopNative := sc.nativeSessionID
			p.mu.Unlock()
			if stopCli != nil {
				if stopGen > 0 {
					_ = stopCli.NotifyOnGeneration(stopGen, "session/cancel", map[string]any{
						"sessionId": stopNative,
						"_meta": map[string]any{
							"rewindIfNoOutput": false,
							"rewindIfPristine": false,
							"cancelSubagents":  true,
						},
					})
				}
				_ = stopCli.Stop()
			} else {
				p.finishTurn(sc, turn, "", proxysdk.ErrCancelled("Side Chat closed while turn was active."))
			}
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-ctx.Done():
					return proxysdk.SidechatCloseResult{}, proxysdk.ErrCancelled("Side Chat close cancelled while stopping active turn.")
				}
			}
			continue
		}
		if sc.terminalBusy > 0 && sc.terminalDone != nil {
			doneCh := sc.terminalDone
			p.mu.Unlock()
			select {
			case <-doneCh:
				continue
			case <-ctx.Done():
				return proxysdk.SidechatCloseResult{}, proxysdk.ErrCancelled("Side Chat close cancelled while draining terminal notifications.")
			}
		}
		cli = sc.client
		cliGen = sc.clientGen
		nativeID = sc.nativeSessionID
		streamID = sc.streamID
		if p.sessions[sc.id] == sc {
			delete(p.sessions, sc.id)
		}
		if p.byNative[nativeID] == sc {
			delete(p.byNative, nativeID)
		}
		p.mu.Unlock()
		break
	}
	if cli != nil {
		if cliGen > 0 {
			_, _ = cli.CallOnGeneration(ctx, cliGen, "session/close", map[string]any{"sessionId": nativeID}, 5*time.Second)
		}
		_ = cli.Stop()
	}
	if streamID != "" {
		p.orderedSink.WaitDrained(streamID)
		p.orderedSink.Delete(streamID)
		p.seqs.Delete(streamID)
	}
	if err := p.sidechat.MarkClosed(params.ResumeRef.ID, params.SidechatID, false); err != nil {
		return proxysdk.SidechatCloseResult{}, err
	}
	return proxysdk.SidechatCloseResult{OK: true, SidechatID: params.SidechatID, ProviderDataDeleted: false}, nil
}

func (p *Proxy) findOwnedSessionLocked(owner *acp.Client, nativeID string) *grokSession {
	if s := p.byNative[nativeID]; s != nil && s.client == owner {
		return s
	}
	for _, cand := range p.sessions {
		if cand.client == owner && (nativeID == "" || cand.nativeSessionID == nativeID) {
			return cand
		}
	}
	return nil
}

func (p *Proxy) onSessionUpdate(owner *acp.Client, n acp.SessionNotification) {
	var upd map[string]any
	if json.Unmarshal(n.Update, &upd) != nil {
		return
	}
	kind, _ := upd["sessionUpdate"].(string)

	p.mu.Lock()
	s := p.findOwnedSessionLocked(owner, n.SessionID)
	if s == nil {
		p.mu.Unlock()
		return
	}

	// Discard replay notifications when recovering a stopped child via session/load fallback.
	if s.suppressLoadUpdates {
		p.mu.Unlock()
		return
	}

	// Capture load-time history replay registered BEFORE session/load!
	if s.capturingLoad {
		p.captureLoadUpdateLocked(s, kind, upd)
		p.mu.Unlock()
		return
	}

	// Track background tasks and reset idle timer on any native session activity (GROK-P1-4 / c277d3cb).
	p.observeBackgroundTasksLocked(s, kind, upd)
	if s.activeTurn == nil || s.activeTurn.finished {
		p.scheduleIdleStopLocked(s)
	}

	// Process config_option_update and current_model_update even outside an active turn (GROK-P1-3).
	switch kind {
	case "config_option_update":
		var cfgPayload struct {
			ConfigOptions []acp.ConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(n.Update, &cfgPayload) == nil && len(cfgPayload.ConfigOptions) > 0 {
			catChanged, newCatRev := p.adoptNativeConfigLocked(s, cfgPayload.ConfigOptions)
			now := time.Now().UTC().Format(time.RFC3339Nano)
			s.updatedAt = now
			turnOpts, turnRev := p.projectTurnConfigLocked(s)
			sScope := proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}
			state := s.state
			p.mu.Unlock()
			p.notifier.SessionUpdated(sScope, proxysdk.SessionUpdatedData{
				State:              state,
				TurnConfigOptions:  turnOpts,
				TurnConfigRevision: turnRev,
				UpdatedAt:          now,
			})
			if catChanged {
				p.notifier.CatalogChanged("updated", newCatRev)
			}
			return
		}
		p.mu.Unlock()
		return

	case "current_model_update":
		modelID, _ := upd["currentModelId"].(string)
		if modelID == "" {
			modelID, _ = upd["modelId"].(string)
		}
		if modelID != "" {
			prevCatRev := p.lastCatalogRev
			if prevCatRev == "" {
				prevCatRev = p.buildCatalogLocked(nil).CatalogRevision
			}
			s.model = modelID
			p.currentModel = modelID
			for i := range s.nativeConfigOptions {
				if isGrokModelOpt(s.nativeConfigOptions[i]) {
					s.nativeConfigOptions[i].CurrentValue = modelID
				}
			}
			if meta, ok := upd["_meta"].(map[string]any); ok {
				if eff, ok := meta["reasoningEffort"].(string); ok && eff != "" {
					s.effort = eff
					for i := range s.nativeConfigOptions {
						if isGrokEffortOpt(s.nativeConfigOptions[i]) {
							s.nativeConfigOptions[i].CurrentValue = eff
						}
					}
				}
			}
			// Ensure model is in p.models if not already listed.
			foundModel := false
			for _, m := range p.models {
				if m.ModelID == modelID {
					foundModel = true
					break
				}
			}
			if !foundModel {
				name, _ := upd["name"].(string)
				if name == "" {
					name = modelID
				}
				p.models = append(p.models, grokModel{ModelID: modelID, Name: name})
			}
			newCatRev := p.buildCatalogLocked(nil).CatalogRevision
			catChanged := newCatRev != prevCatRev
			p.lastCatalogRev = newCatRev
			now := time.Now().UTC().Format(time.RFC3339Nano)
			s.updatedAt = now
			turnOpts, turnRev := p.projectTurnConfigLocked(s)
			sScope := proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}
			state := s.state
			p.mu.Unlock()
			p.notifier.SessionUpdated(sScope, proxysdk.SessionUpdatedData{
				State:              state,
				TurnConfigOptions:  turnOpts,
				TurnConfigRevision: turnRev,
				UpdatedAt:          now,
			})
			if catChanged {
				p.notifier.CatalogChanged("updated", newCatRev)
			}
			return
		}
		p.mu.Unlock()
		return
	}

	turn := s.activeTurn
	if turn != nil && turn.publishingStart {
		turn.early = append(turn.early, grokEarly{update: upd})
		turn = nil
	}
	p.mu.Unlock()
	if turn != nil {
		p.publishTurnUpdate(s, turn, upd)
	}
}

// publishTurnUpdate sends what an update of the CLI says about its turn.
func (p *Proxy) publishTurnUpdate(s *grokSession, turn *grokActiveTurn, upd map[string]any) {
	kind, _ := upd["sessionUpdate"].(string)
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}

	switch kind {
	case "agent_message_chunk", "agent_thought_chunk":
		c, _ := upd["content"].(map[string]any)
		text, _ := c["text"].(string)
		if text == "" {
			p.mu.Unlock()
			return
		}
		cKind := "text"
		baseCID := "msg-" + turn.turnID
		if kind == "agent_thought_chunk" {
			cKind = "reasoning"
			baseCID = "thought-" + turn.turnID
		}
		p.mu.Unlock()
		// P1-5: Segment accumulated content before content.delta or content.completed can
		// exceed the 16 MiB proxysdk NDJSON frame limit.
		for _, chunk := range eventorder.SplitContentForFrameBudget(text, eventorder.MaxContentFrameJSONBytes) {
			chunkJSON := eventorder.JsonEncodedStringLen(chunk)
			var (
				closeCID  string
				closeText string
				emitCID   string
				emitScope proxysdk.TurnScope
			)
			p.mu.Lock()
			if s.activeTurn != turn || turn.finished {
				p.mu.Unlock()
				return
			}
			if turn.contentSeg == nil {
				turn.contentSeg = make(map[string]int)
			}
			if turn.contentJSONLen == nil {
				turn.contentJSONLen = make(map[string]int)
			}
			seg := turn.contentSeg[baseCID]
			cid := fmt.Sprintf("grok:v2:%s|%d", eventorder.EncodeInjectiveIDPart(baseCID), seg+1)
			curJSON := turn.contentJSONLen[cid]
			if curJSON > 0 && curJSON+chunkJSON > eventorder.MaxContentFrameJSONBytes {
				closeCID = cid
				closeText = turn.contentText[cid]
				delete(turn.contentOpen, cid)
				delete(turn.contentText, cid)
				delete(turn.contentJSONLen, cid)
				p.appendReplayLocked(s, proxysdk.NotifyContentCompleted, turn.sourceTurnID, proxysdk.ContentCompletedData{
					ContentID: closeCID, Kind: cKind, Format: grokContentFormat(cKind), Content: closeText,
				})
				seg++
				turn.contentSeg[baseCID] = seg
				cid = fmt.Sprintf("grok:v2:%s|%d", eventorder.EncodeInjectiveIDPart(baseCID), seg+1)
				curJSON = 0
			}
			turn.contentOpen[cid] = cKind
			turn.contentText[cid] += chunk
			if curJSON == 0 {
				turn.contentJSONLen[cid] = chunkJSON
			} else {
				turn.contentJSONLen[cid] = curJSON + chunkJSON - 2
			}
			emitCID = cid
			emitScope = scope
			p.mu.Unlock()

			if closeCID != "" {
				p.notifier.ContentCompleted(emitScope, proxysdk.ContentCompletedData{
					ContentID: closeCID, Kind: cKind, Format: grokContentFormat(cKind), Content: closeText,
				})
			}
			p.notifier.ContentDelta(emitScope, proxysdk.ContentDeltaData{
				ContentID: emitCID, Kind: cKind, Format: grokContentFormat(cKind), Delta: chunk,
			})
		}

	case "tool_call", "tool_call_update":
		rawTCID, _ := upd["toolCallId"].(string)
		tcID := ""
		if rawTCID != "" {
			// R13-P1-3: Always encode tool call IDs into disjoint tagged namespaces.
			tcID = eventorder.EncodeDisjointWireID("grok-tc", rawTCID)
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
		diffText := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(extractDiffFromToolUpdate(upd)), eventorder.MaxWireDiffBytes)
		p.mu.Unlock()
		if tcID != "" {
			presData := map[string]any{"name": title}
			for k, v := range upd {
				if k == "name" {
					continue
				}
				presData[k] = proxysdk.RedactToolValue(v)
			}
			p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
				ActivityID:   tcID,
				Kind:         "tool",
				Title:        title,
				Status:       st,
				Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: proxysdk.BoundPresentationData("tool", presData, proxysdk.MaxActivityJSONBytes)},
			})
		}
		if diffText != "" {
			p.notifier.DiffUpdated(scope, proxysdk.DiffUpdatedData{
				DiffID: eventorder.EncodeDisjointWireID("grok-diff", rawTCID),
				Diff:   eventorder.BoundWireStringJSON(diffText, proxysdk.MaxActivityJSONBytes),
			})
		}

	case "plan":
		entries, _ := upd["entries"].([]any)
		steps := make([]proxysdk.PlanStep, 0, len(entries))
		for i, re := range entries {
			m, _ := re.(map[string]any)
			if m == nil {
				continue
			}
			text, _ := m["content"].(string)
			status, _ := m["status"].(string)
			if status == "" {
				status = "pending"
			}
			steps = append(steps, proxysdk.PlanStep{ID: fmt.Sprintf("step-%d", i+1), Text: text, Status: status})
		}
		// R13-P1-1: Budget complete JSON-serialized plan steps strictly under frame limit.
		steps = eventorder.BoundPlanSteps(steps, eventorder.MaxPlanPayloadJSONBytes)
		p.mu.Unlock()
		p.notifier.PlanUpdated(scope, proxysdk.PlanUpdatedData{PlanID: "plan-" + turn.turnID, Title: "Plan", Steps: steps})

	case "usage_update":
		usedF, hasUsed := upd["used"].(float64)
		sizeF, hasSize := upd["size"].(float64)
		p.mu.Unlock()
		if hasUsed && usedF >= 0 {
			u := proxysdk.UsageUpdatedData{
				HasContext: true,
				Context:    &proxysdk.ContextUsage{Used: int64(usedF)},
			}
			if hasSize && sizeF > 0 {
				w := int64(sizeF)
				u.Context.Window = &w
			}
			p.notifier.TurnUsageUpdated(scope, u)
		}

	case "background_tasks", "task_backgrounded", "task_completed":
		acts := buildBackgroundTaskActivities(kind, upd)
		for _, act := range acts {
			if act.Status == "running" {
				turn.activityOpen[act.ActivityID] = act.Title
			} else {
				delete(turn.activityOpen, act.ActivityID)
			}
		}
		p.mu.Unlock()
		for _, act := range acts {
			p.notifier.ActivityUpdated(scope, act)
		}

	default:
		p.mu.Unlock()
	}
}

func mapBackgroundTaskStatus(eventKind string, rawStatus any) string {
	st := strings.ToLower(strings.TrimSpace(fmt.Sprint(rawStatus)))
	if rawStatus == nil {
		st = ""
	}
	switch eventKind {
	case "task_backgrounded":
		return "running"
	case "task_completed":
		switch st {
		case "failed", "error", "errored":
			return "failed"
		case "cancelled", "canceled", "interrupted", "killed":
			return "cancelled"
		default:
			return "succeeded"
		}
	default:
		if backgroundTaskActive(rawStatus) {
			return "running"
		}
		switch st {
		case "failed", "error", "errored":
			return "failed"
		case "cancelled", "canceled", "interrupted", "killed":
			return "cancelled"
		default:
			return "succeeded"
		}
	}
}

func buildBackgroundTaskActivity(eventKind string, entry map[string]any) (proxysdk.ActivityUpdatedData, bool) {
	if entry == nil {
		return proxysdk.ActivityUpdatedData{}, false
	}
	tid, _ := entry["task_id"].(string)
	if tid == "" {
		tid, _ = entry["taskId"].(string)
	}
	if tid == "" {
		return proxysdk.ActivityUpdatedData{}, false
	}
	actID := eventorder.EncodeDisjointWireID("grok-bgtask", tid)
	status := mapBackgroundTaskStatus(eventKind, entry["status"])
	rawType := ""
	for _, k := range []string{"task_type", "taskType", "kind", "type"} {
		if s, ok := entry[k].(string); ok && s != "" {
			rawType = strings.ToLower(s)
			break
		}
	}
	actKind := "task"
	presType := "task"
	if strings.Contains(rawType, "agent") || strings.Contains(rawType, "subagent") {
		actKind = "agent"
		presType = "agent"
	}
	title := ""
	for _, k := range []string{"title", "description", "label", "name", "command"} {
		if s, ok := entry[k].(string); ok && strings.TrimSpace(s) != "" {
			title = s
			break
		}
	}
	if title == "" {
		title = "Background task"
	}
	title = eventorder.BoundWireStringJSON(proxysdk.RedactToolText(title), eventorder.MaxWireLabelBytes)
	if strings.TrimSpace(title) == "" {
		title = "Background task"
	}
	summary := ""
	for _, k := range []string{"summary", "output", "message", "command"} {
		if s, ok := entry[k].(string); ok && strings.TrimSpace(s) != "" {
			summary = eventorder.BoundWireStringJSON(proxysdk.RedactToolText(s), 4096)
			break
		}
	}
	presData := map[string]any{
		"taskId": proxysdk.RedactToolText(tid),
		"status": status,
	}
	if actKind == "agent" {
		presData["agentId"] = proxysdk.RedactToolText(tid)
		agentState := status
		if status == "succeeded" {
			agentState = "completed"
		}
		presData["state"] = agentState
	}
	for k, v := range entry {
		if k == "task_id" || k == "taskId" || k == "status" {
			continue
		}
		presData[k] = proxysdk.RedactToolValue(v)
	}
	return proxysdk.ActivityUpdatedData{
		ActivityID: actID,
		Kind:       actKind,
		Title:      title,
		Status:     status,
		Summary:    summary,
		Presentation: proxysdk.ActivityPresentation{
			Type: presType,
			Data: proxysdk.BoundPresentationData(presType, presData, proxysdk.MaxActivityJSONBytes),
		},
	}, true
}

func buildBackgroundTaskActivities(eventKind string, upd map[string]any) []proxysdk.ActivityUpdatedData {
	if eventKind == "background_tasks" {
		rawTasks, _ := upd["tasks"].([]any)
		out := make([]proxysdk.ActivityUpdatedData, 0, len(rawTasks))
		for _, rt := range rawTasks {
			if m, ok := rt.(map[string]any); ok {
				if act, ok := buildBackgroundTaskActivity(eventKind, m); ok {
					out = append(out, act)
				}
			}
		}
		return out
	}
	entry := upd
	if snap, ok := upd["task_snapshot"].(map[string]any); ok && snap != nil {
		merged := make(map[string]any, len(upd)+len(snap))
		for k, v := range upd {
			merged[k] = v
		}
		for k, v := range snap {
			merged[k] = v
		}
		entry = merged
	}
	if act, ok := buildBackgroundTaskActivity(eventKind, entry); ok {
		return []proxysdk.ActivityUpdatedData{act}
	}
	return nil
}

func (p *Proxy) captureLoadUpdateLocked(s *grokSession, kind string, upd map[string]any) {
	switch kind {
	case "user_message_chunk":
		if s.replayTurnOpen {
			p.appendReplayLocked(s, proxysdk.NotifyTurnCompleted, s.replayTurnID, proxysdk.TurnCompletedData{StopReason: "completed"})
		}
		c, _ := upd["content"].(map[string]any)
		text, _ := c["text"].(string)
		idx := s.promptCount
		s.promptCount++
		tid := stableGrokID("grok-turn", []any{s.nativeSessionID, idx, text}, 24)
		s.replayTurnID = tid
		s.replayTurnOpen = true
		p.appendReplayLocked(s, proxysdk.NotifyTurnStarted, tid, map[string]any{})
		p.appendReplayLocked(s, proxysdk.NotifyInputRecorded, tid, proxysdk.InputRecordedData{
			Input: []proxysdk.InputItem{{Type: "text", Text: text}},
		})
	case "agent_message_chunk", "agent_thought_chunk":
		if !s.replayTurnOpen {
			return
		}
		c, _ := upd["content"].(map[string]any)
		text, _ := c["text"].(string)
		if text == "" {
			return
		}
		cKind := "text"
		if kind == "agent_thought_chunk" {
			cKind = "reasoning"
		}
		p.appendReplayLocked(s, proxysdk.NotifyContentCompleted, s.replayTurnID, proxysdk.ContentCompletedData{
			ContentID: fmt.Sprintf("hist-%d", s.replaySeq+1), Kind: cKind, Format: grokContentFormat(cKind), Content: text,
		})
	}
}

func (p *Proxy) appendReplayLocked(s *grokSession, method, sourceTurnID string, data any) {
	s.replaySeq++
	s.replayEvents = append(s.replayEvents, proxysdk.ReplayEvent{
		Method:         method,
		EventID:        stableGrokID("rep", []any{s.id, s.replaySeq, method}, 20),
		SessionID:      s.id,
		ReplayStreamID: s.replayStreamID,
		Sequence:       s.replaySeq,
		SourceTurnID:   sourceTurnID,
		EmittedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		Data:           data,
	})
}

func (p *Proxy) onPermissionRequest(owner *acp.Client, req acp.PermissionRequest) acp.PermissionResponse {
	p.mu.Lock()
	s := p.findOwnedSessionLocked(owner, req.SessionID)
	if s == nil || s.activeTurn == nil || s.activeTurn.finished || s.activeTurn.cancelled || s.activeTurn.deferredFinish {
		p.mu.Unlock()
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	if s.toolProfile == proxysdk.HostOnly {
		defer p.mu.Unlock()
		if s.admittedMCP != nil {
			for _, srvName := range s.admittedMCP.Names {
				if !proxysdk.HostMCPCall(req.ToolCall, srvName) {
					continue
				}
				for _, opt := range req.Options {
					if opt.Kind == "allow_once" && opt.OptionID != "" {
						return acp.PermissionResponse{Outcome: map[string]any{"outcome": "selected", "optionId": opt.OptionID}}
					}
				}
			}
		}
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	turn := s.activeTurn
	intID := proxysdk.NewInteractionID("grok-perm", p.intSeq.Add(1))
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
		title = "Grok permission request"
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
		p.mu.Unlock()
		p.finishTurn(s, turn, "", proxysdk.ErrRuntimeError("Interaction request exceeds protocol frame budget and cannot be represented without dropping decisions.", false))
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	advertisedOpts := make(map[string]string, len(reqData.Actions))
	for _, a := range reqData.Actions {
		advertisedOpts[a.ID] = optMap[a.ID]
	}
	ch := make(chan acp.PermissionResponse, 1)
	pi := &grokPendingInteraction{
		interactionID: intID,
		kind:          "permission",
		optionByAct:   advertisedOpts,
		permReplyCh:   ch,
	}
	turn.interactions[intID] = pi
	s.state = "waiting_interaction"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	// R12-P1-4: Defer early permission publication until TurnStarted/running finishes.
	if turn.publishingStart {
		turn.early = append(turn.early, grokEarly{
			scope: scope,
			intID: intID,
			data:  reqData,
		})
		p.mu.Unlock()
		return <-ch
	}
	pubDone := make(chan struct{})
	pi.publishing = true
	pi.pubDone = pubDone
	turn.publishingResp++
	p.mu.Unlock()

	// P1-1: Publish InteractionRequested while pi.publishing=true, pi.published=false so
	// concurrent interrupts defer interaction.resolved until strictly AFTER this returns.
	p.notifier.InteractionRequested(scope, reqData)
	p.mu.Lock()
	pi.publishing = false
	pi.published = true
	close(pubDone)
	emitDeferredCancel := pi.resolved && !pi.resolvedEmit
	cancelOutcome := pi.cancelOutcome
	if emitDeferredCancel {
		pi.resolvedEmit = true
		if cancelOutcome == "" {
			cancelOutcome = "cancelled"
		}
	}
	emitWaiting := !emitDeferredCancel && s.activeTurn == turn && !turn.finished && !turn.cancelled && !s.blocked && !turn.deferredFinish &&
		s.state == "waiting_interaction" && hasPendingGrokInteractionLocked(turn)
	p.mu.Unlock()
	if emitDeferredCancel {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       cancelOutcome,
		})
		// R11-P1-3: Wait for actual publication before returning cancellation to ACP.
		p.orderedSink.WaitPublished(s.streamID)
	} else if emitWaiting {
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:     "waiting_interaction",
			UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	p.mu.Lock()
	turn.publishingResp--
	runDeferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredFinish && !turn.finished && s.activeTurn == turn
	defStop := turn.deferredStopReason
	defErr := turn.deferredErr
	p.mu.Unlock()
	if runDeferred {
		p.finishTurn(s, turn, defStop, defErr)
	}
	if emitDeferredCancel {
		return acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}

	return <-ch
}

func parseAskUserQuestionInputs(payload map[string]any) ([]proxysdk.InteractionInput, []proxysdk.InteractionAction, map[string]string, map[string]any) {
	inputs := []proxysdk.InteractionInput{}
	rawQuestions, _ := payload["questions"].([]any)
	for _, rq := range rawQuestions {
		q, _ := rq.(map[string]any)
		if q == nil {
			continue
		}
		label, _ := q["question"].(string)
		if label == "" {
			continue
		}
		rawOpts, _ := q["options"].([]any)
		var choices []proxysdk.InteractionChoice
		var described []string
		for _, ro := range rawOpts {
			opt, _ := ro.(map[string]any)
			if opt == nil {
				continue
			}
			val, _ := opt["label"].(string)
			if val == "" {
				continue
			}
			if desc, _ := opt["description"].(string); desc != "" {
				described = append(described, val+" - "+desc)
			}
			choices = append(choices, proxysdk.InteractionChoice{Value: val, DisplayName: val})
		}
		descStr := strings.Join(described, "\n")
		multi := q["multiSelect"] == true || q["multi_select"] == true
		if len(choices) > 0 {
			inType := "single_select"
			if multi {
				inType = "multi_select"
			}
			inputs = append(inputs, proxysdk.InteractionInput{
				ID:          label,
				Type:        inType,
				Label:       label,
				Required:    false,
				Description: descStr,
				Choices:     choices,
			})
		} else {
			inputs = append(inputs, proxysdk.InteractionInput{
				ID:          label,
				Type:        "text",
				Label:       label,
				Required:    false,
				Description: descStr,
			})
		}
	}
	actions := []proxysdk.InteractionAction{
		{ID: "submit", Label: "Submit", Style: "primary"},
		{ID: "cancel", Label: "Cancel", Style: "danger"},
	}
	optByAct := map[string]string{"submit": "submit", "cancel": "cancel"}
	if mode, _ := payload["mode"].(string); mode == "plan" {
		actions = append(actions,
			proxysdk.InteractionAction{ID: "chat_about_this", Label: "Chat about this", Style: "secondary"},
			proxysdk.InteractionAction{ID: "skip_interview", Label: "Skip interview", Style: "secondary"},
		)
		optByAct["chat_about_this"] = "chat_about_this"
		optByAct["skip_interview"] = "skip_interview"
	}
	ctxMap := map[string]any{
		"gian.cancelInputOptionalActions": []string{"cancel"},
	}
	if rawQuestions != nil {
		ctxMap["questions"] = rawQuestions
	}
	return inputs, actions, optByAct, ctxMap
}

func parseElicitInputsFromSchema(schema any) ([]proxysdk.InteractionInput, map[string]elicitField, bool) {
	root, ok := schema.(map[string]any)
	if !ok || root == nil {
		return nil, nil, false
	}
	if t, _ := root["type"].(string); t != "object" {
		return nil, nil, false
	}
	rawProps, hasProps := root["properties"]
	if !hasProps {
		return nil, nil, false
	}
	props, ok := rawProps.(map[string]any)
	if !ok || props == nil {
		return nil, nil, false
	}
	reqSet := make(map[string]bool)
	if reqList, ok := root["required"].([]any); ok {
		for _, item := range reqList {
			if s, ok := item.(string); ok && s != "" {
				reqSet[s] = true
			}
		}
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		if k == "" {
			return nil, nil, false
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	inputs := make([]proxysdk.InteractionInput, 0, len(keys))
	fields := make(map[string]elicitField, len(keys))
	for _, name := range keys {
		prop, ok := props[name].(map[string]any)
		if !ok || prop == nil {
			return nil, nil, false
		}
		label, _ := prop["title"].(string)
		if label == "" {
			label = name
		}
		desc, _ := prop["description"].(string)
		required := reqSet[name]
		propType, _ := prop["type"].(string)
		switch propType {
		case "boolean":
			inputs = append(inputs, proxysdk.InteractionInput{
				ID:          name,
				Type:        "single_select",
				Label:       label,
				Required:    required,
				Description: desc,
				Choices: []proxysdk.InteractionChoice{
					{Value: "true", DisplayName: "True"},
					{Value: "false", DisplayName: "False"},
				},
			})
			fields[name] = elicitField{kind: "boolean", required: required}
		case "string":
			if rawEnum, hasEnum := prop["enum"]; hasEnum {
				enumSlice, ok := rawEnum.([]any)
				if !ok || len(enumSlice) == 0 {
					return nil, nil, false
				}
				vals := make([]string, 0, len(enumSlice))
				for _, ev := range enumSlice {
					s, ok := ev.(string)
					if !ok {
						return nil, nil, false
					}
					vals = append(vals, s)
				}
				enumNames, _ := prop["enumNames"].([]any)
				choices := make([]proxysdk.InteractionChoice, 0, len(vals))
				for i, v := range vals {
					disp := v
					if i < len(enumNames) {
						if dn, ok := enumNames[i].(string); ok && dn != "" {
							disp = dn
						}
					}
					choices = append(choices, proxysdk.InteractionChoice{Value: v, DisplayName: disp})
				}
				inputs = append(inputs, proxysdk.InteractionInput{
					ID:          name,
					Type:        "single_select",
					Label:       label,
					Required:    required,
					Description: desc,
					Choices:     choices,
				})
				fields[name] = elicitField{kind: "string", required: required, options: vals}
				continue
			}
			in := proxysdk.InteractionInput{
				ID:          name,
				Type:        "text",
				Label:       label,
				Required:    required,
				Description: desc,
			}
			f := elicitField{kind: "string", required: required}
			if rawMin, ok := prop["minLength"].(float64); ok && rawMin >= 0 && rawMin == float64(int(rawMin)) {
				v := int(rawMin)
				in.MinimumLength = &v
				f.minLen = &v
			}
			if rawMax, ok := prop["maxLength"].(float64); ok && rawMax >= 0 && rawMax == float64(int(rawMax)) {
				v := int(rawMax)
				in.MaximumLength = &v
				f.maxLen = &v
			}
			inputs = append(inputs, in)
			fields[name] = f
		default:
			return nil, nil, false
		}
	}
	return inputs, fields, true
}

func buildElicitContentFromValues(fields map[string]elicitField, values map[string]any) (map[string]any, error) {
	content := make(map[string]any, len(fields))
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, id := range keys {
		field := fields[id]
		raw, exists := values[id]
		if !exists || raw == nil {
			if field.required {
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q is required.", id)}
			}
			continue
		}
		if field.kind == "boolean" {
			switch v := raw.(type) {
			case bool:
				content[id] = v
			case string:
				if v == "true" {
					content[id] = true
				} else if v == "false" {
					content[id] = false
				} else {
					return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q must be a boolean choice.", id)}
				}
			default:
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q must be a boolean choice.", id)}
			}
			continue
		}
		str, ok := raw.(string)
		if !ok {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q must be a string.", id)}
		}
		if field.required && len(str) == 0 {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q is required.", id)}
		}
		if len(field.options) > 0 && !slices.Contains(field.options, str) {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q is not one of the offered values.", id)}
		}
		if len(str) > 0 {
			runeLen := len([]rune(str))
			if field.minLen != nil && runeLen < *field.minLen {
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q must be at least %d characters.", id, *field.minLen)}
			}
			if field.maxLen != nil && runeLen > *field.maxLen {
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Elicitation field %q must be at most %d characters.", id, *field.maxLen)}
			}
		}
		content[id] = str
	}
	return content, nil
}

func buildGrokExtInteractionResponse(pi *grokPendingInteraction, actionID string, values map[string]any) (map[string]any, error) {
	switch pi.kind {
	case "plan":
		if actionID == "approve" || actionID == "submit" {
			return map[string]any{"outcome": "approved"}, nil
		}
		res := map[string]any{"outcome": "cancelled"}
		if fb, ok := values["feedback"].(string); ok && fb != "" {
			res["feedback"] = fb
		}
		return res, nil
	case "elicit":
		switch actionID {
		case "submit":
			content, err := buildElicitContentFromValues(pi.elicitFields, values)
			if err != nil {
				return nil, err
			}
			return map[string]any{"action": "accept", "content": content}, nil
		case "decline":
			return map[string]any{"action": "decline"}, nil
		default:
			return map[string]any{"action": "cancel"}, nil
		}
	default: // "question"
		switch actionID {
		case "submit":
			answers := make(map[string][]string)
			for k, v := range values {
				if k == "annotations" {
					continue
				}
				switch tv := v.(type) {
				case string:
					answers[k] = []string{tv}
				case []any:
					var arr []string
					allStr := true
					for _, elem := range tv {
						if s, ok := elem.(string); ok {
							arr = append(arr, s)
						} else {
							allStr = false
							break
						}
					}
					if allStr {
						answers[k] = arr
					}
				}
			}
			res := map[string]any{"outcome": "accepted", "answers": answers}
			if rawAnn, ok := values["annotations"].(map[string]any); ok && len(rawAnn) > 0 {
				anns := make(map[string]map[string]any)
				for k, v := range rawAnn {
					if m, ok := v.(map[string]any); ok {
						entry := map[string]any{}
						if pv, ok := m["preview"].(string); ok {
							entry["preview"] = pv
						}
						if nt, ok := m["notes"].(string); ok {
							entry["notes"] = nt
						}
						anns[k] = entry
					}
				}
				if len(anns) > 0 {
					res["annotations"] = anns
				}
			}
			return res, nil
		case "chat_about_this", "skip_interview":
			partial := make(map[string]string)
			for k, v := range values {
				switch tv := v.(type) {
				case string:
					partial[k] = tv
				case []any:
					if len(tv) > 0 {
						if s, ok := tv[0].(string); ok {
							partial[k] = s
						}
					}
				}
			}
			return map[string]any{"outcome": actionID, "partial_answers": partial}, nil
		default:
			return map[string]any{"outcome": "cancelled"}, nil
		}
	}
}

func (p *Proxy) onReverseRequest(owner *acp.Client, method string, rawParams json.RawMessage) (any, error) {
	logical := FromWireExtMethod(method)
	if logical != "x.ai/ask_user_question" && logical != "x.ai/exit_plan_mode" && logical != "x.ai/mcp/elicit" && logical != "x.ai/elicit" {
		return nil, &acp.RPCError{Code: proxysdk.CodeMethodNotFound, Message: fmt.Sprintf("Method not found: %s", logical)}
	}
	var payload map[string]any
	_ = json.Unmarshal(rawParams, &payload)
	if payload == nil {
		payload = map[string]any{}
	}
	sid, _ := payload["sessionId"].(string)

	kind := "question"
	if logical == "x.ai/exit_plan_mode" {
		kind = "plan"
	} else if logical == "x.ai/mcp/elicit" || logical == "x.ai/elicit" {
		kind = "elicit"
	}

	p.mu.Lock()
	s := p.findOwnedSessionLocked(owner, sid)
	if s == nil {
		p.mu.Unlock()
		return nil, &acp.RPCError{Code: proxysdk.CodeInvalidParams, Message: "Unknown or unowned sessionId for reverse request."}
	}
	if s.activeTurn == nil || s.activeTurn.finished || s.activeTurn.cancelled || s.activeTurn.deferredFinish || s.toolProfile == proxysdk.HostOnly {
		p.mu.Unlock()
		if kind == "elicit" {
			return map[string]any{"action": "decline", "cancelled": true}, nil
		}
		return map[string]any{"outcome": "cancelled", "cancelled": true}, nil
	}
	turn := s.activeTurn

	var (
		title        string
		presentation proxysdk.InteractionPresentation
		inputs       []proxysdk.InteractionInput
		actions      []proxysdk.InteractionAction
		optByAct     map[string]string
		ctxMap       map[string]any
		elicitFields map[string]elicitField
	)
	switch kind {
	case "plan":
		title = "Grok requests plan approval"
		presentation = proxysdk.InteractionPresentation{Kind: "permission", Tone: "warning"}
		inputs = []proxysdk.InteractionInput{{
			ID:       "feedback",
			Type:     "text",
			Label:    "Feedback when returning the plan (optional)",
			Required: false,
		}}
		actions = []proxysdk.InteractionAction{
			{ID: "approve", Label: "Approve plan", Style: "primary"},
			{ID: "cancel", Label: "Cancel", Style: "danger"},
		}
		optByAct = map[string]string{"approve": "approve", "cancel": "cancel"}
		ctxMap = map[string]any{
			"gian.cancelInputOptionalActions": []string{"cancel"},
		}
		planText, _ := payload["planContent"].(string)
		if planText == "" {
			planText, _ = payload["plan"].(string)
		}
		if planText != "" {
			ctxMap["subject"] = planText
			ctxMap["plan"] = planText
		}
	case "elicit":
		parsedInputs, parsedFields, ok := parseElicitInputsFromSchema(payload["requestedSchema"])
		if !ok {
			// Unsupported or missing elicitation schema: decline immediately without
			// advertising a form whose submission cannot be reconstructed honestly.
			p.mu.Unlock()
			return map[string]any{"action": "decline"}, nil
		}
		title = "Grok MCP server requests input"
		presentation = proxysdk.InteractionPresentation{Kind: "permission", Tone: "warning"}
		inputs = parsedInputs
		elicitFields = parsedFields
		actions = []proxysdk.InteractionAction{
			{ID: "submit", Label: "Submit", Style: "primary"},
			{ID: "decline", Label: "Decline", Style: "danger"},
			{ID: "cancel", Label: "Cancel", Style: "danger"},
		}
		optByAct = map[string]string{"submit": "submit", "decline": "decline", "cancel": "cancel"}
		ctxMap = map[string]any{
			"gian.cancelInputOptionalActions": []string{"decline", "cancel"},
		}
		if payload["requestedSchema"] != nil {
			ctxMap["requestedSchema"] = payload["requestedSchema"]
		}
		if srvName, _ := payload["serverName"].(string); srvName != "" {
			ctxMap["serverName"] = srvName
		}
		if msg, _ := payload["message"].(string); msg != "" {
			ctxMap["message"] = msg
		}
	default: // "question"
		title = "Grok has a question"
		presentation = proxysdk.InteractionPresentation{Kind: "question", Tone: "neutral"}
		inputs, actions, optByAct, ctxMap = parseAskUserQuestionInputs(payload)
	}

	intID := proxysdk.NewInteractionID("grok-ext", p.intSeq.Add(1))
	ch := make(chan map[string]any, 1)
	pi := &grokPendingInteraction{
		interactionID: intID,
		kind:          kind,
		optionByAct:   optByAct,
		elicitFields:  elicitFields,
		extReplyCh:    ch,
	}
	reqData, fitOK := eventorder.BoundInteractionRequest(proxysdk.InteractionRequestedData{
		InteractionID: intID,
		Title:         title,
		Presentation:  presentation,
		Inputs:        inputs,
		Actions:       actions,
		Context:       ctxMap,
	}, eventorder.MaxInteractionPayloadJSONBytes)
	if !fitOK {
		// R14-P1-3: Fail closed cleanly without advertising a partial interaction.
		p.mu.Unlock()
		p.finishTurn(s, turn, "", proxysdk.ErrRuntimeError("Interaction request exceeds protocol frame budget and cannot be represented without dropping decisions.", false))
		return grokCancelExtPayload(kind), nil
	}
	turn.interactions[intID] = pi
	s.state = "waiting_interaction"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	// R12-P1-4: Defer early x.ai/elicit and x.ai/ask_user_question publication until
	// TurnStarted/running completes so waiting_interaction can never be overwritten.
	if turn.publishingStart {
		turn.early = append(turn.early, grokEarly{
			scope: scope,
			intID: intID,
			data:  reqData,
		})
		p.mu.Unlock()
		return <-ch, nil
	}
	pubDone := make(chan struct{})
	pi.publishing = true
	pi.pubDone = pubDone
	turn.publishingResp++
	p.mu.Unlock()

	// P1-1: Publish InteractionRequested while pi.publishing=true, pi.published=false so
	// concurrent interrupts defer interaction.resolved until strictly AFTER this returns.
	p.notifier.InteractionRequested(scope, reqData)
	p.mu.Lock()
	pi.publishing = false
	pi.published = true
	close(pubDone)
	emitDeferredCancel := pi.resolved && !pi.resolvedEmit
	cancelOutcome := pi.cancelOutcome
	if emitDeferredCancel {
		pi.resolvedEmit = true
		if cancelOutcome == "" {
			cancelOutcome = "cancelled"
		}
	}
	emitWaiting := !emitDeferredCancel && s.activeTurn == turn && !turn.finished && !turn.cancelled && !s.blocked && !turn.deferredFinish &&
		s.state == "waiting_interaction" && hasPendingGrokInteractionLocked(turn)
	p.mu.Unlock()
	if emitDeferredCancel {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       cancelOutcome,
		})
		// R11-P1-3: Wait for actual publication before returning cancellation to ACP.
		p.orderedSink.WaitPublished(s.streamID)
	} else if emitWaiting {
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:     "waiting_interaction",
			UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	p.mu.Lock()
	turn.publishingResp--
	runDeferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredFinish && !turn.finished && s.activeTurn == turn
	defStop := turn.deferredStopReason
	defErr := turn.deferredErr
	p.mu.Unlock()
	if runDeferred {
		p.finishTurn(s, turn, defStop, defErr)
	}
	if emitDeferredCancel {
		return grokCancelExtPayload(kind), nil
	}

	return <-ch, nil
}

func backgroundTaskActive(status any) bool {
	if status == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(status))) {
	case "", "running", "pending", "queued", "starting":
		return true
	default:
		return false
	}
}

func (p *Proxy) observeBackgroundTasksLocked(s *grokSession, kind string, upd map[string]any) {
	if s == nil {
		return
	}
	switch kind {
	case "background_tasks":
		tasks, ok := upd["tasks"].([]any)
		if !ok {
			return
		}
		s.backgroundTasks = make(map[string]bool)
		for _, rt := range tasks {
			entry, _ := rt.(map[string]any)
			if entry == nil {
				continue
			}
			tid, _ := entry["task_id"].(string)
			if tid == "" {
				tid, _ = entry["taskId"].(string)
			}
			if tid != "" && backgroundTaskActive(entry["status"]) {
				s.backgroundTasks[tid] = true
			}
		}
	case "task_backgrounded":
		tid, _ := upd["task_id"].(string)
		if tid == "" {
			tid, _ = upd["taskId"].(string)
		}
		if tid != "" {
			if s.backgroundTasks == nil {
				s.backgroundTasks = make(map[string]bool)
			}
			s.backgroundTasks[tid] = true
		}
	case "task_completed":
		tid, _ := upd["task_id"].(string)
		if tid == "" {
			tid, _ = upd["taskId"].(string)
		}
		if tid == "" {
			if snap, ok := upd["task_snapshot"].(map[string]any); ok {
				tid, _ = snap["task_id"].(string)
				if tid == "" {
					tid, _ = snap["taskId"].(string)
				}
			}
		}
		if tid != "" && s.backgroundTasks != nil {
			delete(s.backgroundTasks, tid)
		}
	}
}

func (p *Proxy) clearIdleStopLocked(s *grokSession) {
	if s != nil && s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

func (p *Proxy) scheduleIdleStopLocked(s *grokSession) {
	p.clearIdleStopLocked(s)
	if s == nil || p.idleStopTimeout <= 0 || s.closing || s.blocked || s.client == nil || s.clientGen <= 0 {
		return
	}
	if (s.activeTurn != nil && !s.activeTurn.finished) || len(s.backgroundTasks) > 0 || s.reattaching != nil {
		return
	}
	cli := s.client
	gen := s.clientGen
	s.idleTimer = time.AfterFunc(p.idleStopTimeout, func() {
		p.onIdleTimeout(s, cli, gen)
	})
}

func (p *Proxy) onIdleTimeout(s *grokSession, cli *acp.Client, gen int64) {
	p.mu.Lock()
	if s.closing || s.blocked || s.client != cli || s.clientGen != gen ||
		(s.activeTurn != nil && !s.activeTurn.finished) || len(s.backgroundTasks) > 0 || s.reattaching != nil {
		p.mu.Unlock()
		return
	}
	s.idleTimer = nil
	s.client = nil
	s.clientGen = 0
	s.idleStopped = true
	s.recoverable = true
	s.backgroundTasks = nil
	p.mu.Unlock()

	if cli != nil {
		_ = cli.Stop()
	}
}

// ensureAttached returns the live client for s or transparently restarts and
// resumes a stopped recoverable child (idle-stopped or non-hostServices crashed/interrupted),
// while refusing permanently blocked sessions (MCP violations / unexpected death of hostServices sessions).
func (p *Proxy) ensureAttached(ctx context.Context, s *grokSession) (*acp.Client, int64, error) {
	for {
		p.mu.Lock()
		if s.closing {
			p.mu.Unlock()
			return nil, 0, proxysdk.ErrSessionStale("Session is closing.")
		}
		if s.blocked {
			reason := s.blockedReason
			if reason == "" {
				reason = "Grok session runtime attachment is stale; re-attach with a fresh verified session."
			}
			p.mu.Unlock()
			return nil, 0, proxysdk.ErrSessionStale(reason)
		}
		if s.client != nil && s.clientGen > 0 && s.client.ActiveGeneration() == s.clientGen {
			cli, gen := s.client, s.clientGen
			p.mu.Unlock()
			return cli, gen, nil
		}
		if !s.recoverable {
			_, _, err := p.activeClientLocked(s)
			p.mu.Unlock()
			return nil, 0, err
		}
		if waitCh := s.reattaching; waitCh != nil {
			p.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, 0, proxysdk.ErrCancelled("Cancelled while recovering Grok session.")
			}
		}
		doneCh := make(chan struct{})
		s.reattaching = doneCh
		p.clearIdleStopLocked(s)
		cwd := s.cwd
		sandbox := s.sandboxProfile
		admitted := s.admittedMCP
		hostOnly := s.toolProfile == proxysdk.HostOnly
		restrictUserMCP := s.isSidechat || hostOnly || (admitted != nil && len(admitted.Servers) > 0)
		nativeID := s.nativeSessionID
		wantModel := s.model
		wantEffort := s.effort
		wantPerm := s.permMode
		if hostOnly {
			wantPerm = "default"
		}
		prevState := s.state
		p.mu.Unlock()

		finishReattach := func() {
			p.mu.Lock()
			if s.reattaching == doneCh {
				s.reattaching = nil
			}
			close(doneCh)
			p.mu.Unlock()
		}

		var diskNames []string
		if restrictUserMCP {
			diskNames = ScanDiskConfiguredMCPServers(cwd, p.getenv)
		}
		cli := p.newACPClient(cwd, sandbox, admitted, diskNames, restrictUserMCP, hostOnly)
		if _, err := cli.EnsureStarted(ctx); err != nil {
			finishReattach()
			return nil, 0, mapGrokACPError(err, true)
		}
		if initResp := cli.Negotiated(); initResp != nil && initResp.Meta != nil {
			p.observeModelsFromInitMeta(initResp.Meta)
		}
		cliGen := cli.ActiveGeneration()
		mcpServers, turnedOff := p.buildSessionMCPServers(ctx, cli, cliGen, diskNames, admitted, restrictUserMCP)

		rawResp, err := cli.CallOnGeneration(ctx, cliGen, "session/resume", map[string]any{
			"sessionId":  nativeID,
			"cwd":        cwd,
			"mcpServers": mcpServers,
			"_meta":      map[string]any{"clientIdentifier": OriginClientID, "yoloMode": false, "autoMode": false},
		}, 20*time.Second)
		if err != nil {
			var rpcErr *acp.RPCError
			if errors.As(err, &rpcErr) && (rpcErr.Code == -32601 || strings.Contains(strings.ToLower(rpcErr.Message), "not supported")) {
				p.mu.Lock()
				s.suppressLoadUpdates = true
				s.client = cli
				s.clientGen = cliGen
				p.mu.Unlock()
				rawResp, err = cli.CallOnGeneration(ctx, cliGen, "session/load", map[string]any{
					"sessionId":  nativeID,
					"cwd":        cwd,
					"mcpServers": mcpServers,
					"_meta":      map[string]any{"clientIdentifier": OriginClientID, "yoloMode": false, "autoMode": false},
				}, 20*time.Second)
				p.mu.Lock()
				s.suppressLoadUpdates = false
				if err != nil && s.client == cli {
					s.client = nil
					s.clientGen = 0
				}
				p.mu.Unlock()
			}
		}
		if err != nil {
			_ = cli.Stop()
			finishReattach()
			return nil, 0, mapGrokACPError(err, true)
		}
		if admitted != nil && len(admitted.Names) > 0 {
			if err := p.verifySessionMCPBoundary(ctx, cli, cliGen, nativeID, admitted, turnedOff); err != nil {
				_ = cli.Stop()
				p.mu.Lock()
				s.blocked = true
				s.recoverable = false
				s.blockedReason = err.Error()
				msg := err.Error()
				s.lastError = &msg
				s.state = "stale"
				p.mu.Unlock()
				finishReattach()
				return nil, 0, err
			}
		}

		p.observeSessionResponse(s, rawResp)

		// Re-apply Host-selected model/effort/permission_mode if they differ after resume.
		if wantModel != "" {
			p.mu.Lock()
			curM := s.model
			p.mu.Unlock()
			if curM != wantModel {
				if setRaw, err := p.setConfigOption(ctx, cli, cliGen, s, "model", wantModel); err == nil {
					p.mu.Lock()
					s.model = wantModel
					adopted, _, _, _, _, _, _, _ := p.applyConfigOptionResponseLocked(s, setRaw)
					if !adopted {
						s.effort = ""
						s.nativeConfigOptions = nil
					}
					p.mu.Unlock()
				}
			}
		}
		if wantEffort != "" {
			p.mu.Lock()
			curE := s.effort
			effortOpt, hasModelOpt := grokEffortOptionLocked(s)
			p.mu.Unlock()
			effortAllowed := !hasModelOpt || effortOpt != nil
			effortID := "reasoning_effort"
			if effortOpt != nil {
				if effortOpt.ID != "" {
					effortID = effortOpt.ID
				}
				if choices := flattenGrokACPChoices(effortOpt.Options); len(choices) > 0 {
					effortAllowed = false
					for _, c := range choices {
						if c.Value == wantEffort {
							effortAllowed = true
							break
						}
					}
				}
			}
			if effortAllowed && curE != wantEffort {
				if setRaw, err := p.setConfigOption(ctx, cli, cliGen, s, effortID, wantEffort); err == nil {
					p.mu.Lock()
					s.effort = wantEffort
					p.applyConfigOptionResponseLocked(s, setRaw)
					p.mu.Unlock()
				}
			}
		}
		if wantPerm != "" && wantPerm != "default" {
			p.applyGrokPermissionMode(ctx, cli, cliGen, nativeID, "default", wantPerm)
		}

		now := time.Now().UTC().Format(time.RFC3339Nano)
		p.mu.Lock()
		if s.closing {
			p.mu.Unlock()
			_ = cli.Stop()
			finishReattach()
			return nil, 0, proxysdk.ErrSessionStale("Session is closing.")
		}
		s.client = cli
		s.clientGen = cliGen
		s.turnedOffMCP = turnedOff
		s.recoverable = false
		s.idleStopped = false
		s.blockedReason = ""
		s.lastError = nil
		s.state = "idle"
		s.updatedAt = now
		if s.reattaching == doneCh {
			s.reattaching = nil
		}
		close(doneCh)
		turnOpts, turnRev := p.projectTurnConfigLocked(s)
		sScope := proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}
		p.mu.Unlock()

		if prevState == "stale" {
			p.notifier.SessionUpdated(sScope, proxysdk.SessionUpdatedData{
				State:              "idle",
				TurnConfigOptions:  turnOpts,
				TurnConfigRevision: turnRev,
				UpdatedAt:          now,
			})
		}
		return cli, cliGen, nil
	}
}

func (p *Proxy) activeClientLocked(s *grokSession) (*acp.Client, int64, error) {
	if s.blocked || s.client == nil || s.clientGen <= 0 || s.client.ActiveGeneration() != s.clientGen {
		s.blocked = true
		if s.blockedReason == "" {
			s.blockedReason = "Grok session runtime attachment is stale; re-attach with a fresh verified session."
		}
		msg := s.blockedReason
		s.lastError = &msg
		s.state = "stale"
		s.client = nil
		s.clientGen = 0
		return nil, 0, proxysdk.ErrSessionStale(s.blockedReason)
	}
	return s.client, s.clientGen, nil
}

func (p *Proxy) retireClientSessions(owner *acp.Client, reason string, retryable bool) {
	p.retireClientSessionsWithMode(owner, reason, retryable, false)
}

func (p *Proxy) retireClientSessionsWithMode(owner *acp.Client, reason string, retryable bool, mcpViolation bool) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	p.mu.Lock()
	if p.auxClient == owner {
		p.auxClient = nil
	}
	var owned []*grokSession
	for _, s := range p.sessions {
		if s.client == owner {
			p.clearIdleStopLocked(s)
			s.backgroundTasks = nil
			// P0-1: MCP violations and unexpected death of hostServices-bound sessions stay
			// hard-blocked until fresh verified session.create; ordinary sessions auto-recover
			// via ensureAttached on next turn (GROK-P1-4).
			if mcpViolation || (s.admittedMCP != nil && len(s.admittedMCP.Names) > 0) {
				s.blocked = true
				s.recoverable = false
			} else {
				s.blocked = false
				s.recoverable = true
			}
			if s.blockedReason == "" {
				s.blockedReason = reason
			}
			msg := s.blockedReason
			s.lastError = &msg
			s.state = "stale"
			s.client = nil
			s.clientGen = 0
			s.updatedAt = now
			owned = append(owned, s)
		}
	}
	p.mu.Unlock()
	for _, s := range owned {
		p.mu.Lock()
		turn := s.activeTurn
		active := turn != nil && !turn.finished
		p.mu.Unlock()
		if active {
			p.finishTurn(s, turn, "", proxysdk.ErrRuntimeError(reason, retryable))
		} else {
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:     "stale",
				UpdatedAt: now,
			})
		}
	}
}

func (p *Proxy) onRuntimeStopped(owner *acp.Client, err error, _ string) {
	p.retireClientSessions(owner, "Grok runtime stopped while attached: "+err.Error(), true)
}

// finishTurn closes open content streams and running activities BEFORE turn.completed / turn.failed.
func (p *Proxy) finishTurn(s *grokSession, turn *grokActiveTurn, stopReason string, domErr *proxysdk.DomainError) {
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	if turn.publishingStart || turn.publishingResp > 0 {
		if !(turn.deferredFinish && turn.deferredErr != nil && domErr == nil) {
			turn.deferredFinish = true
			turn.deferredStopReason = stopReason
			turn.deferredErr = domErr
		}
		p.mu.Unlock()
		return
	}
	turn.finished = true
	if turn.interruptTimer != nil {
		turn.interruptTimer.Stop()
		turn.interruptTimer = nil
	}
	s.activeTurn = nil
	p.beginGrokTerminalPubLocked(s)
	nextState := "idle"
	if s.blocked || s.recoverable {
		nextState = "stale"
	}
	s.state = nextState
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if nextState == "idle" {
		p.scheduleIdleStopLocked(s)
	}
	if domErr == nil {
		s.finishedTurns = append(s.finishedTurns, grokCompletedTurn{
			TurnID:       turn.turnID,
			SourceTurnID: turn.sourceTurnID,
			PromptIndex:  turn.promptIndex,
		})
	} else {
		msg := domErr.Message
		s.lastError = &msg
	}
	openContent := turn.contentOpen
	openText := turn.contentText
	openAct := turn.activityOpen
	var toResolve []string
	var cancelPermChs []chan acp.PermissionResponse
	var cancelExtChs []chan map[string]any
	for _, pi := range turn.interactions {
		if !pi.resolved {
			pi.resolved = true
			if pi.permReplyCh != nil {
				cancelPermChs = append(cancelPermChs, pi.permReplyCh)
			}
			if pi.extReplyCh != nil {
				cancelExtChs = append(cancelExtChs, pi.extReplyCh)
			}
		}
		if pi.published && !pi.resolvedEmit {
			pi.resolvedEmit = true
			toResolve = append(toResolve, pi.interactionID)
		}
	}
	slices.Sort(toResolve)
	for cid, kind := range openContent {
		p.appendReplayLocked(s, proxysdk.NotifyContentCompleted, turn.sourceTurnID, proxysdk.ContentCompletedData{
			ContentID: cid, Kind: kind, Format: grokContentFormat(kind), Content: openText[cid],
		})
	}
	if domErr == nil {
		p.appendReplayLocked(s, proxysdk.NotifyTurnCompleted, turn.sourceTurnID, proxysdk.TurnCompletedData{StopReason: stopReason})
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()
	defer func() {
		p.orderedSink.WaitPublished(s.streamID)
		p.endGrokTerminalPub(s)
		if turn.done != nil {
			close(turn.done)
		}
	}()

	// P1-2, R9-P1-5 & R11-P1-3: Emit interaction.resolved strictly BEFORE releasing
	// pending reverse-RPC reply channels and BEFORE emitting terminal turn events,
	// waiting for actual destination delivery without holding p.mu.
	resOutcome := "cancelled"
	if domErr != nil {
		resOutcome = "runtime_ended"
	}
	for _, intID := range toResolve {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       resOutcome,
		})
	}
	if len(toResolve) > 0 {
		p.orderedSink.WaitPublished(s.streamID)
	}
	for _, ch := range cancelPermChs {
		select {
		case ch <- acp.PermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
		default:
		}
	}
	for _, ch := range cancelExtChs {
		select {
		case ch <- map[string]any{"cancelled": true}:
		default:
		}
	}

	for cid, kind := range openContent {
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: cid, Kind: kind, Format: grokContentFormat(kind), Content: openText[cid],
		})
	}
	actTerm := "cancelled"
	if domErr != nil {
		actTerm = "failed"
	}
	for aid, title := range openAct {
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID:   aid,
			Kind:         "tool",
			Title:        title,
			Status:       actTerm,
			Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{"name": title}},
		})
	}
	if domErr != nil {
		p.notifier.TurnFailed(scope, proxysdk.RuntimeErrorData{
			DomainCode: domErr.Code, Message: domErr.Message, Retryable: domErr.Retryable, Details: domErr.Details,
		})
	} else {
		p.notifier.TurnCompleted(scope, stopReason)
	}
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
		State:     nextState,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func (p *Proxy) requireOrdinaryStream(sessionID, streamID string) (*grokSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[sessionID]
	if !ok || s.isSidechat {
		return nil, proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	if s.streamID != streamID {
		return nil, proxysdk.ErrSessionStale("Stream is no longer active.")
	}
	return s, nil
}

func (p *Proxy) requireAnyStream(sessionID, streamID string) (*grokSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[sessionID]
	if !ok {
		return nil, proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	if s.streamID != streamID {
		return nil, proxysdk.ErrSessionStale("Stream is no longer active.")
	}
	return s, nil
}

func (p *Proxy) serializeSessionLocked(s *grokSession) proxysdk.Session {
	turnOpts, turnRev := p.projectTurnConfigLocked(s)
	return proxysdk.Session{
		ID:                 s.id,
		NativeSession:      &proxysdk.NativeSessionID{ID: s.nativeSessionID},
		StreamID:           s.streamID,
		State:              s.state,
		ToolProfile:        s.toolProfile,
		SessionConfig:      proxysdk.ConfigMap{"sandbox_profile": s.sandboxProfile},
		LastError:          s.lastError,
		TurnConfigOptions:  turnOpts,
		TurnConfigRevision: turnRev,
		CreatedAt:          s.createdAt,
		UpdatedAt:          s.updatedAt,
	}
}

func (p *Proxy) serializeSidechatLocked(s *grokSession) proxysdk.SideChatSnapshot {
	return proxysdk.SideChatSnapshot{
		ID:              s.id,
		ParentSessionID: s.parentSessionID,
		StreamID:        s.streamID,
		State:           s.state,
		ResumeRef:       proxysdk.ResumeRef{ID: s.resumeRef},
		Anchor:          s.anchor,
		SessionConfig:   proxysdk.ConfigMap{"sandbox_profile": s.sandboxProfile},
		LastError:       s.lastError,
		CreatedAt:       s.createdAt,
		UpdatedAt:       s.updatedAt,
	}
}

func extractDiffFromToolUpdate(upd map[string]any) string {
	rawContent, _ := upd["content"].([]any)
	var b strings.Builder
	for _, rc := range rawContent {
		m, _ := rc.(map[string]any)
		if m == nil || m["type"] != "diff" {
			continue
		}
		path, _ := m["path"].(string)
		oldText, _ := m["oldText"].(string)
		newText, _ := m["newText"].(string)
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
		if oldText != "" {
			for _, l := range strings.Split(oldText, "\n") {
				b.WriteString("-" + l + "\n")
			}
		}
		if newText != "" {
			for _, l := range strings.Split(newText, "\n") {
				b.WriteString("+" + l + "\n")
			}
		}
	}
	return b.String()
}

func mapGrokACPError(err error, isResume bool) *proxysdk.DomainError {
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
		if isResume && (rpcErr.Code == -32602 || strings.Contains(strings.ToLower(rpcErr.Message), "not found")) {
			return proxysdk.NewDomainError(proxysdk.DomainNativeSessionNotFound, rpcErr.Message, false, details)
		}
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeError, rpcErr.Message, true, details)
	}
	return proxysdk.ErrRuntimeError(err.Error(), true)
}

func stableGrokID(prefix string, v any, hexLen int) string {
	raw, _ := proxysdk.MarshalCompactJSON(v)
	sum := sha256.Sum256(raw)
	h := hex.EncodeToString(sum[:])
	if hexLen > 0 && hexLen < len(h) {
		h = h[:hexLen]
	}
	return prefix + "-" + h
}
