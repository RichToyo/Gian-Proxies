package kimi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const defaultKimiRebindIdleWait = 10 * time.Second

// ProxyOptions configures the Kimi Code gian.proxy handler.
type ProxyOptions struct {
	BinaryPath     string
	DataDir        string
	Env            []string
	Getenv         func(string) string
	Emit           proxysdk.NotificationSink
	RebindIdleWait time.Duration
}

type kimiPendingInteraction struct {
	interactionID        string // wire interactionId
	nativeID             string // exact native Kimi interaction_id
	kind                 string // "approval" | "question"
	actionIDs            map[string]bool
	responding           bool
	endedWhileResponding bool
	resolved             bool
}

type kimiCompletedTurn struct {
	turnID             string
	promptID           string
	nativeTurnNo       *int64
	boundaryPoisoned   bool
	ownedNativeTurnIDs []string
}

const (
	maxPreAdmitFrames       = 4096
	maxPreAdmitBytes        = 32 * 1024 * 1024
	maxJSSafeInteger  int64 = (1 << 53) - 1 // 9007199254740991 (Number.MAX_SAFE_INTEGER)
)

func isJSSafeNonNegativeInt(n int64) bool {
	return n >= 0 && n <= maxJSSafeInteger
}

func isKimiNativeCode(err error, code int) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == code {
		return true
	}
	var domErr *proxysdk.DomainError
	if errors.As(err, &domErr) && domErr.Details != nil {
		switch v := domErr.Details["nativeCode"].(type) {
		case int:
			return v == code
		case int64:
			return int(v) == code
		case float64:
			return int(v) == code
		}
	}
	return false
}

type kimiActiveTurn struct {
	usageReceipts       map[string]map[string]bool
	turnID              string
	promptID            string
	admitting           bool
	startedEmitted      bool
	admitted            bool
	draining            bool
	downAfterStart      bool
	abortReason         string
	preAdmitBuf         []map[string]any
	preAdmitBytes       int
	preAdmitOverflw     string
	resyncing           bool
	nativeTurnNo        *int64
	nativeTurnNumbers   map[string]int64
	turnNoPoisoned      bool
	boundNativeTurn     string
	ownedNativeTurns    map[string]bool
	ownedTurnOrder      []string
	runningNativeTurns  map[string]bool
	steerTurns          map[string]string // steerPromptID -> nativeTurnID ("" until opener seen)
	bufferedTurns       map[string][]map[string]any
	excludedTurns       map[string]bool
	ownedTools          map[string]bool
	ownedInteractions   map[string]bool
	unboundInteract     []map[string]any
	contentOpen         map[string]string
	contentText         map[string]string
	contentJSONLen      map[string]int
	contentSeg          map[string]int
	contentItemByCID    map[string]string // wire contentId -> native item_id
	contentDeltaEmitted map[string]bool   // contentIds that actually emitted content.delta on wire
	rejectedContent     map[string]bool   // contentIds invalidated by divergence / cross-kind mismatch
	nativeItemType      map[string]string
	itemKind            map[string]string
	itemText            map[string]string
	itemDone            map[string]bool
	contentDone         map[string]bool
	toolItems           map[string]map[string]any
	toolWireIDs         map[string]string // native tool item_id -> emitted wire activityId
	activityOpen        map[string]string // wire activityId -> title
	subagents           map[string]*kimiSubagentState
	subagentOpen        map[string]string // wire activityId -> title
	interactions        map[string]*kimiPendingInteraction
	wireByNativeInt     map[string]string // native interaction_id -> wire interactionId
	interruptPending    bool
	interrupted         bool
	anyFailure          bool
	failureErr          *proxysdk.DomainError
	anyLimit            bool
	hasNativeEnd        bool
	lastOutcome         string
	lastEndReason       string
	finished            bool
}

type kimiSubagentState struct {
	actID   string
	title   string
	status  string
	summary string
	output  string
}

type kimiSession struct {
	id                string
	nativeSessionID   string
	streamID          string
	cwd               string
	state             string
	createFingerprint string
	isSidechat        bool
	parentSessionID   string
	resumeRef         string
	anchor            proxysdk.SidechatAnchor
	createdAt         string
	updatedAt         string
	lastError         *string
	muted             bool

	activeTurn     *kimiActiveTurn
	completedTurns []kimiCompletedTurn
	lastCompleted  *kimiCompletedTurn
	terminalBusy   int
	terminalDone   chan struct{}
}

type forkLedgerEntry struct {
	fingerprint string
	result      proxysdk.SessionForkResult
}

// Proxy implements proxysdk.Handler for @gian/kimi-proxy (`kimi`).
type Proxy struct {
	opts        ProxyOptions
	getenv      func(string) string
	orderedSink *eventorder.OrderedStreamSink
	notifier    *proxysdk.Notifier
	seqs        *proxysdk.StreamSequencer
	sidechat    *proxysdk.OpaqueSidechatResumeStore
	scanner     *CustomizationScanner
	web         *WebRuntime
	acp         *ACPLane

	rebindIdleWait time.Duration

	mu              sync.Mutex
	initialized     bool
	protocolVersion string
	sessions        map[string]*kimiSession
	byNative        map[string]*kimiSession
	turnFingerpr    map[string]string
	respLedger      map[string]string // sessionID\x00responseID -> fingerprint
	forkLedger      map[string]forkLedgerEntry
	replaySnap      map[string]struct {
		streamID string
		events   []proxysdk.ReplayEvent
	}
}

// NewProxy creates a pure-Go dual-lane Kimi Code proxy handler.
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
	notifier := proxysdk.NewNotifier(orderedSink.Emit, seqs)
	rebindWait := opts.RebindIdleWait
	if rebindWait <= 0 {
		if raw := strings.TrimSpace(getenv("GIAN_KIMI_REBIND_IDLE_WAIT_MS")); raw != "" {
			if ms, perr := strconv.Atoi(raw); perr == nil && ms > 0 {
				rebindWait = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if rebindWait <= 0 {
		rebindWait = defaultKimiRebindIdleWait
	}
	p := &Proxy{
		opts:           opts,
		getenv:         getenv,
		orderedSink:    orderedSink,
		notifier:       notifier,
		seqs:           seqs,
		sidechat:       store,
		scanner:        NewCustomizationScanner(getenv, customscan.DefaultLimits()),
		rebindIdleWait: rebindWait,
		sessions:       make(map[string]*kimiSession),
		byNative:       make(map[string]*kimiSession),
		turnFingerpr:   make(map[string]string),
		respLedger:     make(map[string]string),
		forkLedger:     make(map[string]forkLedgerEntry),
		replaySnap: make(map[string]struct {
			streamID string
			events   []proxysdk.ReplayEvent
		}),
	}
	p.web = NewWebRuntime(opts.BinaryPath, opts.Env, getenv, p.onWebFrame, p.onWebDisconnected, p.onWebDown)
	p.acp = NewACPLane(opts.BinaryPath, PluginVersion, opts.Env, getenv, notifier, orderedSink)
	return p, nil
}

// Dispatch handles a gian.proxy JSON-RPC 2.0 request.
func (p *Proxy) Dispatch(ctx context.Context, req proxysdk.WireRequest, respond proxysdk.RespondFunc) error {
	res, err := p.handle(ctx, req)
	respond(res, err)
	return nil
}

// Close shuts down both `kimi web` and `kimi acp` subprocesses cleanly.
func (p *Proxy) Close() error {
	err1 := p.web.Stop()
	err2 := p.acp.Stop()
	if err1 != nil {
		return err1
	}
	return err2
}

func (p *Proxy) handle(ctx context.Context, req proxysdk.WireRequest) (any, error) {
	if req.Method == proxysdk.MethodInitialize {
		return p.handleInitialize(req.Params)
	}
	if req.Method == proxysdk.MethodShutdown {
		return proxysdk.OKResult{OK: true}, nil
	}
	p.mu.Lock()
	inited := p.initialized
	protoVer := p.protocolVersion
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
		return p.handleSessionRename(ctx, req.Params)
	case proxysdk.MethodSessionNativeList:
		return p.handleSessionNativeList(ctx, req.Params)
	case proxysdk.MethodSessionNativeDelete:
		return p.handleSessionNativeDelete(ctx, req.Params)
	case proxysdk.MethodSessionReplay:
		return p.handleSessionReplay(ctx, req.Params)
	case proxysdk.MethodTurnStart:
		return p.handleTurnStart(ctx, req.Params)
	case proxysdk.MethodTurnSteer:
		return p.handleTurnSteer(ctx, req.Params)
	case proxysdk.MethodTurnInterrupt:
		return p.handleTurnInterrupt(ctx, req.Params)
	case proxysdk.MethodInteractionRespond:
		return p.handleInteractionRespond(ctx, req.Params)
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
		return p.scanner.List(ctx, params), nil
	case proxysdk.MethodCustomizationDetail:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("customization.detail requires gian.proxy/2.3.")
		}
		var params proxysdk.CustomizationDetailParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Kind == "" || params.ID == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid customization.detail params."}
		}
		return p.scanner.Detail(ctx, params)
	case proxysdk.MethodAccountQuotaRead:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("account.quota.read requires gian.proxy/2.3.")
		}
		var params proxysdk.QuotaReadParams
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params.IdentityNonce) != 64 {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid quota parameters."}
		}
		return ReadOfficialQuota(ctx, p.web, p.getenv, params), nil
	default:
		return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeMethodNotFound, Message: fmt.Sprintf("Unknown method %q.", req.Method)}
	}
}

func (p *Proxy) handleInitialize(raw json.RawMessage) (proxysdk.InitializeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.initialized {
		return proxysdk.InitializeResult{}, proxysdk.ErrAlreadyInitialized("initialize can only be called once.")
	}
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

	p.initialized = true
	p.protocolVersion = ver

	caps := map[string]int{
		proxysdk.CapInputLocalFile:           1,
		proxysdk.CapInputLocalImage:          1,
		proxysdk.CapInputSkill:               1,
		proxysdk.CapCatalogResolve:           1,
		proxysdk.CapSessionNativeList:        1,
		proxysdk.CapSessionNativeDelete:      1,
		proxysdk.CapSessionReplay:            1,
		proxysdk.CapSessionRename:            1,
		proxysdk.CapSidechat:                 1,
		proxysdk.CapSessionFork:              1,
		proxysdk.CapSessionForkAtTurn:        1,
		proxysdk.CapTurnSteer:                1,
		proxysdk.CapInteraction:              1,
		proxysdk.CapEventReasoning:           1,
		proxysdk.CapEventPlan:                1,
		proxysdk.CapEventDiff:                1,
		proxysdk.CapEventUsage:               1,
		proxysdk.CapIntegrationMCPStreamable: 1,
	}
	if ver == proxysdk.ProtocolV22 || ver == proxysdk.ProtocolV23 {
		caps[proxysdk.CapRuntimeDiscover] = 1
		caps[proxysdk.CapRuntimeProbe] = 1
	}
	if ver == proxysdk.ProtocolV23 {
		caps[proxysdk.CapCustomizationList] = 1
		caps[proxysdk.CapAccountQuotaRead] = 1
	}

	return proxysdk.InitializeResult{
		Protocol:     proxysdk.ProtocolNegotiated{Name: proxysdk.ProtocolName, Version: ver},
		Plugin:       proxysdk.PluginIdentity{ID: PluginID, Name: PluginName, Version: PluginVersion},
		Process:      proxysdk.ProcessDescriptor{Scope: proxysdk.ProcessScopeShared},
		Capabilities: proxysdk.WithToolProfile(caps, proxysdk.BestEffort),
	}, nil
}

type kimiModelItem struct {
	Model          string   `json:"model"`
	DisplayName    string   `json:"display_name"`
	Capabilities   []string `json:"capabilities"`
	SupportEfforts []string `json:"support_efforts"`
	DefaultEffort  string   `json:"default_effort"`
}

func (p *Proxy) buildCatalog(ctx context.Context, turnDraft proxysdk.ConfigMap) (proxysdk.CatalogResult, error) {
	rawModels, err := p.web.Request(ctx, http.MethodGet, "/api/v1/models", nil, nil, 15*time.Second)
	if err != nil {
		return proxysdk.CatalogResult{}, err
	}
	var mResp struct {
		Items []kimiModelItem `json:"items"`
	}
	_ = json.Unmarshal(rawModels, &mResp)

	defaultModel := ""
	if rawCfg, cerr := p.web.Request(ctx, http.MethodGet, "/api/v1/config", nil, nil, 10*time.Second); cerr == nil {
		var cResp struct {
			DefaultModel string `json:"default_model"`
		}
		if json.Unmarshal(rawCfg, &cResp) == nil {
			defaultModel = cResp.DefaultModel
		}
	}

	options := make([]proxysdk.ConfigOption, 0, 3)
	special := &proxysdk.SpecialCatalogs{ApprovalMode: "approval_mode"}

	if len(mResp.Items) > 0 {
		selectedID := mResp.Items[0].Model
		if defaultModel != "" {
			for _, m := range mResp.Items {
				if m.Model == defaultModel {
					selectedID = defaultModel
					break
				}
			}
		}
		if reqM, ok := turnDraft["model"].(string); ok && reqM != "" {
			for _, m := range mResp.Items {
				if m.Model == reqM {
					selectedID = reqM
					break
				}
			}
		}
		choices := make([]proxysdk.ConfigChoice, 0, len(mResp.Items))
		var selected *kimiModelItem
		for i := range mResp.Items {
			m := &mResp.Items[i]
			dn := m.DisplayName
			if dn == "" {
				dn = m.Model
			}
			choices = append(choices, proxysdk.ConfigChoice{Value: m.Model, DisplayName: dn})
			if m.Model == selectedID {
				selected = m
			}
		}
		options = append(options, proxysdk.ConfigOption{
			ID:           "model",
			DisplayName:  "Model",
			Description:  "Kimi model for the next turn.",
			Binding:      "turn",
			Control:      "select",
			Required:     true,
			DefaultValue: selectedID,
			Choices:      choices,
		})
		special.Model = "model"

		if selected != nil {
			alwaysThinking := slices.Contains(selected.Capabilities, "always_thinking")
			canThink := alwaysThinking || slices.Contains(selected.Capabilities, "thinking")
			var efforts []string
			for _, e := range selected.SupportEfforts {
				if e == "" || (alwaysThinking && e == "off") {
					continue
				}
				efforts = append(efforts, e)
			}
			if len(efforts) > 0 {
				defEff := efforts[len(efforts)/2]
				if selected.DefaultEffort != "" && slices.Contains(efforts, selected.DefaultEffort) {
					defEff = selected.DefaultEffort
				}
				ec := make([]proxysdk.ConfigChoice, 0, len(efforts))
				for _, e := range efforts {
					ec = append(ec, proxysdk.ConfigChoice{Value: e, DisplayName: e})
				}
				options = append(options, proxysdk.ConfigOption{
					ID:           "thinking",
					DisplayName:  "Thinking",
					Description:  "Reasoning effort for the selected model.",
					Binding:      "turn",
					Control:      "select",
					Required:     true,
					DefaultValue: defEff,
					Choices:      ec,
				})
				special.Thinking = "thinking"
			} else if canThink {
				thChoices := []proxysdk.ConfigChoice{{Value: "on", DisplayName: "On"}}
				if !alwaysThinking {
					thChoices = append(thChoices, proxysdk.ConfigChoice{Value: "off", DisplayName: "Off"})
				}
				options = append(options, proxysdk.ConfigOption{
					ID:           "thinking",
					DisplayName:  "Thinking",
					Description:  "Enable thinking for the selected model.",
					Binding:      "turn",
					Control:      "select",
					Required:     true,
					DefaultValue: "on",
					Choices:      thChoices,
				})
				special.Thinking = "thinking"
			}
		}
	}

	options = append(options, proxysdk.ConfigOption{
		ID:           "approval_mode",
		DisplayName:  "Approval mode",
		Description:  "How Kimi asks for permission before acting.",
		Binding:      "turn",
		Control:      "select",
		Required:     true,
		DefaultValue: "manual",
		Choices: []proxysdk.ConfigChoice{
			{Value: "manual", DisplayName: "Manual"},
			{Value: "yolo", DisplayName: "Yolo"},
			{Value: "auto", DisplayName: "Auto"},
			{Value: "plan", DisplayName: "Plan"},
		},
	})

	res := proxysdk.CatalogResult{
		Input: []proxysdk.InputDescriptor{
			{Type: "text"},
			{Type: "localFile"},
			{Type: "localImage"},
			{Type: "skill"},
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
	res.CatalogRevision = stableKimiID("catalog", res.ConfigOptions, 20)
	return res, nil
}

func (p *Proxy) handleCatalogList(ctx context.Context) (proxysdk.CatalogResult, error) {
	return p.buildCatalog(ctx, nil)
}

func (p *Proxy) handleCatalogResolve(ctx context.Context, raw json.RawMessage) (proxysdk.CatalogResolveResult, error) {
	var params proxysdk.CatalogResolveParams
	if err := json.Unmarshal(raw, &params); err != nil || params.CatalogRevision == "" {
		return proxysdk.CatalogResolveResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "catalogRevision is required."}
	}
	if len(params.SessionConfig) > 0 {
		return proxysdk.CatalogResolveResult{}, proxysdk.ErrConfigBindingInvalid("Kimi has no session-bound config options.")
	}
	cat, err := p.buildCatalog(ctx, params.TurnConfig)
	if err != nil {
		return proxysdk.CatalogResolveResult{}, err
	}
	resolvedTurn := proxysdk.ConfigMap{}
	for _, opt := range cat.ConfigOptions {
		if _, explicit := params.TurnConfig[opt.ID]; !explicit && opt.DefaultValue != nil {
			resolvedTurn[opt.ID] = opt.DefaultValue
		}
	}
	return proxysdk.CatalogResolveResult{
		CatalogResult: cat,
		ResolvedDefaults: proxysdk.ResolvedDefaults{
			SessionConfig: proxysdk.ConfigMap{},
			TurnConfig:    resolvedTurn,
		},
	}, nil
}

func isKimiTranslationRequested(cfg proxysdk.ConfigMap, rawExt json.RawMessage) (bool, bool) {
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

func (p *Proxy) handleSessionCreate(ctx context.Context, req proxysdk.WireRequest) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionCreateParams
	if err := proxysdk.DecodeSessionCreate(req.Params, &params); err != nil {
		return proxysdk.SessionResult{}, err
	}
	if params.SessionID == "" || params.Workspace.CWD == "" || len(params.Workspace.Roots) == 0 {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, workspace.cwd, and workspace.roots are required."}
	}
	if requested, invalidType := isKimiTranslationRequested(params.Config, req.Extensions); requested {
		if invalidType {
			return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("gian.translation must be a boolean.")
		}
		return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("Isolated gian.translation sessions are not supported by kimi-proxy.")
	}

	admitted, err := AdmitHostServices(params.HostServices)
	if err != nil {
		return proxysdk.SessionResult{}, err
	}

	// Build session identity fingerprint WITHOUT volatile hostServices auth
	// headers (so Bearer token rotation on re-attach succeeds cleanly instead
	// of returning CONFLICT) and WITHOUT nativeSession (which is checked
	// explicitly against existing.nativeSessionID).
	hostSvcIdentity := make([]map[string]any, 0, len(params.HostServices))
	for _, svc := range params.HostServices {
		hostSvcIdentity = append(hostSvcIdentity, map[string]any{
			"id":       svc.ID,
			"protocol": svc.Protocol,
			"transport": map[string]any{
				"type": svc.Transport.Type,
				"url":  svc.Transport.URL,
			},
		})
	}
	createFPBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"cwd":          params.Workspace.CWD,
		"roots":        params.Workspace.Roots,
		"config":       params.Config,
		"hostServices": hostSvcIdentity,
	})
	createFP := string(createFPBytes)

	if params.ToolProfile == proxysdk.HostOnly {
		createFP = "host_only:" + createFP
	}
	if len(admitted) > 0 || params.ToolProfile == proxysdk.HostOnly {
		p.mu.Lock()
		_, onWeb := p.sessions[params.SessionID]
		p.mu.Unlock()
		if onWeb {
			return proxysdk.SessionResult{}, proxysdk.ErrConflict("Session is attached without Gian tools; close it first.")
		}
		if params.NativeSession != nil && params.NativeSession.History == "replay" {
			return proxysdk.SessionResult{}, proxysdk.ErrCapabilityNotSupported("History replay: " + ACPLaneUnavailable)
		}
		nativeID := ""
		if params.NativeSession != nil {
			nativeID = params.NativeSession.ID
		}
		snap, aerr := p.acp.CreateSession(ctx, params.SessionID, params.Workspace.CWD, nativeID, admitted, createFP, params.ToolProfile)
		if aerr != nil {
			return proxysdk.SessionResult{}, aerr
		}
		return proxysdk.SessionResult{Session: snap}, nil
	}

	if p.acp.Has(params.SessionID) {
		return proxysdk.SessionResult{}, proxysdk.ErrConflict("Session is attached with Gian tools; close it first.")
	}

	// Host re-attach / rebind path on Web lane: abandon any stuck active turn,
	// mute stale stream events, wait for native idle, refresh streamId, and
	// re-subscribe cleanly instead of returning a stuck incumbent session.
	p.mu.Lock()
	existing, exists := p.sessions[params.SessionID]
	if exists {
		if existing.isSidechat {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session not found.")
		}
		if existing.createFingerprint != createFP {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrConflict("Session reused with different parameters.")
		}
		if params.NativeSession != nil && params.NativeSession.ID != "" && params.NativeSession.ID != existing.nativeSessionID {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrConflict("Session id names a different native session.")
		}
		existing.muted = true
	}
	p.mu.Unlock()

	if exists {
		defer func() {
			p.mu.Lock()
			existing.muted = false
			p.mu.Unlock()
		}()
		if err := p.web.EnsureStarted(ctx); err != nil {
			return proxysdk.SessionResult{}, err
		}
		p.abandonWebActiveTurn(ctx, existing)
		info, err := p.waitForNativeIdle(ctx, existing.nativeSessionID)
		if err != nil {
			return proxysdk.SessionResult{}, err
		}
		if kimiNativeBusy(info.Activity, info.PendingInteraction) {
			return proxysdk.SessionResult{}, proxysdk.ErrSessionBusy(
				"Kimi is still running other work in this session (another Kimi client or a background task); try again when it finishes.",
				true,
			)
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		p.mu.Lock()
		existing.streamID = proxysdk.NewUUID()
		existing.state = "idle"
		existing.lastError = nil
		existing.updatedAt = now
		existing.muted = false
		nativeID := existing.nativeSessionID
		p.mu.Unlock()

		if err := p.web.Subscribe(ctx, nativeID); err != nil {
			p.mu.Lock()
			existing.state = "stale"
			existing.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			scope := proxysdk.SessionScope{SessionID: existing.id, StreamID: existing.streamID}
			avail := p.webAvailableActionsLocked(existing)
			updatedAt := existing.updatedAt
			p.mu.Unlock()
			p.notifier.SessionUpdated(scope, proxysdk.SessionUpdatedData{
				State:            "stale",
				AvailableActions: avail,
				UpdatedAt:        updatedAt,
			})
			return proxysdk.SessionResult{}, err
		}
		p.mu.Lock()
		snap := p.serializeSessionLocked(existing)
		p.mu.Unlock()
		return proxysdk.SessionResult{Session: snap}, nil
	}

	if err := p.web.EnsureStarted(ctx); err != nil {
		return proxysdk.SessionResult{}, err
	}

	nativeID := ""
	if params.NativeSession != nil {
		if params.NativeSession.ID == "" {
			return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "nativeSession.id is required."}
		}
		nativeID = params.NativeSession.ID
	}

	var info struct {
		ID                 string `json:"id"`
		CWD                string `json:"cwd"`
		Activity           string `json:"activity"`
		PendingInteraction string `json:"pending_interaction"`
	}
	if nativeID != "" {
		rawInfo, err := p.web.Request(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(nativeID), nil, nil, 15*time.Second)
		if err != nil {
			return proxysdk.SessionResult{}, err
		}
		_ = json.Unmarshal(rawInfo, &info)
		if (info.Activity != "" && info.Activity != "idle") || info.PendingInteraction == "approval" || info.PendingInteraction == "question" {
			return proxysdk.SessionResult{}, proxysdk.ErrSessionBusy("The native session is busy; refusing to attach.", true)
		}
	} else {
		rawInfo, err := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions", nil, map[string]any{"cwd": params.Workspace.CWD}, 15*time.Second)
		if err != nil {
			return proxysdk.SessionResult{}, err
		}
		_ = json.Unmarshal(rawInfo, &info)
		if info.ID == "" {
			return proxysdk.SessionResult{}, proxysdk.ErrRuntimeError("Kimi server created session without id.", true)
		}
	}
	cwd := info.CWD
	if cwd == "" {
		cwd = params.Workspace.CWD
	}

	p.mu.Lock()
	if owner, exists := p.byNative[info.ID]; exists && owner.id != params.SessionID {
		p.mu.Unlock()
		return proxysdk.SessionResult{}, proxysdk.ErrConflict(fmt.Sprintf("Kimi session %s is already attached to session %s.", info.ID, owner.id))
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sess := &kimiSession{
		id:                params.SessionID,
		nativeSessionID:   info.ID,
		streamID:          "stream-" + proxysdk.NewUUID(),
		cwd:               cwd,
		state:             "idle",
		createFingerprint: createFP,
		createdAt:         now,
		updatedAt:         now,
	}
	p.sessions[sess.id] = sess
	p.byNative[sess.nativeSessionID] = sess
	p.mu.Unlock()

	if err := p.web.Subscribe(ctx, sess.nativeSessionID); err != nil {
		p.mu.Lock()
		delete(p.sessions, sess.id)
		delete(p.byNative, sess.nativeSessionID)
		p.mu.Unlock()
		return proxysdk.SessionResult{}, err
	}

	p.mu.Lock()
	snap := p.serializeSessionLocked(sess)
	p.mu.Unlock()
	return proxysdk.SessionResult{Session: snap}, nil
}

func (p *Proxy) handleSessionGet(raw json.RawMessage) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionGetParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId is required."}
	}
	if p.acp.Has(params.SessionID) {
		snap, err := p.acp.Describe(params.SessionID)
		return proxysdk.SessionResult{Session: snap}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[params.SessionID]
	if !ok || s.isSidechat {
		return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session is not attached.")
	}
	return proxysdk.SessionResult{Session: p.serializeSessionLocked(s)}, nil
}

func (p *Proxy) beginWebTerminalPubLocked(s *kimiSession) {
	s.terminalBusy++
	if s.terminalDone == nil {
		s.terminalDone = make(chan struct{})
	}
}

func (p *Proxy) endWebTerminalPub(s *kimiSession) {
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
	if p.acp.Has(params.SessionID) {
		closedStreamID, err := p.acp.CloseSession(ctx, params.SessionID, params.StreamID)
		// P2-1: Always drain and release orderedSink and StreamSequencer bookkeeping after ACP session
		// close has fenced terminal publication and removed the session.
		if closedStreamID != "" {
			p.orderedSink.WaitDrained(closedStreamID)
			p.orderedSink.Delete(closedStreamID)
			p.seqs.Delete(closedStreamID)
		}
		if err != nil {
			return proxysdk.OKResult{}, err
		}
		return proxysdk.OKResult{OK: true}, nil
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
		// P1-4: Fence session.close through any active terminal turn publication before
		// deleting stream sequencer / orderedSink state.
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
		nativeID := s.nativeSessionID
		streamID := s.streamID
		delete(p.sessions, s.id)
		if p.byNative[nativeID] == s {
			delete(p.byNative, nativeID)
		}
		delete(p.replaySnap, s.id)
		p.mu.Unlock()

		p.web.Unsubscribe(nativeID)
		p.orderedSink.WaitDrained(streamID)
		p.orderedSink.Delete(streamID)
		p.seqs.Delete(streamID)
		return proxysdk.OKResult{OK: true}, nil
	}
}

func (p *Proxy) handleSessionRename(ctx context.Context, raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionRenameParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || strings.TrimSpace(params.Name) == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and name are required."}
	}
	if p.acp.Has(params.SessionID) {
		return proxysdk.OKResult{}, proxysdk.ErrCapabilityNotSupported("Rename: " + ACPLaneUnavailable)
	}
	s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	_, err = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(s.nativeSessionID)+"/profile", nil, map[string]any{"title": params.Name}, 15*time.Second)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	return proxysdk.OKResult{OK: true}, nil
}

func (p *Proxy) handleSessionNativeList(ctx context.Context, raw json.RawMessage) (proxysdk.SessionNativeListResult, error) {
	var params proxysdk.SessionNativeListParams
	_ = json.Unmarshal(raw, &params)
	limit := params.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	query := map[string]string{
		"page_size": strconv.Itoa(limit),
		"busy":      "false",
		"archived":  "false",
	}
	if params.Cursor != nil && *params.Cursor != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(*params.Cursor)
		if err != nil {
			return proxysdk.SessionNativeListResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid cursor."}
		}
		var c struct {
			Before string `json:"before"`
		}
		if json.Unmarshal(decoded, &c) != nil || c.Before == "" {
			return proxysdk.SessionNativeListResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid cursor."}
		}
		query["before_id"] = c.Before
	}
	rawPage, err := p.web.Request(ctx, http.MethodGet, "/api/v1/sessions", query, nil, 15*time.Second)
	if err != nil {
		return proxysdk.SessionNativeListResult{}, err
	}
	var page struct {
		Items []struct {
			ID        string         `json:"id"`
			Title     string         `json:"title"`
			CWD       string         `json:"cwd"`
			UpdatedAt string         `json:"updated_at"`
			Metadata  map[string]any `json:"metadata"`
		} `json:"items"`
		HasMore bool `json:"has_more"`
	}
	_ = json.Unmarshal(rawPage, &page)

	p.mu.Lock()
	out := make([]proxysdk.NativeSessionSummary, 0, len(page.Items))
	for _, item := range page.Items {
		if _, attached := p.byNative[item.ID]; attached {
			continue
		}
		if item.Metadata != nil && item.Metadata["child_session_kind"] == "child" {
			continue
		}
		if params.CWD != "" && item.CWD != params.CWD {
			continue
		}
		out = append(out, proxysdk.NativeSessionSummary{
			ID:          item.ID,
			DisplayName: item.Title,
			CWD:         item.CWD,
			UpdatedAt:   item.UpdatedAt,
		})
	}
	p.mu.Unlock()

	var nextCursor *string
	if page.HasMore && len(page.Items) > 0 {
		b, _ := proxysdk.MarshalCompactJSON(map[string]string{"before": page.Items[len(page.Items)-1].ID})
		c := base64.RawURLEncoding.EncodeToString(b)
		nextCursor = &c
	}
	return proxysdk.SessionNativeListResult{Sessions: out, NextCursor: nextCursor}, nil
}

func (p *Proxy) handleSessionNativeDelete(ctx context.Context, raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionNativeDeleteParams
	if err := json.Unmarshal(raw, &params); err != nil || params.NativeSessionID == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "nativeSessionId is required."}
	}
	p.mu.Lock()
	_, attached := p.byNative[params.NativeSessionID]
	p.mu.Unlock()
	if attached {
		return proxysdk.OKResult{}, proxysdk.ErrSessionBusy("Native session is attached; close it before deleting.", false)
	}
	_, err := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(params.NativeSessionID)+":delete", nil, map[string]any{}, 15*time.Second)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	return proxysdk.OKResult{OK: true}, nil
}

func (p *Proxy) handleSessionReplay(ctx context.Context, raw json.RawMessage) (proxysdk.SessionReplayResult, error) {
	var params proxysdk.SessionReplayParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId and streamId are required."}
	}
	if p.acp.Has(params.SessionID) {
		return proxysdk.SessionReplayResult{}, proxysdk.ErrCapabilityNotSupported("History replay: " + ACPLaneUnavailable)
	}
	s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.SessionReplayResult{}, err
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 200
	}

	var streamID string
	var events []proxysdk.ReplayEvent
	if params.Cursor == nil {
		allTurns, err := p.fetchAllConversationHistory(ctx, s.nativeSessionID)
		if err != nil {
			return proxysdk.SessionReplayResult{}, err
		}
		streamID, events = parseKimiNativeHistoryTurns(s.id, s.nativeSessionID, allTurns)
		p.mu.Lock()
		p.replaySnap[s.id] = struct {
			streamID string
			events   []proxysdk.ReplayEvent
		}{streamID: streamID, events: events}
		p.mu.Unlock()
	} else {
		p.mu.Lock()
		snap, ok := p.replaySnap[s.id]
		p.mu.Unlock()
		if !ok {
			return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Replay cursor has no active snapshot."}
		}
		streamID = snap.streamID
		events = snap.events
	}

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
	return proxysdk.SessionReplayResult{
		ReplayStreamID: streamID,
		Events:         events[offset:end],
		NextCursor:     next,
	}, nil
}

func (p *Proxy) handleTurnStart(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnStartParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	var rawInputWrap struct {
		Input []kimiInputItem `json:"input"`
	}
	_ = json.Unmarshal(raw, &rawInputWrap)

	// Idempotency & CONFLICT fingerprint check across both lanes.
	turnKey := params.SessionID + "\x00" + params.StreamID + "\x00" + params.TurnID
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{"input": rawInputWrap.Input, "config": params.Config})
	fp := string(fpBytes)

	p.mu.Lock()
	if prevFP, exists := p.turnFingerpr[turnKey]; exists {
		p.mu.Unlock()
		if prevFP != fp {
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict(fmt.Sprintf("Turn %s was reused with different input.", params.TurnID))
		}
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}
	p.turnFingerpr[turnKey] = fp
	p.mu.Unlock()

	if p.acp.Has(params.SessionID) {
		if err := p.acp.StartTurn(ctx, params); err != nil {
			p.mu.Lock()
			delete(p.turnFingerpr, turnKey)
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, err
		}
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}

	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		p.mu.Lock()
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, err
	}
	contentParts, skills, err := buildKimiWebPromptParts(rawInputWrap.Input)
	if err != nil {
		p.mu.Lock()
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, err
	}

	p.mu.Lock()
	if s.activeTurn != nil && !s.activeTurn.finished {
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("A turn is already active.", true)
	}
	promptID := stableKimiID("gian", []any{s.nativeSessionID, params.TurnID, rawInputWrap.Input}, 32)
	inputMeta, metaErr := buildKimiConversationInputMetadata(promptID, rawInputWrap.Input)
	if metaErr != nil {
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, metaErr
	}
	turn := &kimiActiveTurn{
		turnID:              params.TurnID,
		promptID:            promptID,
		admitted:            false,
		ownedNativeTurns:    make(map[string]bool),
		runningNativeTurns:  make(map[string]bool),
		steerTurns:          make(map[string]string),
		bufferedTurns:       make(map[string][]map[string]any),
		excludedTurns:       make(map[string]bool),
		ownedTools:          make(map[string]bool),
		ownedInteractions:   make(map[string]bool),
		contentOpen:         make(map[string]string),
		contentText:         make(map[string]string),
		contentJSONLen:      make(map[string]int),
		contentSeg:          make(map[string]int),
		itemKind:            make(map[string]string),
		itemText:            make(map[string]string),
		itemDone:            make(map[string]bool),
		contentDone:         make(map[string]bool),
		contentDeltaEmitted: make(map[string]bool),
		rejectedContent:     make(map[string]bool),
		nativeItemType:      make(map[string]string),
		toolItems:           make(map[string]map[string]any),
		toolWireIDs:         make(map[string]string),
		activityOpen:        make(map[string]string),
		interactions:        make(map[string]*kimiPendingInteraction),
		wireByNativeInt:     make(map[string]string),
	}
	s.activeTurn = turn
	s.state = "running"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	nativeID := s.nativeSessionID
	p.mu.Unlock()

	body := map[string]any{
		"content":   contentParts,
		"prompt_id": promptID,
		"metadata":  inputMeta,
	}
	if len(skills) > 0 {
		body["skills"] = skills
	}
	if m, ok := params.Config["model"].(string); ok && m != "" {
		body["model"] = m
	}
	if th, ok := params.Config["thinking"].(string); ok && th != "" {
		body["thinking"] = th
	}
	if am, ok := params.Config["approval_mode"].(string); ok && am != "" {
		body["permission_mode"] = am
	}

	promptURL := "/api/v1/sessions/" + url.PathEscape(nativeID) + "/prompts"
	rawResp, err := p.web.Request(ctx, http.MethodPost, promptURL, nil, body, 30*time.Second)
	if err != nil && isKimiNativeCode(err, 40931) {
		// 40931 SESSION_BUSY: another Kimi server holds this session's lock.
		// Reclaim any orphaned server or dead lock file for this session and retry once.
		if reclaimed := p.web.ReclaimSessionLock(nativeID); len(reclaimed) > 0 {
			rawResp, err = p.web.Request(ctx, http.MethodPost, promptURL, nil, body, 30*time.Second)
		}
	}
	if err != nil {
		p.mu.Lock()
		if s.activeTurn == turn {
			s.activeTurn = nil
			s.state = "idle"
		}
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, err
	}
	var resp struct {
		PromptID string `json:"prompt_id"`
		Status   string `json:"status"`
		Error    any    `json:"error"`
	}
	_ = json.Unmarshal(rawResp, &resp)
	// KIMI-P1-3 / P1-B: Require exact prompt_id and valid native status ("running", "queued", "blocked", or "failed").
	validStatus := resp.Status == "running" || resp.Status == "queued" || resp.Status == "blocked" || resp.Status == "failed"
	if resp.PromptID != promptID || !validStatus {
		_, _ = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(promptID)+":abort", nil, map[string]any{}, 5*time.Second)
		p.mu.Lock()
		if s.activeTurn == turn {
			s.activeTurn = nil
			s.state = "idle"
		}
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		if resp.PromptID != promptID {
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeError("Kimi returned a missing or mismatched prompt_id.", false)
		}
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeError("Kimi rejected the submitted prompt.", true)
	}
	if resp.Status == "failed" {
		p.mu.Lock()
		if s.activeTurn == turn {
			s.activeTurn = nil
			s.state = "idle"
		}
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		if resp.Error != nil {
			return proxysdk.AcceptedTurnResult{}, kimiConversationTurnError(resp.Error, "")
		}
		return proxysdk.AcceptedTurnResult{}, p.lookupPromptFailure(ctx, nativeID, promptID)
	}

	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: promptID}

	// P1-4: Fence admission commit against runtime-down before TurnStarted is emitted.
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished || turn.abortReason != "" {
		reason := turn.abortReason
		if reason == "" {
			reason = "The Kimi server exited before turn admission committed."
		}
		if s.activeTurn == turn {
			s.activeTurn = nil
			s.state = "idle"
		}
		delete(p.turnFingerpr, turnKey)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeError(reason, true)
	}
	turn.admitting = true
	turn.draining = true
	avail := p.webAvailableActionsLocked(s)
	p.mu.Unlock()

	p.notifier.TurnStarted(scope)
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
		State:            "running",
		AvailableActions: avail,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	})

	p.mu.Lock()
	turn.admitting = false
	turn.startedEmitted = true
	downAfter := turn.downAfterStart
	p.mu.Unlock()
	if downAfter {
		p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("The Kimi server exited while the turn was running.", true))
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}

	// P1-B & P1-5: Serialize buffered + live WS delivery atomically and fail closed on buffer overflow.
	for {
		p.mu.Lock()
		if turn.finished || s.activeTurn != turn {
			turn.draining = false
			p.mu.Unlock()
			break
		}
		if turn.preAdmitOverflw != "" {
			overflowMsg := turn.preAdmitOverflw
			turn.draining = false
			turn.preAdmitBuf = nil
			turn.preAdmitBytes = 0
			p.mu.Unlock()
			p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError(overflowMsg, true))
			break
		}
		if len(turn.preAdmitBuf) == 0 {
			turn.admitted = true
			turn.draining = false
			p.mu.Unlock()
			break
		}
		buffered := turn.preAdmitBuf
		turn.preAdmitBuf = nil
		turn.preAdmitBytes = 0
		p.mu.Unlock()
		for _, bf := range buffered {
			p.processWebFrame(bf)
		}
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) handleTurnSteer(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnSteerParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	if p.acp.Has(params.SessionID) {
		if err := p.acp.SteerTurn(params); err != nil {
			return proxysdk.AcceptedTurnResult{}, err
		}
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	var rawSteerWrap struct {
		Input []kimiInputItem `json:"input"`
	}
	_ = json.Unmarshal(raw, &rawSteerWrap)
	contentParts, skills, err := buildKimiWebPromptParts(rawSteerWrap.Input)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	// P1-1: Check active-turn identity + finished and register steer atomically under p.mu.
	p.mu.Lock()
	turn := s.activeTurn
	nativeID := s.nativeSessionID
	if turn == nil || turn.finished || turn.turnID != params.TurnID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("No active turn to steer.")
	}
	steerPromptID := stableKimiID("gian", []any{"steer", nativeID, params.TurnID, rawSteerWrap.Input}, 32)
	steerMeta, metaErr := buildKimiConversationInputMetadata(steerPromptID, rawSteerWrap.Input)
	if metaErr != nil {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, metaErr
	}
	turn.steerTurns[steerPromptID] = ""
	p.mu.Unlock()

	withdrawSteer := func() {
		p.mu.Lock()
		delete(turn.steerTurns, steerPromptID)
		p.mu.Unlock()
		p.maybeSettleWebTurn(s, turn)
	}

	body := map[string]any{"content": contentParts, "prompt_id": steerPromptID, "metadata": steerMeta}
	if len(skills) > 0 {
		body["skills"] = skills
	}
	rawSub, err := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts", nil, body, 15*time.Second)
	var subResp struct {
		Status string `json:"status"`
	}
	if err != nil {
		// P1-3: Match native code 40927 whether returned as *APIError or converted *proxysdk.DomainError.
		if isKimiNativeCode(err, 40927) {
			// Identical steer replay: already queued on Kimi server.
			subResp.Status = "queued"
		} else {
			withdrawSteer()
			return proxysdk.AcceptedTurnResult{}, mapKimiSteerErr(err)
		}
	} else {
		_ = json.Unmarshal(rawSub, &subResp)
	}
	// P1-3: Require explicit queued admission on `/prompts`; withdraw and abort orphaned work otherwise.
	if subResp.Status != "queued" {
		withdrawSteer()
		if subResp.Status == "running" {
			_, _ = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(steerPromptID)+":abort", nil, map[string]any{}, 5*time.Second)
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("The Kimi session has no active prompt to steer into.")
		}
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Kimi refused to queue the steer while the session is busy.", true)
	}
	rawSteer, err := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts:steer", nil, map[string]any{
		"prompt_ids": []string{steerPromptID},
	}, 15*time.Second)
	if err != nil {
		_, _ = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(steerPromptID)+":abort", nil, map[string]any{}, 5*time.Second)
		withdrawSteer()
		return proxysdk.AcceptedTurnResult{}, mapKimiSteerErr(err)
	}
	var steerResp struct {
		Steered bool `json:"steered"`
	}
	_ = json.Unmarshal(rawSteer, &steerResp)
	// P1-3: Require explicit `steered: true`; withdraw and abort orphaned queued prompt otherwise.
	if !steerResp.Steered {
		_, _ = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(steerPromptID)+":abort", nil, map[string]any{}, 5*time.Second)
		withdrawSteer()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Kimi refused steering while the session is busy.", true)
	}
	p.rotateOpenContentForSteer(s, turn)
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func mapKimiSteerErr(err error) error {
	if err == nil {
		return nil
	}
	var wireErr *proxysdk.WireRequestError
	if errors.As(err, &wireErr) {
		return wireErr
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		err = apiErr.ToDomainError()
	}
	var domErr *proxysdk.DomainError
	if errors.As(err, &domErr) {
		switch domErr.Code {
		case proxysdk.DomainRuntimeUnavailable,
			proxysdk.DomainSessionBusy,
			proxysdk.DomainTurnNotFound,
			proxysdk.DomainRuntimeAuthRequired,
			proxysdk.DomainSessionNotFound,
			proxysdk.DomainSessionStale,
			proxysdk.DomainSessionClosed,
			proxysdk.DomainConfigValueInvalid,
			proxysdk.DomainCapabilityNotSupported,
			proxysdk.DomainNativeSessionNotFound,
			proxysdk.DomainConflict,
			proxysdk.DomainCancelled:
			return domErr
		default:
			if isKimiSteerTransportMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, domErr.Message, true, domErr.Details)
			}
			if isKimiSteerAuthMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainRuntimeAuthRequired, domErr.Message, false, domErr.Details)
			}
			if isKimiSteerTurnEndedMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainTurnNotFound, domErr.Message, false, domErr.Details)
			}
			if isKimiSteerRefusedMsg(domErr.Message) {
				return proxysdk.NewDomainError(proxysdk.DomainSessionBusy, domErr.Message, true, domErr.Details)
			}
			return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, domErr.Message, true, domErr.Details)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) {
		return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
	}
	return proxysdk.ErrRuntimeUnavailable(err.Error(), true)
}

func isKimiSteerTransportMsg(msg string) bool {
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
		"server is not running",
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

func isKimiSteerAuthMsg(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "sign in") ||
		strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "kimi login")
}

func isKimiSteerTurnEndedMsg(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"no active turn",
		"no active prompt",
		"turn not found",
		"turn already ended",
		"already completed",
		"not running",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isKimiSteerRefusedMsg(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"busy",
		"cannot steer",
		"can't steer",
		"steer refused",
		"steer rejected",
		"steering refused",
		"steering rejected",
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

func (p *Proxy) rotateOpenContentForSteer(s *kimiSession, turn *kimiActiveTurn) {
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
	scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
	cids := make([]string, 0, len(turn.contentOpen))
	for cid := range turn.contentOpen {
		cids = append(cids, cid)
	}
	slices.Sort(cids)
	for _, cid := range cids {
		kind := turn.contentOpen[cid]
		text := turn.contentText[cid]
		emitted := turn.contentDeltaEmitted != nil && turn.contentDeltaEmitted[cid]
		rejected := turn.rejectedContent != nil && turn.rejectedContent[cid]
		delete(turn.contentOpen, cid)
		delete(turn.contentText, cid)
		delete(turn.contentJSONLen, cid)
		if turn.contentDone == nil {
			turn.contentDone = make(map[string]bool)
		}
		turn.contentDone[cid] = true
		if turn.contentItemByCID != nil {
			if itemID := turn.contentItemByCID[cid]; itemID != "" {
				if turn.contentSeg == nil {
					turn.contentSeg = make(map[string]int)
				}
				turn.contentSeg[itemID]++
			}
			delete(turn.contentItemByCID, cid)
		}
		if emitted {
			if rejected {
				text = ""
			}
			toClose = append(toClose, closedSeg{cid: cid, kind: kind, text: text})
		}
	}
	p.mu.Unlock()

	for _, item := range toClose {
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: item.cid, Kind: item.kind, Format: kimiContentFormat(item.kind), Content: item.text,
		})
	}
	if len(toClose) > 0 {
		p.orderedSink.WaitPublished(s.streamID)
	}
}

func (p *Proxy) handleTurnInterrupt(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnInterruptParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	if p.acp.Has(params.SessionID) {
		if err := p.acp.InterruptTurn(params); err != nil {
			return proxysdk.AcceptedTurnResult{}, err
		}
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	p.mu.Lock()
	turn := s.activeTurn
	nativeID := s.nativeSessionID
	if turn == nil || turn.finished || turn.turnID != params.TurnID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("Turn is not active.")
	}
	if turn.interruptPending {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict("A Kimi interrupt is already being resolved.")
	}
	promptID := turn.promptID
	steerIDs := make([]string, 0, len(turn.steerTurns))
	for spid := range turn.steerTurns {
		steerIDs = append(steerIDs, spid)
	}
	slices.Sort(steerIDs)
	turn.interruptPending = true
	p.mu.Unlock()

	var aborted bool
	rawAbort, mainErr := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(promptID)+":abort", nil, map[string]any{}, 10*time.Second)
	if mainErr == nil {
		var abortRes struct {
			Aborted bool `json:"aborted"`
		}
		_ = json.Unmarshal(rawAbort, &abortRes)
		aborted = abortRes.Aborted
	}

	// KIMI-P1-4: A steer this turn owns may be queued or running as the next native turn;
	// abort every tracked steer prompt as well and drop it from steerTurns.
	for _, spid := range steerIDs {
		rawSteerAbort, steerErr := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(spid)+":abort", nil, map[string]any{}, 10*time.Second)
		if steerErr == nil {
			var sRes struct {
				Aborted bool `json:"aborted"`
			}
			_ = json.Unmarshal(rawSteerAbort, &sRes)
			if sRes.Aborted {
				aborted = true
			}
		}
		p.mu.Lock()
		if s.activeTurn == turn {
			delete(turn.steerTurns, spid)
		}
		p.mu.Unlock()
	}

	p.mu.Lock()
	turn.interruptPending = false
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict("Kimi continued while interruption was being acknowledged.")
	}
	if !aborted {
		p.mu.Unlock()
		p.maybeSettleWebTurn(s, turn)
		if mainErr != nil {
			return proxysdk.AcceptedTurnResult{}, mainErr
		}
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict("Kimi did not confirm interruption; native work may still be running.")
	}
	turn.interrupted = true
	p.mu.Unlock()
	p.maybeSettleWebTurn(s, turn)
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) handleInteractionRespond(ctx context.Context, raw json.RawMessage) (proxysdk.InteractionRespondResult, error) {
	var params proxysdk.InteractionRespondParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" ||
		params.TurnID == "" || params.ResponseID == "" || params.InteractionID == "" || params.ActionID == "" {
		return proxysdk.InteractionRespondResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid interaction.respond params."}
	}

	respKey := params.SessionID + "\x00" + params.ResponseID
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"interactionId": params.InteractionID,
		"actionId":      params.ActionID,
		"values":        params.Values,
	})
	fp := string(fpBytes)

	p.mu.Lock()
	if prev, ok := p.respLedger[respKey]; ok {
		p.mu.Unlock()
		if prev != fp {
			return proxysdk.InteractionRespondResult{}, proxysdk.ErrConflict("responseId reused with different payload.")
		}
		return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
	}
	p.mu.Unlock()

	if p.acp.Has(params.SessionID) {
		if err := p.acp.RespondInteraction(params); err != nil {
			return proxysdk.InteractionRespondResult{}, err
		}
		p.mu.Lock()
		p.respLedger[respKey] = fp
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
	}

	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.InteractionRespondResult{}, err
	}
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished || turn.turnID != params.TurnID {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionNotFound("Interaction is not pending.")
	}
	pi, ok := turn.interactions[params.InteractionID]
	if !ok || pi.resolved {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionNotFound("Interaction is not pending.")
	}
	if pi.responding {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrConflict("Interaction response is already in flight.")
	}
	if !pi.actionIDs[params.ActionID] {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionActionNotFound("Action was not advertised.")
	}
	// P1-2: Mark responding under lock so concurrent native interaction.ended defers
	// until this HTTP POST completes, guaranteeing exact-once resolution.
	pi.responding = true
	kind := pi.kind
	nativeID := s.nativeSessionID
	nativeIntID := pi.nativeID
	if nativeIntID == "" {
		nativeIntID = params.InteractionID
	}
	p.mu.Unlock()

	var payload map[string]any
	if kind == "approval" {
		payload = map[string]any{"kind": "approval", "decision": params.ActionID}
		if fb, ok := params.Values["feedback"].(string); ok && fb != "" {
			payload["feedback"] = fb
		}
	} else if params.ActionID == "decline" {
		payload = map[string]any{"kind": "question", "dismissed": true}
	} else {
		payload = map[string]any{"kind": "question", "answers": params.Values}
	}

	endpoint := "/api/v1/sessions/" + url.PathEscape(nativeID) + "/interactions/" + url.PathEscape(nativeIntID)
	if _, err := p.web.Request(ctx, http.MethodPost, endpoint, nil, payload, 15*time.Second); err != nil {
		p.mu.Lock()
		// P1-2: Keep pi.responding = true until post-resolve notifications finish emitting
		// so concurrent native turn.ended cannot emit turn.completed + idle before running!
		shouldCancel := pi.endedWhileResponding && !pi.resolved && s.activeTurn == turn && !turn.finished
		var scope proxysdk.TurnScope
		var transitionToRunning bool
		var avail map[string]proxysdk.AvailableAction
		if shouldCancel {
			pi.resolved = true
			pi.endedWhileResponding = false
			scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
			hasOtherPending := false
			for _, other := range turn.interactions {
				if !other.resolved {
					hasOtherPending = true
					break
				}
			}
			if !hasOtherPending && s.state == "waiting_interaction" {
				s.state = "running"
				s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
				avail = p.webAvailableActionsLocked(s)
				transitionToRunning = true
			}
		}
		if !shouldCancel {
			pi.responding = false
		}
		p.mu.Unlock()
		if shouldCancel {
			p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
				InteractionID: params.InteractionID,
				Outcome:       "cancelled",
			})
			p.mu.Lock()
			canEmitRunning := transitionToRunning && s.activeTurn == turn && !turn.finished && s.state == "running"
			p.mu.Unlock()
			if canEmitRunning {
				p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
					State:            "running",
					AvailableActions: avail,
					UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
				})
			}
			p.mu.Lock()
			pi.responding = false
			p.mu.Unlock()
		}
		// P1-2: Now that responding cleared AFTER notifications, settle any deferred native turn.ended.
		p.maybeSettleWebTurn(s, turn)
		return proxysdk.InteractionRespondResult{}, err
	}

	p.mu.Lock()
	// P1-2: Keep pi.responding = true while emitting InteractionResolved + SessionUpdated(running)
	// so concurrent native turn.ended cannot invert notification order (idle before running).
	pi.endedWhileResponding = false
	p.respLedger[respKey] = fp
	alreadyResolved := pi.resolved
	var scope proxysdk.TurnScope
	var transitionToRunning bool
	var avail map[string]proxysdk.AvailableAction
	if !alreadyResolved {
		pi.resolved = true
		scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
		hasOtherPending := false
		for _, other := range turn.interactions {
			if !other.resolved {
				hasOtherPending = true
				break
			}
		}
		if !hasOtherPending && s.activeTurn == turn && !turn.finished && s.state == "waiting_interaction" {
			s.state = "running"
			s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			avail = p.webAvailableActionsLocked(s)
			transitionToRunning = true
		}
	} else {
		pi.responding = false
	}
	p.mu.Unlock()

	if !alreadyResolved {
		resolved := proxysdk.InteractionResolvedData{
			InteractionID: params.InteractionID,
			Outcome:       "submitted",
			ActionID:      params.ActionID,
		}
		if kind == "question" && params.ActionID == "decline" {
			resolved.Outcome = "cancelled"
			resolved.ActionID = ""
		}
		p.notifier.InteractionResolved(scope, resolved)
		p.mu.Lock()
		canEmitRunning := transitionToRunning && s.activeTurn == turn && !turn.finished && s.state == "running"
		p.mu.Unlock()
		if canEmitRunning {
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:            "running",
				AvailableActions: avail,
				UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
		p.mu.Lock()
		pi.responding = false
		p.mu.Unlock()
	}
	// P1-2: Now that interaction resolved and notifications emitted, settle any deferred native turn.ended.
	p.maybeSettleWebTurn(s, turn)
	return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
}

func (p *Proxy) handleSessionFork(ctx context.Context, raw json.RawMessage) (proxysdk.SessionForkResult, error) {
	var params proxysdk.SessionForkParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SourceSessionID == "" || params.SourceStreamID == "" || params.SessionID == "" {
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sourceSessionId, sourceStreamId, and sessionId are required."}
	}
	if p.acp.Has(params.SourceSessionID) {
		return proxysdk.SessionForkResult{}, proxysdk.ErrCapabilityNotSupported("Fork: " + ACPLaneUnavailable)
	}
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"sourceSessionId": params.SourceSessionID,
		"sourceStreamId":  params.SourceStreamID,
		"anchor":          params.Anchor,
		"hostServices":    params.HostServices,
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
	p.mu.Lock()
	if src.activeTurn != nil && !src.activeTurn.finished {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrSessionBusy("Refusing to fork while a turn is active.", true)
	}
	var origin proxysdk.ForkOrigin
	body := map[string]any{}
	srcNative := src.nativeSessionID
	cwd := src.cwd
	needHistoryLookup := false
	var matchedCompleted *kimiCompletedTurn
	switch params.Anchor.Type {
	case "head":
		if src.lastCompleted == nil {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("Source session has no completed turn to fork from.")
		}
		origin = proxysdk.ForkOrigin{Kind: "fork", SessionID: src.id, TurnID: src.lastCompleted.turnID, SourceTurnID: src.lastCompleted.promptID}
	case "turn":
		if params.Anchor.TurnID == "" || params.Anchor.SourceTurnID == "" {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "anchor.turnId and anchor.sourceTurnId are required."}
		}
		origin = proxysdk.ForkOrigin{Kind: "fork", SessionID: src.id, TurnID: params.Anchor.TurnID, SourceTurnID: params.Anchor.SourceTurnID}
		for i := len(src.completedTurns) - 1; i >= 0; i-- {
			if src.completedTurns[i].promptID == params.Anchor.SourceTurnID {
				rec := src.completedTurns[i]
				rec.ownedNativeTurnIDs = append([]string(nil), rec.ownedNativeTurnIDs...)
				matchedCompleted = &rec
				break
			}
		}
		// P1-4, R9-P1-2, R9-P1-3: Restrict fast-path strictly to single-turn non-poisoned
		// lastCompleted matching TS service.ts:983-984; any older, poisoned, or multi-turn
		// (steered) boundary MUST verify full merged history so duplicate/regressing
		// continuations (including mixed background + steer turns) can never bypass validation.
		if src.lastCompleted != nil && src.lastCompleted.promptID == params.Anchor.SourceTurnID &&
			!src.lastCompleted.boundaryPoisoned &&
			len(src.lastCompleted.ownedNativeTurnIDs) <= 1 &&
			src.lastCompleted.nativeTurnNo != nil && isJSSafeNonNegativeInt(*src.lastCompleted.nativeTurnNo) {
			body["turn_index"] = *src.lastCompleted.nativeTurnNo
		} else {
			if matchedCompleted != nil && matchedCompleted.boundaryPoisoned && len(matchedCompleted.ownedNativeTurnIDs) == 0 {
				p.mu.Unlock()
				return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi fork boundary for %q was invalidated.", params.Anchor.SourceTurnID))
			}
			needHistoryLookup = true
		}
	default:
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "anchor.type must be head or turn."}
	}
	p.mu.Unlock()

	if needHistoryLookup {
		allTurns, herr := p.fetchAllConversationHistory(ctx, srcNative)
		if herr != nil {
			return proxysdk.SessionForkResult{}, herr
		}
		// P1-4: Align fork history validation and attribution strictly with TS
		// `groupConversationTurns` and `forkTurnNumber` (service.ts:982-1000).
		groups, gerr := groupKimiConversationTurns(allTurns)
		if gerr != nil {
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("Kimi history cannot identify the selected turn boundary: " + gerr.Error())
		}
		var target *kimiTurnGroup
		for i := range groups {
			if groups[i].promptID == params.Anchor.SourceTurnID {
				target = &groups[i]
				break
			}
		}
		if target == nil || len(target.turns) == 0 {
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Fork boundary %q is not available on this Kimi session.", params.Anchor.SourceTurnID))
		}
		// R9-P1-3 & R10 P1-3: Merge all proven native turns for this boundary:
		//  - target.turns (opener + opener-owned background continuations)
		//  - EVERY owned steer turn expanded into its COMPLETE attributed history group
		//    (including background continuations owned by that steer!)
		// Deduplicate by TurnID, sort by exact history position in allTurns, and validate
		// every turn is ended with strictly increasing, distinct turn_numbers.
		byTurnID := make(map[string]kimiNativeTurn, len(allTurns))
		posByTurnID := make(map[string]int, len(allTurns))
		for pos, nt := range allTurns {
			if nt.TurnID == "" {
				continue
			}
			if _, dup := byTurnID[nt.TurnID]; dup {
				return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("Kimi history contains duplicate native turn identifiers.")
			}
			byTurnID[nt.TurnID] = nt
			posByTurnID[nt.TurnID] = pos
		}
		groupByTurnID := make(map[string]int, len(allTurns))
		for gIdx := range groups {
			for _, gnt := range groups[gIdx].turns {
				if gnt.TurnID != "" {
					groupByTurnID[gnt.TurnID] = gIdx
				}
			}
		}

		mergedIDs := make(map[string]bool, len(target.turns))
		for _, nt := range target.turns {
			if _, ok := byTurnID[nt.TurnID]; !ok {
				return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi history cannot verify turn %q.", nt.TurnID))
			}
			mergedIDs[nt.TurnID] = true
		}
		if matchedCompleted != nil && (matchedCompleted.boundaryPoisoned || len(matchedCompleted.ownedNativeTurnIDs) > 1) {
			if len(matchedCompleted.ownedNativeTurnIDs) == 0 {
				return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi fork boundary for %q was invalidated.", params.Anchor.SourceTurnID))
			}
			prevOwnedPos := -1
			for i, tid := range matchedCompleted.ownedNativeTurnIDs {
				pos, ok := posByTurnID[tid]
				if !ok {
					return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi history cannot prove complete fork boundary for %q.", params.Anchor.SourceTurnID))
				}
				if i > 0 && pos <= prevOwnedPos {
					return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi continuation boundary for %q is ambiguous or out of order.", params.Anchor.SourceTurnID))
				}
				prevOwnedPos = pos
				// P1-3: Expand every proven owned turn (including steers) into its complete
				// attributed history group so steer-owned background continuations are included
				// and validated for ended status and strictly increasing turn indices.
				gIdx, hasGroup := groupByTurnID[tid]
				if !hasGroup {
					return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi history cannot attribute owned continuation %q.", tid))
				}
				for _, gnt := range groups[gIdx].turns {
					if _, exists := byTurnID[gnt.TurnID]; !exists {
						return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi history cannot verify continuation turn %q.", gnt.TurnID))
					}
					mergedIDs[gnt.TurnID] = true
				}
			}
		}

		type positionedTurn struct {
			pos int
			nt  kimiNativeTurn
		}
		merged := make([]positionedTurn, 0, len(mergedIDs))
		for tid := range mergedIDs {
			merged = append(merged, positionedTurn{pos: posByTurnID[tid], nt: byTurnID[tid]})
		}
		slices.SortFunc(merged, func(a, b positionedTurn) int {
			return a.pos - b.pos
		})

		var maxTurnNo int64 = -1
		for i, pt := range merged {
			if pt.nt.Status != "ended" || pt.nt.TurnNumber == nil || !isJSSafeNonNegativeInt(*pt.nt.TurnNumber) {
				return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi has no completed native turn for %q.", params.Anchor.SourceTurnID))
			}
			if i > 0 && *pt.nt.TurnNumber <= maxTurnNo {
				return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi history has duplicate or regressing continuation turn index for %q.", params.Anchor.SourceTurnID))
			}
			maxTurnNo = *pt.nt.TurnNumber
		}
		if !isJSSafeNonNegativeInt(maxTurnNo) {
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable(fmt.Sprintf("Kimi has no valid native turn index for %q.", params.Anchor.SourceTurnID))
		}
		body["turn_index"] = maxTurnNo
	}

	rawChild, err := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(srcNative)+":fork", nil, body, 15*time.Second)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	var child struct {
		ID  string `json:"id"`
		CWD string `json:"cwd"`
	}
	_ = json.Unmarshal(rawChild, &child)
	if child.ID == "" {
		return proxysdk.SessionForkResult{}, proxysdk.ErrRuntimeError("Kimi fork returned no child session id.", true)
	}
	if child.CWD != "" {
		cwd = child.CWD
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	forked := &kimiSession{
		id:              params.SessionID,
		nativeSessionID: child.ID,
		streamID:        "stream-" + proxysdk.NewUUID(),
		cwd:             cwd,
		state:           "idle",
		parentSessionID: src.id,
		createdAt:       now,
		updatedAt:       now,
	}
	p.mu.Lock()
	p.sessions[forked.id] = forked
	p.byNative[forked.nativeSessionID] = forked
	p.mu.Unlock()

	if err := p.web.Subscribe(ctx, forked.nativeSessionID); err != nil {
		p.mu.Lock()
		delete(p.sessions, forked.id)
		delete(p.byNative, forked.nativeSessionID)
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, err
	}

	p.mu.Lock()
	res := proxysdk.SessionForkResult{Session: p.serializeSessionLocked(forked), Origin: origin}
	p.forkLedger[forked.id] = forkLedgerEntry{fingerprint: fp, result: res}
	p.mu.Unlock()
	return res, nil
}

func (p *Proxy) handleSidechatCreate(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatCreateParams
	if err := json.Unmarshal(raw, &params); err != nil || params.ParentSessionID == "" || params.ParentStreamID == "" || params.SidechatID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "parentSessionId, parentStreamId, and sidechatId are required."}
	}
	if p.acp.Has(params.ParentSessionID) {
		return proxysdk.SidechatResult{}, proxysdk.ErrCapabilityNotSupported("Side Chat: " + ACPLaneUnavailable)
	}
	parent, err := p.requireOrdinaryStream(params.ParentSessionID, params.ParentStreamID)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	p.mu.Lock()
	if parent.activeTurn != nil && !parent.activeTurn.finished {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrSessionBusy("Refusing to open a Side Chat while a turn is active.", true)
	}
	anchor := proxysdk.SidechatAnchor{Type: "empty"}
	if parent.lastCompleted != nil {
		anchor = proxysdk.SidechatAnchor{Type: "turn", TurnID: parent.lastCompleted.turnID, SourceTurnID: parent.lastCompleted.promptID}
	}
	parentNative := parent.nativeSessionID
	cwd := parent.cwd
	p.mu.Unlock()

	rawChild, err := p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(parentNative)+":fork", nil, map[string]any{
		"metadata": map[string]any{
			"parent_session_id":  parentNative,
			"child_session_kind": "child",
		},
	}, 15*time.Second)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	var child struct {
		ID  string `json:"id"`
		CWD string `json:"cwd"`
	}
	_ = json.Unmarshal(rawChild, &child)
	if child.ID == "" {
		return proxysdk.SidechatResult{}, proxysdk.ErrRuntimeError("Kimi sidechat fork returned no child id.", true)
	}
	if child.CWD != "" {
		cwd = child.CWD
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	token, err := p.sidechat.Seal(proxysdk.SidechatResumeRecord{
		SidechatID:      params.SidechatID,
		ParentSessionID: params.ParentSessionID,
		NativeSessionID: child.ID,
		Anchor:          anchor,
		SessionConfig:   proxysdk.ConfigMap{},
		CreatedAt:       now,
	})
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	sc := &kimiSession{
		id:              params.SidechatID,
		nativeSessionID: child.ID,
		streamID:        "stream-" + proxysdk.NewUUID(),
		cwd:             cwd,
		state:           "idle",
		isSidechat:      true,
		parentSessionID: params.ParentSessionID,
		resumeRef:       token,
		anchor:          anchor,
		createdAt:       now,
		updatedAt:       now,
	}
	p.mu.Lock()
	p.sessions[sc.id] = sc
	p.byNative[sc.nativeSessionID] = sc
	p.mu.Unlock()

	if err := p.web.Subscribe(ctx, sc.nativeSessionID); err != nil {
		p.mu.Lock()
		delete(p.sessions, sc.id)
		delete(p.byNative, sc.nativeSessionID)
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, err
	}
	p.mu.Lock()
	snap := p.serializeSidechatLocked(sc)
	p.mu.Unlock()
	return proxysdk.SidechatResult{Sidechat: snap}, nil
}

func (p *Proxy) handleSidechatResume(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatResumeParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SidechatID == "" || params.ParentSessionID == "" || params.ResumeRef.ID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sidechatId, parentSessionId, and resumeRef.id are required."}
	}
	rec, isClosed, err := p.sidechat.Unseal(params.ResumeRef.ID)
	if isClosed {
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("This Side Chat was closed permanently.")
	}
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	if rec.SidechatID != params.SidechatID || rec.ParentSessionID != params.ParentSessionID {
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("Resume reference does not match sidechat identity.")
	}
	if err := p.web.EnsureStarted(ctx); err != nil {
		return proxysdk.SidechatResult{}, err
	}
	rawInfo, err := p.web.Request(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(rec.NativeSessionID), nil, nil, 15*time.Second)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	var info struct {
		CWD string `json:"cwd"`
	}
	_ = json.Unmarshal(rawInfo, &info)

	now := time.Now().UTC().Format(time.RFC3339Nano)
	sc := &kimiSession{
		id:              params.SidechatID,
		nativeSessionID: rec.NativeSessionID,
		streamID:        "stream-" + proxysdk.NewUUID(),
		cwd:             info.CWD,
		state:           "idle",
		isSidechat:      true,
		parentSessionID: params.ParentSessionID,
		resumeRef:       params.ResumeRef.ID,
		anchor:          rec.Anchor,
		createdAt:       rec.CreatedAt,
		updatedAt:       now,
	}
	p.mu.Lock()
	p.sessions[sc.id] = sc
	p.byNative[sc.nativeSessionID] = sc
	p.mu.Unlock()
	if err := p.web.Subscribe(ctx, sc.nativeSessionID); err != nil {
		return proxysdk.SidechatResult{}, err
	}
	p.mu.Lock()
	snap := p.serializeSidechatLocked(sc)
	p.mu.Unlock()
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
		if sc.activeTurn != nil && !sc.activeTurn.finished {
			p.mu.Unlock()
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSessionBusy("Cannot close while a turn is active.", false)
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
		nativeID = sc.nativeSessionID
		streamID = sc.streamID
		delete(p.sessions, sc.id)
		if p.byNative[nativeID] == sc {
			delete(p.byNative, nativeID)
		}
		p.mu.Unlock()
		break
	}
	if nativeID != "" {
		p.web.Unsubscribe(nativeID)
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

// Trace routing metadata only. Web frames can contain prompts and tool credentials.
func (p *Proxy) traceWebFrame(w io.Writer, frame map[string]any) {
	if p.getenv != nil && p.getenv("GIAN_KIMI_TRACE_FRAMES") == "1" {
		kind, _ := frame["type"].(string)
		fmt.Fprintf(w, "[kimi-frame] {\"type\":%q}\n", kind)
	}
}

// onWebFrame receives `/api/v1/ws` frames, buffering any pre-admission events
// until REST `/prompts` has confirmed admission and emitted `turn.started`.
func (p *Proxy) onWebFrame(frame map[string]any) {
	p.traceWebFrame(os.Stderr, frame)
	nativeID, _ := frame["session_id"].(string)
	if nativeID == "" {
		return
	}
	p.mu.Lock()
	s := p.byNative[nativeID]
	if s == nil || s.muted || s.activeTurn == nil || s.activeTurn.finished {
		p.mu.Unlock()
		return
	}
	turn := s.activeTurn
	if !turn.admitted || turn.draining {
		// P1-5: Enforce explicit count and byte bounds with fail-closed overflow
		// rather than silently dropping frames (such as terminal turn.ended).
		if turn.preAdmitOverflw == "" {
			raw, _ := json.Marshal(frame)
			frameBytes := len(raw)
			if len(turn.preAdmitBuf) >= maxPreAdmitFrames || turn.preAdmitBytes+frameBytes > maxPreAdmitBytes {
				turn.preAdmitOverflw = "Kimi pre-admission WebSocket frame buffer overflowed."
				turn.preAdmitBuf = nil
				turn.preAdmitBytes = 0
			} else {
				turn.preAdmitBuf = append(turn.preAdmitBuf, frame)
				turn.preAdmitBytes += frameBytes
			}
		}
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	p.processWebFrame(frame)
}

func (p *Proxy) onWebDisconnected() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		if s.activeTurn != nil && !s.activeTurn.finished {
			s.activeTurn.resyncing = true
		}
	}
}

// processWebFrame implements the authentic Kimi 2.7+ Web conversation protocol
// (`turns`, `turn.started`, `turn.ended`, `turn.updated`, `item.started`,
// `item.delta`, `item.updated`, `item.ended`, `interaction`, `todo`, `context`)
// with strict native prompt ownership matching TS conversation-turn.ts.
func (p *Proxy) processWebFrame(frame map[string]any) {
	nativeID, _ := frame["session_id"].(string)
	if nativeID == "" {
		return
	}
	ft, _ := frame["type"].(string)
	if agentID, hasAgent := frame["agent_id"].(string); hasAgent && agentID != "" && ft != "session" && agentID != "main" {
		p.processSubagentWebFrame(frame, nativeID, agentID, ft)
		return
	}

	p.mu.Lock()
	s := p.byNative[nativeID]
	if s == nil || s.muted || s.activeTurn == nil || s.activeTurn.finished {
		p.mu.Unlock()
		return
	}
	turn := s.activeTurn
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}

	// Handle top-level non-turn-scoped frames.
	switch ft {
	case "interaction":
		intID, _ := frame["interaction_id"].(string)
		intKind, _ := frame["kind"].(string)
		intStatus, _ := frame["status"].(string)
		if intID == "" || (intKind != "approval" && intKind != "question") || (intStatus != "pending" && intStatus != "ended") {
			p.mu.Unlock()
			return
		}
		toolCallID, _ := frame["tool_call_id"].(string)
		owned := turn.ownedInteractions[intID] || (toolCallID != "" && turn.ownedTools[toolCallID])
		if !owned {
			// P0-A: Buffer unowned interaction frames until an owned tool_call proves ownership.
			// Foreign tool approvals are never emitted and never mutate session state.
			if len(turn.unboundInteract) < 4096 {
				turn.unboundInteract = append(turn.unboundInteract, frame)
			}
			p.mu.Unlock()
			return
		}
		turn.ownedInteractions[intID] = true
		p.mu.Unlock()
		p.deliverOwnedInteraction(s, turn, scope, frame)
		return

	case "context":
		if turn.boundNativeTurn == "" {
			p.mu.Unlock()
			return
		}
		usedF, ok := frame["context_tokens"].(float64)
		if !ok {
			usedF, ok = frame["used"].(float64)
		}
		if !ok {
			usedF, ok = frame["used_tokens"].(float64)
		}
		winF, hasWin := frame["max_context_tokens"].(float64)
		if !hasWin {
			winF, hasWin = frame["window"].(float64)
		}
		if !hasWin {
			winF, hasWin = frame["max_tokens"].(float64)
		}
		tid := turn.boundNativeTurn
		if id, _ := frame["turn_id"].(string); id != "" {
			tid = id
		}
		p.mu.Unlock()
		if message, _ := frame["message_id"].(string); message != "" {
			p.reportWebUsage(turn, scope, tid, message, frame)
		}
		if ok && usedF >= 0 {
			u := proxysdk.UsageUpdatedData{
				HasContext: true,
				Context:    &proxysdk.ContextUsage{Used: int64(usedF)},
			}
			if hasWin && winF > 0 {
				w := int64(winF)
				u.Context.Window = &w
			}
			p.notifier.TurnUsageUpdated(scope, u)
		}
		return

	case "todo":
		if turn.boundNativeTurn == "" {
			p.mu.Unlock()
			return
		}
		rawItems, _ := frame["items"].([]any)
		steps := make([]proxysdk.PlanStep, 0, len(rawItems))
		for i, rs := range rawItems {
			m, _ := rs.(map[string]any)
			if m == nil {
				continue
			}
			text, _ := m["title"].(string)
			if text == "" {
				continue
			}
			st, _ := m["status"].(string)
			switch st {
			case "done", "completed":
				st = "completed"
			case "in_progress":
				st = "in_progress"
			default:
				st = "pending"
			}
			steps = append(steps, proxysdk.PlanStep{ID: fmt.Sprintf("step-%d", i), Text: text, Status: st})
		}
		// R13-P1-1: Budget complete JSON-serialized plan steps strictly under frame limit.
		steps = eventorder.BoundPlanSteps(steps, eventorder.MaxPlanPayloadJSONBytes)
		p.mu.Unlock()
		p.notifier.PlanUpdated(scope, proxysdk.PlanUpdatedData{PlanID: "kimi:todos:" + eventorder.EncodeInjectiveIDPart(nativeID), Title: "Plan", Steps: steps})
		return

	case "turns.failed":
		// P1-A: Snapshot resync failure must fail the active turn closed rather than hanging.
		errMsg := "Kimi conversation snapshot failed."
		if em, ok := frame["error"].(string); ok && em != "" {
			errMsg = em
		} else if emo, ok := frame["error"].(map[string]any); ok {
			if m, ok := emo["message"].(string); ok && m != "" {
				errMsg = m
			}
		} else if m, ok := frame["message"].(string); ok && m != "" {
			errMsg = m
		}
		p.mu.Unlock()
		p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError(errMsg, true))
		return

	case "turns":
		// Reconcile native conversation snapshot (initial subscribe or reconnect resync).
		rawTurns, ok := frame["turns"].([]any)
		if !ok {
			p.mu.Unlock()
			p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Invalid Kimi conversation snapshot.", true))
			return
		}
		var matched []map[string]any
		for _, rt := range rawTurns {
			tm, _ := rt.(map[string]any)
			if tm == nil {
				continue
			}
			tid, _ := tm["turn_id"].(string)
			items, _ := tm["items"].([]any)
			if tid == "" {
				continue
			}
			if len(matched) == 0 {
				if kimiItemsHasPrompt(items, turn.promptID) {
					turn.boundNativeTurn = tid
					recordOwnedNativeTurnLocked(turn, tid)
					// P1-3: Match steer prompts injected into the base native turn itself.
					for _, spid := range kimiItemsMatchingSteers(items, turn.steerTurns) {
						turn.steerTurns[spid] = tid
					}
					turn.bufferedTurns = make(map[string][]map[string]any)
					turn.excludedTurns = make(map[string]bool)
					matched = append(matched, tm)
				}
				continue
			}
			if steerPIDs := kimiItemsMatchingSteers(items, turn.steerTurns); len(steerPIDs) > 0 {
				for _, spid := range steerPIDs {
					turn.steerTurns[spid] = tid
				}
				recordOwnedNativeTurnLocked(turn, tid)
				matched = append(matched, tm)
			}
		}
		if len(matched) == 0 {
			shouldFail := turn.resyncing || turn.boundNativeTurn != ""
			p.mu.Unlock()
			if shouldFail {
				p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi snapshot lost its bound prompt.", true))
			}
			return
		}
		// Pre-register running/ended turn status across the ENTIRE snapshot before hydrating
		// so an ended opener cannot prematurely settle while a steer continuation is running.
		turn.runningNativeTurns = make(map[string]bool)
		turn.hasNativeEnd = false
		for _, tm := range matched {
			tid, _ := tm["turn_id"].(string)
			st, _ := tm["status"].(string)
			if st == "running" {
				turn.runningNativeTurns[tid] = true
			}
		}
		p.mu.Unlock()
		for _, tm := range matched {
			p.mu.Lock()
			done := turn.finished || s.activeTurn != turn
			p.mu.Unlock()
			if done {
				return
			}
			p.hydrateSnapshotTurn(s, turn, scope, tm)
		}
		p.mu.Lock()
		turn.resyncing = false
		p.mu.Unlock()
		p.maybeSettleWebTurn(s, turn)
		return
	}

	// Native turn-scoped frames: `turn.*` and `item.*` with prompt-ownership binding.
	if !strings.HasPrefix(ft, "turn.") && !strings.HasPrefix(ft, "item.") {
		p.mu.Unlock()
		return
	}

	nativeTurnID, _ := frame["turn_id"].(string)
	if nativeTurnID == "" {
		if tm, ok := frame["turn"].(map[string]any); ok {
			nativeTurnID, _ = tm["turn_id"].(string)
		}
	}
	if nativeTurnID == "" || turn.excludedTurns[nativeTurnID] {
		p.mu.Unlock()
		return
	}

	var toDeliver []map[string]any
	if turn.ownedNativeTurns[nativeTurnID] {
		// Also track steer prompt IDs on already-owned turns.
		if (ft == "item.started" || ft == "item.ended") && len(turn.steerTurns) > 0 {
			if item, ok := frame["item"].(map[string]any); ok && item["type"] == "user_message" {
				for _, pid := range extractStringSlice(item["prompt_ids"]) {
					if _, exists := turn.steerTurns[pid]; exists {
						turn.steerTurns[pid] = nativeTurnID
					}
				}
			}
		}
		toDeliver = []map[string]any{frame}
	} else {
		// Buffer frames for this native turn until its user_message opener proves ownership.
		turn.bufferedTurns[nativeTurnID] = append(turn.bufferedTurns[nativeTurnID], frame)
		if ft == "item.started" || ft == "item.ended" {
			if item, ok := frame["item"].(map[string]any); ok && item["type"] == "user_message" && item["placement"] == "opener" {
				pids := extractStringSlice(item["prompt_ids"])
				if slices.Contains(pids, turn.promptID) {
					turn.boundNativeTurn = nativeTurnID
					recordOwnedNativeTurnLocked(turn, nativeTurnID)
					toDeliver = turn.bufferedTurns[nativeTurnID]
					delete(turn.bufferedTurns, nativeTurnID)
					if len(turn.steerTurns) > 0 {
						for _, bf := range toDeliver {
							if it, ok := bf["item"].(map[string]any); ok && it["type"] == "user_message" {
								for _, spid := range matchSteerIDs(extractStringSlice(it["prompt_ids"]), turn.steerTurns) {
									turn.steerTurns[spid] = nativeTurnID
								}
							}
						}
					}
				} else if matchedSteers := matchSteerIDs(pids, turn.steerTurns); len(matchedSteers) > 0 {
					for _, spid := range matchedSteers {
						turn.steerTurns[spid] = nativeTurnID
					}
					recordOwnedNativeTurnLocked(turn, nativeTurnID)
					toDeliver = turn.bufferedTurns[nativeTurnID]
					delete(turn.bufferedTurns, nativeTurnID)
				} else {
					delete(turn.bufferedTurns, nativeTurnID)
					turn.excludedTurns[nativeTurnID] = true
				}
			}
		}
		if ft == "turn.ended" && len(toDeliver) == 0 && !turn.ownedNativeTurns[nativeTurnID] {
			delete(turn.bufferedTurns, nativeTurnID)
			turn.excludedTurns[nativeTurnID] = true
		}
	}
	p.mu.Unlock()

	for _, df := range toDeliver {
		p.deliverBoundWebFrame(s, turn, scope, df)
	}
}

func (p *Proxy) deliverOwnedInteraction(s *kimiSession, turn *kimiActiveTurn, scope proxysdk.TurnScope, frame map[string]any) {
	nativeIntID, _ := frame["interaction_id"].(string)
	intKind, _ := frame["kind"].(string)
	intStatus, _ := frame["status"].(string)
	if nativeIntID == "" {
		return
	}
	// R13-P1-2 & R13-P1-3: Map native interaction_id into a compact, collision-free
	// disjoint wire ID so oversized native IDs (e.g. 16 MiB) never break the stream.
	wireIntID := eventorder.EncodeDisjointWireID("kimi-int", nativeIntID)

	if intStatus == "ended" {
		p.mu.Lock()
		if s.activeTurn != turn || turn.finished {
			p.mu.Unlock()
			return
		}
		// R14-P1-2: Strictly separate upstream native interaction_id lookups from wire IDs.
		// Never fall back to looking up raw nativeIntID in the wire-keyed turn.interactions map,
		// so a native ID that happens to equal another interaction's wire ID cannot alias it.
		mappedWireID, ok := "", false
		if turn.wireByNativeInt != nil {
			mappedWireID, ok = turn.wireByNativeInt[nativeIntID]
		}
		if !ok {
			p.mu.Unlock()
			return
		}
		pi, ok := turn.interactions[mappedWireID]
		if !ok || pi.nativeID != nativeIntID || pi.resolved {
			p.mu.Unlock()
			return
		}
		lookupID := mappedWireID
		// P1-2: If an interaction.respond HTTP POST is currently in flight, record that
		// native ended arrived and let the HTTP response settle the interaction once.
		if pi.responding {
			pi.endedWhileResponding = true
			p.mu.Unlock()
			return
		}
		pi.resolved = true
		hasOtherPending := false
		for _, other := range turn.interactions {
			if !other.resolved {
				hasOtherPending = true
				break
			}
		}
		transitionToRunning := !hasOtherPending && s.state == "waiting_interaction"
		var avail map[string]proxysdk.AvailableAction
		if transitionToRunning {
			s.state = "running"
			s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			avail = p.webAvailableActionsLocked(s)
		}
		p.mu.Unlock()

		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: lookupID,
			Outcome:       "cancelled",
		})
		if transitionToRunning {
			p.mu.Lock()
			muted := s.muted
			p.mu.Unlock()
			if !muted {
				p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: scope.SessionID, StreamID: scope.StreamID}, proxysdk.SessionUpdatedData{
					State:            "running",
					AvailableActions: avail,
					UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
				})
			}
		}
		return
	}

	// status == "pending"
	var actions []proxysdk.InteractionAction
	actionSet := map[string]bool{}
	if intKind == "approval" {
		actions = []proxysdk.InteractionAction{
			{ID: "approved", Label: "Approve", Style: "primary"},
			{ID: "rejected", Label: "Reject", Style: "danger"},
		}
		actionSet["approved"] = true
		actionSet["rejected"] = true
	} else {
		actions = []proxysdk.InteractionAction{
			{ID: "accept", Label: "Submit", Style: "primary"},
			{ID: "decline", Label: "Dismiss", Style: "danger"},
		}
		actionSet["accept"] = true
		actionSet["decline"] = true
	}

	title, _ := frame["title"].(string)
	if strings.TrimSpace(title) == "" {
		title = "Kimi requires input"
	}
	title = proxysdk.RedactToolText(title)
	safeFrame, _ := proxysdk.RedactToolValue(frame).(map[string]any)
	reqData, fitOK := eventorder.BoundInteractionRequest(proxysdk.InteractionRequestedData{
		InteractionID: wireIntID,
		Title:         title,
		Presentation:  proxysdk.InteractionPresentation{Kind: intKind},
		Inputs:        []proxysdk.InteractionInput{},
		Actions:       actions,
		Context:       safeFrame,
	}, eventorder.MaxInteractionPayloadJSONBytes)
	if !fitOK {
		// R14-P1-3: Fail closed cleanly without advertising a truncated interaction.
		p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Interaction request exceeds protocol frame budget and cannot be represented without dropping decisions.", false))
		return
	}

	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	if s.muted {
		turn.finished = true
		s.activeTurn = nil
		for _, pi := range turn.interactions {
			pi.resolved = true
		}
		p.mu.Unlock()
		return
	}
	if (turn.wireByNativeInt != nil && turn.wireByNativeInt[nativeIntID] != "") || turn.interactions[wireIntID] != nil {
		p.mu.Unlock()
		return
	}
	if turn.wireByNativeInt == nil {
		turn.wireByNativeInt = make(map[string]string)
	}
	turn.wireByNativeInt[nativeIntID] = wireIntID
	turn.interactions[wireIntID] = &kimiPendingInteraction{
		interactionID: wireIntID,
		nativeID:      nativeIntID,
		kind:          intKind,
		actionIDs:     actionSet,
	}
	s.state = "waiting_interaction"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	avail := p.webAvailableActionsLocked(s)
	p.mu.Unlock()

	p.notifier.InteractionRequested(scope, reqData)
	p.mu.Lock()
	muted := s.muted || s.streamID != scope.StreamID
	p.mu.Unlock()
	if !muted {
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: scope.SessionID, StreamID: scope.StreamID}, proxysdk.SessionUpdatedData{
			State:            "waiting_interaction",
			AvailableActions: avail,
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
}

func (p *Proxy) associateOwnedToolAndFlush(s *kimiSession, turn *kimiActiveTurn, scope proxysdk.TurnScope, itemID string, item map[string]any) {
	intID, _ := item["interaction_id"].(string)
	p.mu.Lock()
	if itemID != "" {
		turn.ownedTools[itemID] = true
	}
	if intID != "" {
		turn.ownedInteractions[intID] = true
	}
	var ready []map[string]any
	if len(turn.unboundInteract) > 0 {
		remaining := make([]map[string]any, 0, len(turn.unboundInteract))
		for _, uf := range turn.unboundInteract {
			ufIntID, _ := uf["interaction_id"].(string)
			ufToolID, _ := uf["tool_call_id"].(string)
			if turn.ownedInteractions[ufIntID] || (ufToolID != "" && turn.ownedTools[ufToolID]) {
				if ufIntID != "" {
					turn.ownedInteractions[ufIntID] = true
				}
				ready = append(ready, uf)
			} else {
				remaining = append(remaining, uf)
			}
		}
		turn.unboundInteract = remaining
	}
	p.mu.Unlock()

	for _, rf := range ready {
		p.deliverOwnedInteraction(s, turn, scope, rf)
	}
}

func recordOwnedNativeTurnLocked(turn *kimiActiveTurn, tid string) {
	if turn == nil || tid == "" {
		return
	}
	if !turn.ownedNativeTurns[tid] {
		turn.ownedNativeTurns[tid] = true
		turn.ownedTurnOrder = append(turn.ownedTurnOrder, tid)
	}
}

func orderedOwnedNativeTurnsLocked(turn *kimiActiveTurn) []string {
	if turn == nil {
		return nil
	}
	seen := make(map[string]bool, len(turn.ownedNativeTurns))
	out := make([]string, 0, len(turn.ownedNativeTurns))
	if turn.boundNativeTurn != "" && turn.ownedNativeTurns[turn.boundNativeTurn] {
		seen[turn.boundNativeTurn] = true
		out = append(out, turn.boundNativeTurn)
	}
	for _, tid := range turn.ownedTurnOrder {
		if tid != "" && turn.ownedNativeTurns[tid] && !seen[tid] {
			seen[tid] = true
			out = append(out, tid)
		}
	}
	var extra []string
	for tid := range turn.ownedNativeTurns {
		if tid != "" && !seen[tid] {
			extra = append(extra, tid)
		}
	}
	slices.Sort(extra)
	return append(out, extra...)
}

func observeTurnNumberLocked(turn *kimiActiveTurn, tm map[string]any, requirePresent bool) {
	if tm == nil {
		return
	}
	raw, exists := tm["turn_number"]
	if !exists || raw == nil {
		if requirePresent {
			turn.turnNoPoisoned = true
			turn.nativeTurnNo = nil
		}
		return
	}
	var (
		n  int64
		ok bool
	)
	switch v := raw.(type) {
	case float64:
		n = int64(v)
		ok = float64(n) == v && isJSSafeNonNegativeInt(n)
	case int:
		n = int64(v)
		ok = isJSSafeNonNegativeInt(n)
	case int64:
		n = v
		ok = isJSSafeNonNegativeInt(n)
	case json.Number:
		if parsed, err := v.Int64(); err == nil {
			n = parsed
			ok = isJSSafeNonNegativeInt(n)
		}
	}
	if !ok {
		// P1-3: Poison the cached fork boundary on any invalid turn_number
		// (negative, >= 2^53, non-integer, or wrong type) rather than retaining
		// an earlier opener turn_number.
		turn.turnNoPoisoned = true
		turn.nativeTurnNo = nil
		return
	}
	// R9-P1-2: Track per-native-turn indices and enforce strictly increasing indices
	// across distinct owned native turns; duplicate (7/7) or regressing (7/6) live
	// continuations immediately poison the cached boundary.
	if tid, _ := tm["turn_id"].(string); tid != "" {
		if turn.nativeTurnNumbers == nil {
			turn.nativeTurnNumbers = make(map[string]int64)
		}
		if prev, seen := turn.nativeTurnNumbers[tid]; seen && prev != n {
			turn.turnNoPoisoned = true
			turn.nativeTurnNo = nil
			return
		}
		turn.nativeTurnNumbers[tid] = n
	}
	if turn.turnNoPoisoned {
		return
	}
	ordered := orderedOwnedNativeTurnsLocked(turn)
	if len(ordered) > 0 && len(turn.nativeTurnNumbers) > 0 {
		var prev int64 = -1
		hasPrev := false
		for _, ot := range ordered {
			if val, exists := turn.nativeTurnNumbers[ot]; exists {
				if hasPrev && val <= prev {
					turn.turnNoPoisoned = true
					turn.nativeTurnNo = nil
					return
				}
				prev = val
				hasPrev = true
			}
		}
		if hasPrev {
			v := prev
			turn.nativeTurnNo = &v
			return
		}
	}
	turn.nativeTurnNo = &n
}

// checkAndRecordItemTypeLocked enforces canonical native item kind consistency
// per itemID across all snapshots, hydrations, deltas, and terminal frames (R13-P1-5 & R14-P1-4).
// A missing or blank type on any identified item fails closed rather than bypassing validation.
func checkAndRecordItemTypeLocked(turn *kimiActiveTurn, itemID, itype string) bool {
	if itemID == "" {
		return true
	}
	itype = strings.TrimSpace(itype)
	if itype == "" {
		return false
	}
	if turn.nativeItemType == nil {
		turn.nativeItemType = make(map[string]string)
	}
	if prev, exists := turn.nativeItemType[itemID]; exists {
		return prev == itype
	}
	turn.nativeItemType[itemID] = itype
	return true
}

// invalidateItemContentLocked marks any open content stream for itemID as
// rejected so finishWebTurn never publishes stale rejected text as completed (R13-P1-4).
func invalidateItemContentLocked(turn *kimiActiveTurn, itemID string) {
	if turn.itemDone == nil {
		turn.itemDone = make(map[string]bool)
	}
	turn.itemDone[itemID] = true
	if turn.rejectedContent == nil {
		turn.rejectedContent = make(map[string]bool)
	}
	maxSeg := 0
	if turn.contentSeg != nil {
		maxSeg = turn.contentSeg[itemID]
	}
	for seg := 0; seg <= maxSeg; seg++ {
		cid := kimiWebSegmentCID(turn.promptID, itemID, seg)
		if _, open := turn.contentOpen[cid]; !open {
			continue
		}
		if turn.contentDeltaEmitted != nil && turn.contentDeltaEmitted[cid] {
			turn.rejectedContent[cid] = true
			turn.contentText[cid] = ""
		} else {
			delete(turn.contentOpen, cid)
			delete(turn.contentText, cid)
			delete(turn.contentJSONLen, cid)
		}
	}
}

func (p *Proxy) hydrateSnapshotTurn(s *kimiSession, turn *kimiActiveTurn, scope proxysdk.TurnScope, tm map[string]any) {
	p.mu.Lock()
	observeTurnNumberLocked(turn, tm, false)
	p.mu.Unlock()
	items, _ := tm["items"].([]any)
	for _, ri := range items {
		im, _ := ri.(map[string]any)
		if im == nil {
			continue
		}
		itype, _ := im["type"].(string)
		istatus, _ := im["status"].(string)
		itemID, _ := im["item_id"].(string)
		// R13-P1-5 & R14-P1-4: Validate canonical native item kind BEFORE any dispatch,
		// including rejecting missing/blank item types on tracked or identified items.
		if itemID != "" {
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn {
				p.mu.Unlock()
				return
			}
			if !checkAndRecordItemTypeLocked(turn, itemID, itype) {
				invalidateItemContentLocked(turn, itemID)
				p.mu.Unlock()
				p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi snapshot item is missing or changed canonical kind.", false))
				return
			}
			p.mu.Unlock()
		}
		if itype == "assistant_message" || itype == "reasoning" {
			text, _ := im["text"].(string)
			if itemID == "" {
				continue
			}
			cKind := "text"
			if itype == "reasoning" {
				cKind = "reasoning"
			}
			if istatus == "ended" {
				p.deliverBoundWebFrame(s, turn, scope, map[string]any{"type": "item.ended", "item": im})
				p.mu.Lock()
				stopped := turn.finished || s.activeTurn != turn
				p.mu.Unlock()
				if stopped {
					return
				}
				continue
			}
			// R11-P1-1, R12-P1-3 & R13-P1-4: Reconcile running content prefix strictly;
			// invalidate rejected content before failing closed on divergence.
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn {
				p.mu.Unlock()
				return
			}
			if turn.itemDone != nil && turn.itemDone[itemID] {
				invalidateItemContentLocked(turn, itemID)
				p.mu.Unlock()
				p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi running content snapshot diverged from completed item.", false))
				return
			}
			prev := ""
			if turn.itemText != nil {
				prev = turn.itemText[itemID]
			}
			prevKind, hasKind := "", false
			if turn.itemKind != nil {
				prevKind, hasKind = turn.itemKind[itemID]
			}
			if (hasKind && prevKind != cKind) || !strings.HasPrefix(text, prev) {
				invalidateItemContentLocked(turn, itemID)
				p.mu.Unlock()
				p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi content snapshot differs from the delivered prefix.", false))
				return
			}
			delta := text[len(prev):]
			if delta == "" {
				if turn.itemKind == nil {
					turn.itemKind = make(map[string]string)
				}
				if turn.contentOpen == nil {
					turn.contentOpen = make(map[string]string)
				}
				seg := 0
				if turn.contentSeg != nil {
					seg = turn.contentSeg[itemID]
				}
				cid := kimiWebSegmentCID(turn.promptID, itemID, seg)
				turn.itemKind[itemID] = cKind
				turn.contentOpen[cid] = cKind
				p.mu.Unlock()
				continue
			}
			p.mu.Unlock()
			p.appendWebContentDelta(s, turn, scope, itemID, cKind, delta)
			continue
		}
		frameType := "item.started"
		if istatus == "ended" {
			frameType = "item.ended"
		}
		p.deliverBoundWebFrame(s, turn, scope, map[string]any{"type": frameType, "item": im})
		p.mu.Lock()
		stopped := turn.finished || s.activeTurn != turn
		p.mu.Unlock()
		if stopped {
			return
		}
	}
	p.mu.Lock()
	stopped := turn.finished || s.activeTurn != turn
	p.mu.Unlock()
	if stopped {
		return
	}
	if tm["status"] == "ended" {
		tid, _ := tm["turn_id"].(string)
		p.reportWebUsage(turn, scope, tid, "", tm)
		p.recordNativeTurnEnd(turn, tm)
	}
}

// Reconnect snapshots can repeat terminal usage. Prefer per-message counters
// when available and never add the turn aggregate on top of them.
func (p *Proxy) reportWebUsage(turn *kimiActiveTurn, scope proxysdk.TurnScope, tid, message string, frame map[string]any) {
	raw := frame["token_usage"]
	if raw == nil {
		raw = frame["usage"]
	}
	if raw == nil {
		return
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return
	}
	usage := proxysdk.TokenDelta(fields)
	if usage == nil {
		return
	}
	p.mu.Lock()
	if turn.usageReceipts == nil {
		turn.usageReceipts = make(map[string]map[string]bool)
	}
	seen := turn.usageReceipts[tid]
	if turn.finished || !turn.ownedNativeTurns[tid] || seen[message] ||
		seen[""] || (message == "" && len(seen) > 0) {
		p.mu.Unlock()
		return
	}
	if seen == nil {
		seen = make(map[string]bool)
		turn.usageReceipts[tid] = seen
	}
	seen[message] = true
	p.mu.Unlock()
	p.notifier.TurnUsageUpdated(scope, proxysdk.UsageUpdatedData{Conversation: usage})
}

func (p *Proxy) recordNativeTurnEnd(turn *kimiActiveTurn, tm map[string]any) {
	if tm == nil || tm["status"] != "ended" {
		return
	}
	tid, _ := tm["turn_id"].(string)
	outcome, _ := tm["outcome"].(string)
	endReason, _ := tm["end_reason"].(string)
	errObj := tm["error"]

	p.mu.Lock()
	defer p.mu.Unlock()
	observeTurnNumberLocked(turn, tm, true)
	if tid != "" {
		delete(turn.runningNativeTurns, tid)
		for spid, stid := range turn.steerTurns {
			if stid == tid {
				delete(turn.steerTurns, spid)
			}
		}
	}
	if outcome == "failed" && endReason != "max_steps" {
		turn.anyFailure = true
		turn.failureErr = kimiConversationTurnError(errObj, endReason)
	}
	if endReason == "max_steps" {
		turn.anyLimit = true
	}
	turn.hasNativeEnd = true
	turn.lastOutcome = outcome
	turn.lastEndReason = endReason
}

const kimiAuthHint = "Sign in to Kimi Code for this Agent (run `kimi login` with its Kimi home) or fix the provider `api_key` in its config.toml, then retry."

func isKimiAuthCode(code string) bool {
	return strings.HasPrefix(code, "auth.") || code == "provider.auth_error"
}

func boundedErrorText(v any, limit int) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if limit > 0 && len(s) > limit {
		return s[:limit]
	}
	return s
}

// kimiConversationTurnError maps a Kimi 2.7 native turn error payload and
// end_reason into a Gian DomainError (matching conversation-error.ts:19-55).
func kimiConversationTurnError(errObj any, endReason string) *proxysdk.DomainError {
	var (
		message   string
		code      string
		retryable bool
		details   = map[string]any{}
	)
	if em, ok := errObj.(map[string]any); ok {
		message = boundedErrorText(em["message"], 4000)
		code = boundedErrorText(em["code"], 200)
		if code != "" {
			details["nativeCode"] = code
		}
		if name := boundedErrorText(em["name"], 200); name != "" {
			details["nativeName"] = name
		}
		if sc, ok := em["status_code"].(float64); ok && sc == math.Trunc(sc) && sc >= 0 && sc <= 999 {
			details["statusCode"] = int(sc)
		} else if sci, ok := em["status_code"].(int); ok {
			details["statusCode"] = sci
		}
		if rid := boundedErrorText(em["request_id"], 200); rid != "" {
			details["requestId"] = rid
		}
		if r, ok := em["retryable"].(bool); ok {
			retryable = r
		}
	} else if es := boundedErrorText(errObj, 4000); es != "" {
		message = es
	}
	if endReason != "" {
		details["endReason"] = endReason
	}
	if isKimiAuthCode(code) {
		if message == "" {
			message = "Kimi Code is not signed in."
		}
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeAuthRequired, message+" "+kimiAuthHint, false, details)
	}
	if message == "" {
		switch endReason {
		case "filtered":
			message = "The model provider filtered the Kimi response."
		case "blocked":
			message = "A Kimi hook blocked the prompt."
		default:
			message = "Kimi turn failed."
		}
	}
	return proxysdk.NewDomainError(proxysdk.DomainRuntimeError, message, retryable, details)
}

func (p *Proxy) lookupPromptFailure(ctx context.Context, nativeSessionID, promptID string) *proxysdk.DomainError {
	rawPage, err := p.web.Request(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(nativeSessionID)+"/agents/main/turns", map[string]string{"page_size": "5"}, nil, 5*time.Second)
	if err == nil {
		var page struct {
			Turns []map[string]any `json:"turns"`
		}
		if json.Unmarshal(rawPage, &page) == nil {
			for _, cand := range page.Turns {
				items, _ := cand["items"].([]any)
				matched := false
				for _, ri := range items {
					im, _ := ri.(map[string]any)
					if im == nil || im["placement"] != "opener" {
						continue
					}
					if pids, ok := im["prompt_ids"].([]any); ok {
						for _, pid := range pids {
							if s, ok := pid.(string); ok && s == promptID {
								matched = true
								break
							}
						}
					}
					if matched {
						break
					}
				}
				if matched {
					endReason, _ := cand["end_reason"].(string)
					if cand["error"] != nil || endReason != "" {
						return kimiConversationTurnError(cand["error"], endReason)
					}
				}
			}
		}
	}
	return proxysdk.NewDomainError(
		proxysdk.DomainRuntimeError,
		"Kimi rejected the submitted prompt (native status `failed`).",
		true,
		map[string]any{"nativeStatus": "failed"},
	)
}

func hasRespondingInteractionLocked(turn *kimiActiveTurn) bool {
	for _, pi := range turn.interactions {
		if pi.responding {
			return true
		}
	}
	return false
}

func (p *Proxy) maybeSettleWebTurn(s *kimiSession, turn *kimiActiveTurn) {
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished || turn.resyncing || !turn.hasNativeEnd ||
		len(turn.runningNativeTurns) > 0 || len(turn.steerTurns) > 0 ||
		hasRespondingInteractionLocked(turn) {
		p.mu.Unlock()
		return
	}
	anyFailure := turn.anyFailure
	failureErr := turn.failureErr
	anyLimit := turn.anyLimit
	interrupted := turn.interrupted
	outcome := turn.lastOutcome
	endReason := turn.lastEndReason
	p.mu.Unlock()

	if anyFailure {
		if failureErr == nil {
			failureErr = kimiConversationTurnError(nil, endReason)
		}
		p.finishWebTurn(s, turn, "", failureErr)
		return
	}
	stopReason := "completed"
	switch {
	case anyLimit || endReason == "max_steps":
		stopReason = "limit_reached"
	case interrupted || outcome == "interrupted" || endReason == "cancelled" || endReason == "aborted":
		stopReason = "interrupted"
	case endReason == "blocked":
		stopReason = "other"
	case outcome == "completed":
		stopReason = "completed"
	default:
		stopReason = "other"
	}
	p.finishWebTurn(s, turn, stopReason, nil)
}

func (p *Proxy) deliverBoundWebFrame(s *kimiSession, turn *kimiActiveTurn, scope proxysdk.TurnScope, frame map[string]any) {
	ft, _ := frame["type"].(string)
	switch ft {
	case "turn.started":
		if tm, ok := frame["turn"].(map[string]any); ok {
			tid, _ := tm["turn_id"].(string)
			p.mu.Lock()
			if tid != "" {
				turn.runningNativeTurns[tid] = true
			}
			turn.hasNativeEnd = false
			observeTurnNumberLocked(turn, tm, false)
			p.mu.Unlock()
		}

	case "item.started":
		im, _ := frame["item"].(map[string]any)
		if im == nil {
			return
		}
		itype, _ := im["type"].(string)
		itemID, _ := im["item_id"].(string)
		if itemID == "" {
			return
		}
		// R13-P1-5: Validate canonical native item kind BEFORE any dispatch.
		p.mu.Lock()
		if turn.finished || s.activeTurn != turn {
			p.mu.Unlock()
			return
		}
		if !checkAndRecordItemTypeLocked(turn, itemID, itype) {
			invalidateItemContentLocked(turn, itemID)
			p.mu.Unlock()
			p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi item changed canonical kind.", false))
			return
		}
		p.mu.Unlock()
		switch itype {
		case "assistant_message", "reasoning":
			cKind := "text"
			if itype == "reasoning" {
				cKind = "reasoning"
			}
			text, _ := im["text"].(string)
			p.mu.Lock()
			if turn.finished || (turn.itemDone != nil && turn.itemDone[itemID]) {
				p.mu.Unlock()
				return
			}
			if turn.itemKind == nil {
				turn.itemKind = make(map[string]string)
			}
			if turn.contentOpen == nil {
				turn.contentOpen = make(map[string]string)
			}
			seg := 0
			if turn.contentSeg != nil {
				seg = turn.contentSeg[itemID]
			}
			cid := kimiWebSegmentCID(turn.promptID, itemID, seg)
			turn.itemKind[itemID] = cKind
			turn.contentOpen[cid] = cKind
			p.mu.Unlock()
			if text != "" {
				p.appendWebContentDelta(s, turn, scope, itemID, cKind, text)
			}
		case "tool_call":
			cloned := cloneMap(im)
			name, _ := cloned["name"].(string)
			if strings.TrimSpace(name) == "" {
				cloned["name"] = "Tool"
			}
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn {
				p.mu.Unlock()
				return
			}
			if turn.toolWireIDs == nil {
				turn.toolWireIDs = make(map[string]string)
			}
			wireID := turn.toolWireIDs[itemID]
			if wireID == "" {
				wireID = kimiWebToolWireID(turn.promptID, itemID)
			}
			act, ok := projectKimiToolItem(wireID, cloned)
			turn.toolItems[itemID] = cloned
			if ok {
				turn.toolWireIDs[itemID] = act.ActivityID
				if act.Status == "running" {
					turn.activityOpen[act.ActivityID] = act.Title
				} else {
					delete(turn.activityOpen, act.ActivityID)
				}
			}
			p.mu.Unlock()
			p.associateOwnedToolAndFlush(s, turn, scope, itemID, cloned)
			if ok {
				p.notifier.ActivityUpdated(scope, act)
			}
		}

	case "item.delta":
		itemID, _ := frame["item_id"].(string)
		field, _ := frame["field"].(string)
		delta, _ := frame["delta"].(string)
		if itemID == "" || delta == "" {
			return
		}
		if field == "text" {
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn {
				p.mu.Unlock()
				return
			}
			if turn.nativeItemType != nil {
				if nt, hasNT := turn.nativeItemType[itemID]; hasNT && nt != "assistant_message" && nt != "reasoning" {
					invalidateItemContentLocked(turn, itemID)
					p.mu.Unlock()
					p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi text delta targeted a non-content item.", false))
					return
				}
			}
			if turn.itemDone != nil && turn.itemDone[itemID] {
				p.mu.Unlock()
				return
			}
			cKind, ok := "", false
			if turn.itemKind != nil {
				cKind, ok = turn.itemKind[itemID]
			}
			if !ok {
				baseCID := kimiWebSegmentCID(turn.promptID, itemID, 0)
				cKind, ok = turn.contentOpen[baseCID]
			}
			p.mu.Unlock()
			if !ok {
				return
			}
			p.appendWebContentDelta(s, turn, scope, itemID, cKind, delta)
			return
		}
		if field == "input_text" || field == "output" {
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn {
				p.mu.Unlock()
				return
			}
			if turn.nativeItemType != nil {
				if nt, hasNT := turn.nativeItemType[itemID]; hasNT && nt != "tool_call" {
					invalidateItemContentLocked(turn, itemID)
					p.mu.Unlock()
					p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi tool delta targeted a non-tool item.", false))
					return
				}
			}
			item := turn.toolItems[itemID]
			if item == nil {
				p.mu.Unlock()
				return
			}
			wireID := ""
			if turn.toolWireIDs != nil {
				wireID = turn.toolWireIDs[itemID]
			}
			if wireID == "" {
				wireID = kimiWebToolWireID(turn.promptID, itemID)
			}
			prev, _ := item[field].(string)
			item[field] = prev + delta
			snap := cloneMap(item)
			p.mu.Unlock()
			p.emitToolItemActivity(scope, wireID, snap)
		}

	case "item.updated":
		itemID, _ := frame["item_id"].(string)
		setMap, _ := frame["set"].(map[string]any)
		if itemID == "" || setMap == nil {
			return
		}
		p.mu.Lock()
		item := turn.toolItems[itemID]
		if item == nil {
			p.mu.Unlock()
			return
		}
		wireID := ""
		if turn.toolWireIDs != nil {
			wireID = turn.toolWireIDs[itemID]
		}
		if wireID == "" {
			wireID = kimiWebToolWireID(turn.promptID, itemID)
		}
		for k, v := range setMap {
			if k == "item_id" || k == "type" {
				continue
			}
			item[k] = v
		}
		snap := cloneMap(item)
		p.mu.Unlock()
		p.associateOwnedToolAndFlush(s, turn, scope, itemID, snap)
		p.emitToolItemActivity(scope, wireID, snap)

	case "item.ended":
		im, _ := frame["item"].(map[string]any)
		if im == nil {
			return
		}
		itype, _ := im["type"].(string)
		itemID, _ := im["item_id"].(string)
		if itemID == "" {
			return
		}
		// R13-P1-5: Validate canonical native item kind BEFORE any dispatch (including tool_call).
		p.mu.Lock()
		if turn.finished || s.activeTurn != turn {
			p.mu.Unlock()
			return
		}
		if !checkAndRecordItemTypeLocked(turn, itemID, itype) {
			if turn.interrupted || turn.interruptPending {
				// Live `kimi web` compacts and re-indexes partial items during :abort
				// (e.g., dropping reasoning at :0 and emitting the truncated
				// assistant_message at :0 followed by item.removed at :1).
				// Ignore the re-indexed terminal item so turn.ended settles cleanly
				// with stopReason="interrupted" instead of failing with RUNTIME_ERROR.
				p.mu.Unlock()
				return
			}
			invalidateItemContentLocked(turn, itemID)
			p.mu.Unlock()
			p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi terminal item changed canonical kind.", false))
			return
		}
		p.mu.Unlock()
		switch itype {
		case "assistant_message", "reasoning":
			cKind := "text"
			if itype == "reasoning" {
				cKind = "reasoning"
			}
			text, _ := im["text"].(string)
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn {
				p.mu.Unlock()
				return
			}
			prev := ""
			if turn.itemText != nil {
				prev = turn.itemText[itemID]
			}
			prevKind, hasKind := "", false
			if turn.itemKind != nil {
				prevKind, hasKind = turn.itemKind[itemID]
			}
			if turn.itemDone != nil && turn.itemDone[itemID] {
				if (hasKind && prevKind != cKind) || text != prev {
					invalidateItemContentLocked(turn, itemID)
					p.mu.Unlock()
					p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi terminal content differs from the completed item.", false))
					return
				}
				p.mu.Unlock()
				return
			}
			// R12-P1-3 & R13-P1-4: Fail closed and invalidate rejected content when
			// authoritative terminal text or kind diverges from the streamed prefix.
			if (hasKind && prevKind != cKind) || (prev != "" && !strings.HasPrefix(text, prev)) {
				if turn.interrupted || turn.interruptPending {
					p.mu.Unlock()
					return
				}
				invalidateItemContentLocked(turn, itemID)
				p.mu.Unlock()
				p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("Kimi terminal content differs from the streamed prefix.", false))
				return
			}
			rem := text[len(prev):]
			p.mu.Unlock()
			if rem != "" {
				p.appendWebContentDelta(s, turn, scope, itemID, cKind, rem)
			}
			p.mu.Lock()
			if turn.finished || s.activeTurn != turn || (turn.itemDone != nil && turn.itemDone[itemID]) {
				p.mu.Unlock()
				return
			}
			if turn.itemDone == nil {
				turn.itemDone = make(map[string]bool)
			}
			if turn.itemKind == nil {
				turn.itemKind = make(map[string]string)
			}
			turn.itemKind[itemID] = cKind
			turn.itemDone[itemID] = true
			seg := 0
			if turn.contentSeg != nil {
				seg = turn.contentSeg[itemID]
			}
			cid := kimiWebSegmentCID(turn.promptID, itemID, seg)
			_, stillOpen := turn.contentOpen[cid]
			segText := turn.contentText[cid]
			delete(turn.contentOpen, cid)
			delete(turn.contentText, cid)
			delete(turn.contentJSONLen, cid)
			if turn.contentItemByCID != nil {
				delete(turn.contentItemByCID, cid)
			}
			if turn.contentDone == nil {
				turn.contentDone = make(map[string]bool)
			}
			alreadyDone := turn.contentDone[cid]
			turn.contentDone[cid] = true
			p.mu.Unlock()
			if stillOpen || (seg == 0 && !alreadyDone) {
				p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
					ContentID: cid, Kind: cKind, Format: kimiContentFormat(cKind), Content: segText,
				})
			}
		case "tool_call":
			cloned := cloneMap(im)
			p.mu.Lock()
			wireID := ""
			if turn.toolWireIDs != nil {
				wireID = turn.toolWireIDs[itemID]
			}
			if wireID == "" {
				wireID = kimiWebToolWireID(turn.promptID, itemID)
			}
			if name, _ := cloned["name"].(string); strings.TrimSpace(name) == "" {
				if prevTitle := turn.activityOpen[wireID]; strings.TrimSpace(prevTitle) != "" {
					cloned["name"] = prevTitle
				} else {
					cloned["name"] = "Tool"
				}
			}
			if _, hasStatus := cloned["status"]; !hasStatus {
				cloned["status"] = "ended"
			}
			act, ok := projectKimiToolItem(wireID, cloned)
			turn.toolItems[itemID] = cloned
			delete(turn.activityOpen, wireID)
			if ok {
				delete(turn.activityOpen, act.ActivityID)
			}
			delete(turn.toolWireIDs, itemID)
			p.mu.Unlock()
			p.associateOwnedToolAndFlush(s, turn, scope, itemID, cloned)
			if ok {
				p.notifier.ActivityUpdated(scope, act)
				if act.Status == "succeeded" {
					if diffText, truncated := extractKimiWebToolDiff(cloned); diffText != "" {
						p.notifier.DiffUpdated(scope, proxysdk.DiffUpdatedData{
							DiffID:    eventorder.EncodeDisjointWireID("kimi-diff", kimiWebActivityID("kimi", turn.promptID, itemID)),
							Diff:      diffText,
							Truncated: truncated,
						})
					}
				}
			}
		case "notification", "system":
			if act, ok := projectKimiNoticeItem(turn.promptID, im); ok {
				p.notifier.ActivityUpdated(scope, act)
			}
		}

	case "turn.ended":
		tm, _ := frame["turn"].(map[string]any)
		if tm == nil || tm["status"] != "ended" {
			return
		}
		tid, _ := tm["turn_id"].(string)
		p.reportWebUsage(turn, scope, tid, "", tm)
		p.recordNativeTurnEnd(turn, tm)
		p.maybeSettleWebTurn(s, turn)
	}
}

// kimiWebSegmentCID encodes (promptID, itemID, seg) injectively using
// length-prefixed/tagged components so no native itemID (e.g. "reply:2") can
// ever collide with a generated segment ID (R12-P1-2).
func kimiWebSegmentCID(promptID, itemID string, seg int) string {
	if seg < 0 {
		seg = 0
	}
	return fmt.Sprintf("kimi:v2:%s|%s|%d", eventorder.EncodeInjectiveIDPart(promptID), eventorder.EncodeInjectiveIDPart(itemID), seg+1)
}

func kimiWebActivityID(prefix, promptID, itemID string) string {
	return fmt.Sprintf("%s:v2:%s|%s", prefix, eventorder.EncodeInjectiveIDPart(promptID), eventorder.EncodeInjectiveIDPart(itemID))
}

// kimiWebToolWireID returns the single canonical disjoint wire activityId used
// consistently across tool open, updates, explicit end, replay, and terminal cleanup (R14-P1-1).
func kimiWebToolWireID(promptID, itemID string) string {
	return eventorder.EncodeDisjointWireID("kimi-act", kimiWebActivityID("kimi", promptID, itemID))
}

// appendWebContentDelta splits rawDelta and rotates segment content IDs under
// eventorder.MaxContentFrameJSONBytes so no Kimi Web item.started, item.delta, running
// snapshot hydration, or content.completed frame can ever exceed 16 MiB.
func (p *Proxy) appendWebContentDelta(s *kimiSession, turn *kimiActiveTurn, scope proxysdk.TurnScope, itemID, cKind, rawDelta string) {
	if rawDelta == "" {
		return
	}
	for _, chunk := range eventorder.SplitContentForFrameBudget(rawDelta, eventorder.MaxContentFrameJSONBytes) {
		chunkJSON := eventorder.JsonEncodedStringLen(chunk)
		var (
			closeCID  string
			closeText string
			emitCID   string
		)
		p.mu.Lock()
		if turn.finished || (turn.itemDone != nil && turn.itemDone[itemID]) {
			p.mu.Unlock()
			return
		}
		if turn.contentOpen == nil {
			turn.contentOpen = make(map[string]string)
		}
		if turn.contentText == nil {
			turn.contentText = make(map[string]string)
		}
		if turn.contentJSONLen == nil {
			turn.contentJSONLen = make(map[string]int)
		}
		if turn.contentSeg == nil {
			turn.contentSeg = make(map[string]int)
		}
		if turn.itemKind == nil {
			turn.itemKind = make(map[string]string)
		}
		if turn.itemText == nil {
			turn.itemText = make(map[string]string)
		}
		seg := turn.contentSeg[itemID]
		cid := kimiWebSegmentCID(turn.promptID, itemID, seg)
		curJSON := turn.contentJSONLen[cid]
		if curJSON > 0 && curJSON+chunkJSON-2 > eventorder.MaxContentFrameJSONBytes {
			closeCID = cid
			closeText = turn.contentText[cid]
			delete(turn.contentOpen, cid)
			delete(turn.contentText, cid)
			delete(turn.contentJSONLen, cid)
			seg++
			turn.contentSeg[itemID] = seg
			cid = kimiWebSegmentCID(turn.promptID, itemID, seg)
			curJSON = 0
		}
		if turn.contentDeltaEmitted == nil {
			turn.contentDeltaEmitted = make(map[string]bool)
		}
		if turn.contentItemByCID == nil {
			turn.contentItemByCID = make(map[string]string)
		}
		turn.itemKind[itemID] = cKind
		turn.itemText[itemID] += chunk
		turn.contentOpen[cid] = cKind
		turn.contentText[cid] += chunk
		turn.contentItemByCID[cid] = itemID
		turn.contentDeltaEmitted[cid] = true
		if curJSON == 0 {
			turn.contentJSONLen[cid] = chunkJSON
		} else {
			turn.contentJSONLen[cid] = curJSON + chunkJSON - 2
		}
		emitCID = cid
		p.mu.Unlock()

		if closeCID != "" {
			p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
				ContentID: closeCID, Kind: cKind, Format: kimiContentFormat(cKind), Content: closeText,
			})
		}
		p.notifier.ContentDelta(scope, proxysdk.ContentDeltaData{
			ContentID: emitCID, Kind: cKind, Format: kimiContentFormat(cKind), Delta: chunk,
		})
	}
}

func (p *Proxy) emitToolItemActivity(scope proxysdk.TurnScope, actID string, item map[string]any) {
	act, ok := projectKimiToolItem(actID, item)
	if !ok {
		return
	}
	p.notifier.ActivityUpdated(scope, act)
}

func projectKimiToolItem(wireActID string, item map[string]any) (proxysdk.ActivityUpdatedData, bool) {
	name, _ := item["name"].(string)
	if name == "" {
		return proxysdk.ActivityUpdatedData{}, false
	}
	// R12-P1-1 & R14-P1-1: Bound upstream tool metadata well below the 16 MiB wire
	// frame limit and preserve the exact caller-tracked wireActID without re-encoding.
	safeName := eventorder.BoundWireString(name, eventorder.MaxWireLabelBytes)
	if strings.TrimSpace(safeName) == "" {
		safeName = "Tool"
	}
	safeActID := wireActID
	status := "running"
	if item["status"] == "ended" {
		switch item["outcome"] {
		case "completed":
			status = "succeeded"
		case "failed":
			status = "failed"
		case "interrupted":
			status = "cancelled"
		default:
			status = "failed"
		}
	}
	presData := map[string]any{"name": safeName}
	if in, ok := item["input"]; ok && in != nil {
		presData["input"] = proxysdk.RedactToolValue(in)
	} else if inText, ok := item["input_text"].(string); ok && inText != "" {
		presData["input"] = proxysdk.RedactToolText(inText)
	}
	if out, ok := item["output"]; ok && out != nil {
		presData["output"] = proxysdk.RedactToolValue(out)
	}
	if errStr, ok := item["error"].(string); ok && errStr != "" {
		presData["error"] = proxysdk.RedactToolText(errStr)
	}
	return proxysdk.ActivityUpdatedData{
		ActivityID: safeActID,
		Kind:       "tool:" + safeName,
		Title:      safeName,
		Status:     status,
		Presentation: proxysdk.ActivityPresentation{
			Type: "tool",
			Data: proxysdk.BoundPresentationData("tool", presData, proxysdk.MaxActivityJSONBytes),
		},
	}, true
}

func projectKimiNoticeItem(promptID string, item map[string]any) (proxysdk.ActivityUpdatedData, bool) {
	itemID, _ := item["item_id"].(string)
	if itemID == "" {
		return proxysdk.ActivityUpdatedData{}, false
	}
	switch item["type"] {
	case "system":
		kind, _ := item["kind"].(string)
		safeKind := eventorder.BoundWireString(kind, eventorder.MaxWireLabelBytes)
		title := "Conversation fork"
		msg := "Kimi recorded a conversation fork boundary."
		if kind == "compaction" {
			title = "Context compaction"
			if sum, ok := item["summary"].(string); ok && sum != "" {
				msg = sum
			} else {
				msg = "Kimi compacted the conversation context."
			}
		}
		return proxysdk.ActivityUpdatedData{
			ActivityID: kimiWebActivityID("system", promptID, itemID),
			Kind:       "kimi:" + safeKind,
			Title:      title,
			Status:     "succeeded",
			Presentation: proxysdk.ActivityPresentation{
				Type: "notice",
				Data: proxysdk.BoundPresentationData("notice", map[string]any{"message": msg}, proxysdk.MaxActivityJSONBytes),
			},
		}, true
	case "notification":
		title, _ := item["title"].(string)
		body, _ := item["body"].(string)
		if title == "" {
			return proxysdk.ActivityUpdatedData{}, false
		}
		safeTitle := eventorder.BoundWireString(title, eventorder.MaxWireLabelBytes)
		st := "succeeded"
		if item["severity"] == "error" {
			st = "failed"
		}
		return proxysdk.ActivityUpdatedData{
			ActivityID: kimiWebActivityID("notice", promptID, itemID),
			Kind:       "kimi:notification",
			Title:      safeTitle,
			Status:     st,
			Presentation: proxysdk.ActivityPresentation{
				Type: "notice",
				Data: proxysdk.BoundPresentationData("notice", map[string]any{"message": body}, proxysdk.MaxActivityJSONBytes),
			},
		}, true
	}
	return proxysdk.ActivityUpdatedData{}, false
}

func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func extractStringSlice(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func matchSteerIDs(vals []string, steers map[string]string) []string {
	var out []string
	for _, v := range vals {
		if _, ok := steers[v]; ok {
			out = append(out, v)
		}
	}
	return out
}

func kimiItemsHasPrompt(items []any, promptID string) bool {
	for _, ri := range items {
		im, _ := ri.(map[string]any)
		if im != nil && im["type"] == "user_message" && im["placement"] == "opener" {
			if slices.Contains(extractStringSlice(im["prompt_ids"]), promptID) {
				return true
			}
		}
	}
	return false
}

func kimiItemsMatchingSteers(items []any, steers map[string]string) []string {
	if len(steers) == 0 {
		return nil
	}
	var matched []string
	for _, ri := range items {
		im, _ := ri.(map[string]any)
		if im != nil && im["type"] == "user_message" {
			matched = append(matched, matchSteerIDs(extractStringSlice(im["prompt_ids"]), steers)...)
		}
	}
	return matched
}

type kimiTurnGroup struct {
	promptID string
	turns    []kimiNativeTurn
}

// groupKimiConversationTurns matches shipping TS `groupConversationTurns`
// (packages/proxies/kimi-proxy/src/runtime/conversation-replay.ts:32-68):
//   - An opener's single prompt_ids[0] names the group (rejects !=1 or non-string entries).
//   - Background-task continuations join ONLY the immediately preceding group that owns task_id.
//   - System-only turns (`kind == "system"` and every item `type == "system"`) stand alone.
//   - Duplicate task ownership across distinct groups is rejected as ambiguous.
//   - Top-level `turn.prompt_id` is never used to override opener attribution.
func groupKimiConversationTurns(turns []kimiNativeTurn) ([]kimiTurnGroup, error) {
	var groups []kimiTurnGroup
	owners := make(map[string]int)

	for _, t := range turns {
		// P2-2: Require non-empty turn_id, started_at, and items matching TS conversation-replay.ts:36.
		if t.TurnID == "" || strings.TrimSpace(t.StartedAt) == "" || t.Items == nil {
			return nil, errors.New("invalid Kimi conversation history turn")
		}
		var opener map[string]any
		openerCount := 0
		for _, it := range t.Items {
			if it["type"] == "user_message" && it["placement"] == "opener" {
				opener = it
				openerCount++
			}
		}
		if openerCount > 1 {
			return nil, errors.New("Kimi history turn has multiple openers")
		}

		var idx int
		if opener != nil {
			rawPIDs, ok := opener["prompt_ids"].([]any)
			if !ok || len(rawPIDs) != 1 {
				return nil, errors.New("Kimi history cannot faithfully identify this native turn")
			}
			pid, ok := rawPIDs[0].(string)
			if !ok || pid == "" {
				return nil, errors.New("Kimi history cannot faithfully identify this native turn")
			}
			idx = len(groups)
			groups = append(groups, kimiTurnGroup{promptID: pid})
		} else {
			taskID := kimiTurnBackgroundNotificationTaskID(t)
			owner, hasOwner := -1, false
			if taskID != "" {
				owner, hasOwner = owners[taskID]
			}
			if hasOwner && owner == len(groups)-1 {
				idx = owner
			} else if t.Kind == "system" && kimiTurnAllItemsSystem(t) {
				idx = len(groups)
				groups = append(groups, kimiTurnGroup{promptID: t.TurnID})
			} else {
				return nil, errors.New("Kimi history cannot faithfully attribute this continuation")
			}
		}

		groups[idx].turns = append(groups[idx].turns, t)

		for _, it := range t.Items {
			if it["type"] != "tool_call" {
				continue
			}
			var taskIDs []string
			if tid, ok := it["task_id"].(string); ok && tid != "" {
				taskIDs = append(taskIDs, tid)
			}
			if refs, ok := it["agent_refs"].([]any); ok {
				for _, rr := range refs {
					if rm, ok := rr.(map[string]any); ok {
						if tid, ok := rm["task_id"].(string); ok && tid != "" {
							taskIDs = append(taskIDs, tid)
						}
					}
				}
			}
			for _, tid := range taskIDs {
				if prior, exists := owners[tid]; exists && prior != idx {
					return nil, errors.New("Kimi history task ownership is ambiguous")
				}
				owners[tid] = idx
			}
		}
	}
	return groups, nil
}

func kimiTurnAllItemsSystem(t kimiNativeTurn) bool {
	for _, it := range t.Items {
		if it["type"] != "system" {
			return false
		}
	}
	return true
}

func kimiTurnBackgroundNotificationTaskID(t kimiNativeTurn) string {
	for _, it := range t.Items {
		if it["type"] != "notification" {
			continue
		}
		tid, _ := it["task_id"].(string)
		src, _ := it["source"].(map[string]any)
		if tid != "" && src != nil && src["kind"] == "background_task" && src["id"] == tid {
			return tid
		}
	}
	return ""
}

func (p *Proxy) onWebDown() {
	p.mu.Lock()
	sessions := make([]*kimiSession, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.Unlock()

	for _, s := range sessions {
		p.mu.Lock()
		turn := s.activeTurn
		if turn == nil || turn.finished {
			p.mu.Unlock()
			continue
		}
		// P1-4: Never emit turn.failed before turn.started has been emitted.
		if !turn.startedEmitted {
			if turn.admitting {
				turn.downAfterStart = true
			} else {
				turn.finished = true
				turn.abortReason = "The Kimi server exited while the turn was being admitted."
				s.activeTurn = nil
				s.state = "idle"
				s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			p.mu.Unlock()
			continue
		}
		p.mu.Unlock()
		p.finishWebTurn(s, turn, "", proxysdk.ErrRuntimeError("The Kimi server exited while the turn was running.", true))
	}
}

// finishWebTurn enforces lifecycle conformance: open content streams AND
// running activity items are closed BEFORE emitting turn.completed or turn.failed.
func (p *Proxy) finishWebTurn(s *kimiSession, turn *kimiActiveTurn, stopReason string, domErr *proxysdk.DomainError) {
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	if s.muted {
		turn.finished = true
		s.activeTurn = nil
		for _, pi := range turn.interactions {
			pi.resolved = true
		}
		p.mu.Unlock()
		return
	}
	turn.finished = true
	s.activeTurn = nil
	p.beginWebTerminalPubLocked(s)
	s.state = "idle"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if domErr == nil {
		ownedIDs := orderedOwnedNativeTurnsLocked(turn)
		// R9-P1-2: Validate every owned native turn has a strictly increasing index
		// before populating the cached boundary.
		if !turn.turnNoPoisoned && len(ownedIDs) > 1 {
			var prev int64 = -1
			for i, tid := range ownedIDs {
				val, ok := turn.nativeTurnNumbers[tid]
				if !ok || !isJSSafeNonNegativeInt(val) || (i > 0 && val <= prev) {
					turn.turnNoPoisoned = true
					turn.nativeTurnNo = nil
					break
				}
				prev = val
			}
			if !turn.turnNoPoisoned && isJSSafeNonNegativeInt(prev) {
				v := prev
				turn.nativeTurnNo = &v
			}
		}
		var turnNo *int64
		if !turn.turnNoPoisoned {
			turnNo = turn.nativeTurnNo
		}
		rec := kimiCompletedTurn{
			turnID:             turn.turnID,
			promptID:           turn.promptID,
			nativeTurnNo:       turnNo,
			boundaryPoisoned:   turn.turnNoPoisoned,
			ownedNativeTurnIDs: ownedIDs,
		}
		s.completedTurns = append(s.completedTurns, rec)
		s.lastCompleted = &rec
	}
	openContent := turn.contentOpen
	openText := turn.contentText
	deltaEmitted := turn.contentDeltaEmitted
	rejectedContent := turn.rejectedContent
	openAct := turn.activityOpen
	openSubagents := turn.subagentOpen
	var unresolvedInteractions []string
	for id, pi := range turn.interactions {
		if !pi.resolved {
			pi.resolved = true
			unresolvedInteractions = append(unresolvedInteractions, id)
		}
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
	avail := p.webAvailableActionsLocked(s)
	p.mu.Unlock()
	defer p.endWebTerminalPub(s)

	for _, id := range unresolvedInteractions {
		outcome := "cancelled"
		if domErr != nil {
			outcome = "runtime_ended"
		}
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: id,
			Outcome:       outcome,
		})
	}

	// Close all open content streams first (bounded per frame budget).
	for cid, kind := range openContent {
		if !deltaEmitted[cid] {
			// Stream never emitted content.delta on the wire; nothing to close.
			continue
		}
		if rejectedContent[cid] {
			// R13-P1-4: Close the wire stream to satisfy HostProtocolValidator's
			// no-open-content-streams rule WITHOUT reasserting rejected/stale text.
			p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
				ContentID: cid, Kind: kind, Format: kimiContentFormat(kind),
			})
			continue
		}
		for idx, segText := range eventorder.SplitContentForFrameBudget(openText[cid], eventorder.MaxContentFrameJSONBytes) {
			segCID := cid
			if idx > 0 {
				segCID = fmt.Sprintf("kimi:v2:term:%s|%d", eventorder.EncodeInjectiveIDPart(cid), idx+1)
			}
			p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
				ContentID: segCID, Kind: kind, Format: kimiContentFormat(kind), Content: segText,
			})
		}
	}
	// Close all still-running activities before terminal event.
	actTermStatus := "cancelled"
	if domErr != nil {
		actTermStatus = "failed"
	}
	for aid, title := range openAct {
		safeTitle := eventorder.BoundWireString(title, eventorder.MaxWireLabelBytes)
		if strings.TrimSpace(safeTitle) == "" {
			safeTitle = "Tool"
		}
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID:   aid,
			Kind:         "tool",
			Title:        safeTitle,
			Status:       actTermStatus,
			Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{"name": safeTitle}},
		})
	}
	for aid, title := range openSubagents {
		safeTitle := eventorder.BoundWireString(title, eventorder.MaxWireLabelBytes)
		if strings.TrimSpace(safeTitle) == "" {
			safeTitle = "Subagent"
		}
		agentState := "failed"
		if actTermStatus == "cancelled" {
			agentState = "cancelled"
		}
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID:   aid,
			Kind:         "agent",
			Title:        safeTitle,
			Status:       actTermStatus,
			Presentation: proxysdk.ActivityPresentation{Type: "agent", Data: map[string]any{"state": agentState}},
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
		State:            "idle",
		AvailableActions: avail,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	})
	p.orderedSink.WaitPublished(s.streamID)
}

func (p *Proxy) requireOrdinaryStream(sessionID, streamID string) (*kimiSession, error) {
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

func (p *Proxy) requireAnyStream(sessionID, streamID string) (*kimiSession, error) {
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

func (p *Proxy) webAvailableActionsLocked(s *kimiSession) map[string]proxysdk.AvailableAction {
	busy := s.activeTurn != nil && !s.activeTurn.finished
	ready := !busy && s.state != "stale" && s.lastCompleted != nil
	var gate proxysdk.AvailableAction
	if ready {
		gate = proxysdk.AvailableAction{Enabled: true}
	} else {
		reason := "No completed turn is available to fork from."
		if busy {
			reason = "Wait for the active turn to finish."
		}
		gate = proxysdk.AvailableAction{Enabled: false, Reason: reason}
	}
	return map[string]proxysdk.AvailableAction{
		"sidechat.create":     gate,
		"session.fork":        gate,
		"session.fork.atTurn": gate,
	}
}

func (p *Proxy) serializeSessionLocked(s *kimiSession) proxysdk.Session {
	return proxysdk.Session{
		ID:               s.id,
		NativeSession:    &proxysdk.NativeSessionID{ID: s.nativeSessionID},
		StreamID:         s.streamID,
		State:            s.state,
		SessionConfig:    proxysdk.ConfigMap{},
		AvailableActions: p.webAvailableActionsLocked(s),
		LastError:        s.lastError,
		CreatedAt:        s.createdAt,
		UpdatedAt:        s.updatedAt,
	}
}

func (p *Proxy) serializeSidechatLocked(s *kimiSession) proxysdk.SideChatSnapshot {
	return proxysdk.SideChatSnapshot{
		ID:              s.id,
		ParentSessionID: s.parentSessionID,
		StreamID:        s.streamID,
		State:           s.state,
		ResumeRef:       proxysdk.ResumeRef{ID: s.resumeRef},
		Anchor:          s.anchor,
		SessionConfig:   proxysdk.ConfigMap{},
		LastError:       s.lastError,
		CreatedAt:       s.createdAt,
		UpdatedAt:       s.updatedAt,
	}
}

type kimiInputItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Path     string `json:"path,omitempty"`
	Name     string `json:"name,omitempty"`
	Mime     string `json:"mime,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Size     *int64 `json:"size,omitempty"`
	Args     string `json:"args,omitempty"`
}

func requireKimiLocalPath(item kimiInputItem) (string, error) {
	if item.Path == "" {
		return "", &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("%s.path must be a non-empty string.", item.Type)}
	}
	slashPath := filepath.ToSlash(item.Path)
	if !filepath.IsAbs(item.Path) || slices.Contains(strings.Split(slashPath, "/"), "..") {
		return "", &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("%s.path must be a direct absolute path.", item.Type)}
	}
	info, err := os.Stat(item.Path)
	if err != nil || !info.Mode().IsRegular() {
		return "", &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("%s file is not readable on the Host: %s", item.Type, item.Path)}
	}
	return item.Path, nil
}

func kimiInputMime(item kimiInputItem) string {
	mime := item.Mime
	if mime == "" {
		mime = item.MimeType
	}
	if strings.Contains(mime, "/") {
		return mime
	}
	return ""
}

func buildKimiWebPromptParts(input []kimiInputItem) ([]map[string]any, []map[string]any, error) {
	if len(input) == 0 {
		return nil, nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "input must be a non-empty array."}
	}
	var parts []map[string]any
	var skills []map[string]any
	for _, item := range input {
		switch item.Type {
		case "text":
			if item.Text == "" {
				return nil, nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "text input requires a non-empty text field."}
			}
			parts = append(parts, map[string]any{"type": "text", "text": item.Text})
		case "localImage":
			p, err := requireKimiLocalPath(item)
			if err != nil {
				return nil, nil, err
			}
			part := map[string]any{
				"type": "image",
				"source": map[string]any{
					"kind": "path",
					"path": p,
				},
			}
			if item.Name != "" {
				part["name"] = item.Name
			}
			parts = append(parts, part)
		case "localFile":
			p, err := requireKimiLocalPath(item)
			if err != nil {
				return nil, nil, err
			}
			part := map[string]any{
				"type": "file",
				"path": p,
			}
			if item.Name != "" {
				part["name"] = item.Name
			}
			if mt := kimiInputMime(item); mt != "" {
				part["media_type"] = mt
			}
			parts = append(parts, part)
		case "skill":
			if item.Name == "" {
				return nil, nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "skill requires name."}
			}
			skillObj := map[string]any{"name": item.Name}
			if item.Path != "" {
				skillObj["path"] = item.Path
			}
			if item.Args != "" {
				skillObj["args"] = item.Args
			}
			skills = append(skills, skillObj)
		default:
			return nil, nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Unsupported input type %q.", item.Type)}
		}
	}
	if len(parts) == 0 && len(skills) == 0 {
		return nil, nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Turn input resolved to neither content nor skills."}
	}
	if len(parts) == 0 {
		parts = []map[string]any{{"type": "text", "text": ""}}
	}
	return parts, skills, nil
}

func utf16CodeUnitLen(s string) int {
	return len(utf16.Encode([]rune(s)))
}

const kimiInputMetadataKey = "gian.input.v1"

func buildKimiConversationInputMetadata(promptID string, input []kimiInputItem) (map[string]any, error) {
	if promptID == "" || len(input) == 0 {
		return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid Gian input metadata identity."}
	}
	items := make([]map[string]any, 0, len(input))
	for _, item := range input {
		switch item.Type {
		case "text":
			items = append(items, map[string]any{
				"type":   "text",
				"length": utf16CodeUnitLen(item.Text),
			})
		case "localFile", "localImage":
			if item.Size != nil && *item.Size < 0 {
				return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid Gian input metadata size."}
			}
			m := map[string]any{
				"type": item.Type,
				"path": item.Path,
			}
			if item.Name != "" {
				m["name"] = item.Name
			}
			if mime := kimiInputMime(item); mime != "" {
				m["mime"] = mime
			}
			if item.Size != nil {
				m["size"] = *item.Size
			}
			items = append(items, m)
		case "skill":
			m := map[string]any{
				"type": "skill",
				"name": item.Name,
			}
			if item.Path != "" {
				m["path"] = item.Path
			}
			if item.Args != "" {
				m["args"] = item.Args
			}
			items = append(items, m)
		default:
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Unsupported input type %q.", item.Type)}
		}
	}
	meta := map[string]any{
		kimiInputMetadataKey: map[string]any{
			"promptId": promptID,
			"input":    items,
		},
	}
	raw, err := json.Marshal(meta)
	if err != nil || len(raw) > 1024*1024 {
		return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Gian input metadata exceeds its size budget."}
	}
	return meta, nil
}

type kimiSessionInfo struct {
	ID                 string `json:"id"`
	CWD                string `json:"cwd"`
	Activity           string `json:"activity"`
	PendingInteraction string `json:"pending_interaction"`
}

func kimiNativeBusy(activity, pendingInteraction string) bool {
	return (activity != "" && activity != "idle") || pendingInteraction == "approval" || pendingInteraction == "question"
}

// abandonWebActiveTurn stops the turn of a stream the Host no longer follows
// (during Web-lane Host re-attach) without emitting events on the old stream.
func (p *Proxy) abandonWebActiveTurn(ctx context.Context, s *kimiSession) {
	p.mu.Lock()
	turn := s.activeTurn
	nativeID := s.nativeSessionID
	if turn == nil || turn.finished {
		s.activeTurn = nil
		p.mu.Unlock()
		return
	}
	turn.finished = true
	s.activeTurn = nil
	promptID := turn.promptID
	var steerIDs []string
	for spid := range turn.steerTurns {
		steerIDs = append(steerIDs, spid)
	}
	for _, pi := range turn.interactions {
		pi.resolved = true
	}
	p.mu.Unlock()

	if promptID != "" {
		_, _ = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(promptID)+":abort", nil, map[string]any{}, 5*time.Second)
	}
	for _, spid := range steerIDs {
		_, _ = p.web.Request(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(nativeID)+"/prompts/"+url.PathEscape(spid)+":abort", nil, map[string]any{}, 5*time.Second)
	}
}

func (p *Proxy) waitForNativeIdle(ctx context.Context, nativeSessionID string) (kimiSessionInfo, error) {
	deadline := time.Now().Add(p.rebindIdleWait)
	for {
		rawInfo, err := p.web.Request(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(nativeSessionID), nil, nil, 15*time.Second)
		if err != nil {
			return kimiSessionInfo{}, err
		}
		var info kimiSessionInfo
		_ = json.Unmarshal(rawInfo, &info)
		if !kimiNativeBusy(info.Activity, info.PendingInteraction) || !time.Now().Before(deadline) {
			return info, nil
		}
		select {
		case <-ctx.Done():
			return info, proxysdk.ErrCancelled("Session re-attach cancelled while waiting for native session to settle.")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type kimiNativeTurn struct {
	TurnID     string           `json:"turn_id"`
	Kind       string           `json:"kind"`
	Ordinal    int64            `json:"ordinal"`
	TurnNumber *int64           `json:"turn_number"`
	Status     string           `json:"status"`
	Outcome    string           `json:"outcome"`
	EndReason  string           `json:"end_reason"`
	Error      any              `json:"error"`
	PromptID   string           `json:"prompt_id"`
	StartedAt  string           `json:"started_at"`
	CreatedAt  string           `json:"created_at"`
	Items      []map[string]any `json:"items"`
}

// fetchAllConversationHistory paginates Kimi's ordinal-cursor history API
// newest-page-first while `has_more` is true, returning turns oldest-first
// (matching packages/proxies/kimi-proxy/src/runtime/conversation-history.ts).
func (p *Proxy) fetchAllConversationHistory(ctx context.Context, nativeSessionID string) ([]kimiNativeTurn, error) {
	path := "/api/v1/sessions/" + url.PathEscape(nativeSessionID) + "/agents/main/turns"
	var pages [][]kimiNativeTurn
	seen := make(map[string]bool)
	var before *int64

	for pageNum := 0; pageNum < 1000; pageNum++ {
		q := map[string]string{"page_size": "200"}
		if before != nil {
			q["before_ordinal"] = strconv.FormatInt(*before, 10)
		}
		rawPage, err := p.web.Request(ctx, http.MethodGet, path, q, nil, 15*time.Second)
		if err != nil {
			return nil, err
		}
		var page struct {
			Turns   []kimiNativeTurn `json:"turns"`
			HasMore bool             `json:"has_more"`
		}
		if err := json.Unmarshal(rawPage, &page); err != nil {
			return nil, proxysdk.ErrRuntimeError("Invalid Kimi conversation history page.", true)
		}
		var prevOrd int64 = -1
		for _, t := range page.Turns {
			if t.TurnID == "" || seen[t.TurnID] || !isJSSafeNonNegativeInt(t.Ordinal) || t.Ordinal <= prevOrd || (before != nil && t.Ordinal >= *before) {
				return nil, proxysdk.ErrRuntimeError("Invalid Kimi conversation turn order or identity.", true)
			}
			prevOrd = t.Ordinal
			seen[t.TurnID] = true
		}
		pages = append(pages, page.Turns)
		if !page.HasMore {
			// Reverse pages so turns are oldest-first.
			var out []kimiNativeTurn
			for i := len(pages) - 1; i >= 0; i-- {
				out = append(out, pages[i]...)
			}
			return out, nil
		}
		if len(page.Turns) == 0 {
			return nil, proxysdk.ErrRuntimeError("Kimi conversation history cannot advance its native cursor.", true)
		}
		nextBefore := page.Turns[0].Ordinal
		before = &nextBefore
	}
	return nil, proxysdk.ErrRuntimeError("Kimi conversation history exceeded page safety limit.", true)
}

func parseKimiNativeHistoryTurns(hostSessionID, nativeSessionID string, turns []kimiNativeTurn) (string, []proxysdk.ReplayEvent) {
	rev := stableKimiID("rev", turns, 20)
	streamID := fmt.Sprintf("replay:kimi:%s:%s:v4", nativeSessionID, rev)

	events := []proxysdk.ReplayEvent{}
	seq := 0
	for _, t := range turns {
		srcID := t.PromptID
		for _, it := range t.Items {
			if it["type"] == "user_message" && it["placement"] == "opener" {
				if pids := extractStringSlice(it["prompt_ids"]); len(pids) > 0 {
					srcID = pids[0]
					break
				}
			}
		}
		if srcID == "" {
			if t.TurnID != "" {
				srcID = t.TurnID
			} else {
				srcID = fmt.Sprintf("kimi-turn-%d", t.Ordinal)
			}
		}
		ts := t.CreatedAt
		if ts == "" {
			ts = time.Unix(0, 0).UTC().Format(time.RFC3339Nano)
		}
		seq++
		events = append(events, proxysdk.ReplayEvent{
			Method: proxysdk.NotifyTurnStarted, EventID: stableKimiID("ts", srcID, 20),
			SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
			Data: map[string]any{},
		})
		for idx, it := range t.Items {
			itype, _ := it["type"].(string)
			itemID, _ := it["item_id"].(string)
			if itemID == "" {
				itemID = fmt.Sprintf("item-%d", idx)
			}
			switch itype {
			case "user_message":
				text, _ := it["text"].(string)
				if text == "" {
					text, _ = it["content"].(string)
				}
				seq++
				events = append(events, proxysdk.ReplayEvent{
					Method: proxysdk.NotifyInputRecorded, EventID: stableKimiID("ir", []any{srcID, idx}, 20),
					SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
					Data: proxysdk.InputRecordedData{Input: []proxysdk.InputItem{{Type: "text", Text: text}}},
				})
			case "assistant_message", "reasoning":
				text, _ := it["text"].(string)
				if text == "" {
					continue
				}
				kind := "text"
				if itype == "reasoning" {
					kind = "reasoning"
				}
				cid := fmt.Sprintf("kimi:%s:%s", srcID, itemID)
				seq++
				events = append(events, proxysdk.ReplayEvent{
					Method: proxysdk.NotifyContentCompleted, EventID: stableKimiID("cc", []any{srcID, cid}, 20),
					SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
					Data: proxysdk.ContentCompletedData{ContentID: cid, Kind: kind, Format: kimiContentFormat(kind), Content: text},
				})
			case "tool_call":
				actID := kimiWebToolWireID(srcID, itemID)
				if act, ok := projectKimiToolItem(actID, it); ok {
					seq++
					events = append(events, proxysdk.ReplayEvent{
						Method: proxysdk.NotifyActivityUpdated, EventID: stableKimiID("act", []any{srcID, act.ActivityID, act.Status}, 20),
						SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
						Data: act,
					})
				}
			case "notification", "system":
				if act, ok := projectKimiNoticeItem(srcID, it); ok {
					seq++
					events = append(events, proxysdk.ReplayEvent{
						Method: proxysdk.NotifyActivityUpdated, EventID: stableKimiID("not", []any{srcID, itemID}, 20),
						SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
						Data: act,
					})
				}
			}
		}
		if t.Status == "ended" {
			stopReason := "completed"
			switch {
			case t.EndReason == "max_steps":
				stopReason = "limit_reached"
			case t.Outcome == "interrupted" || t.EndReason == "cancelled" || t.EndReason == "aborted":
				stopReason = "interrupted"
			case t.Outcome == "failed":
				domErr := kimiConversationTurnError(t.Error, t.EndReason)
				seq++
				events = append(events, proxysdk.ReplayEvent{
					Method: proxysdk.NotifyTurnFailed, EventID: stableKimiID("tf", srcID, 20),
					SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
					Data: map[string]any{"error": proxysdk.RuntimeErrorData{
						DomainCode: domErr.Code, Message: domErr.Message, Retryable: domErr.Retryable, Details: domErr.Details,
					}},
				})
				continue
			case t.EndReason == "blocked":
				stopReason = "other"
			}
			seq++
			events = append(events, proxysdk.ReplayEvent{
				Method: proxysdk.NotifyTurnCompleted, EventID: stableKimiID("tc", srcID, 20),
				SessionID: hostSessionID, ReplayStreamID: streamID, Sequence: seq, SourceTurnID: srcID, EmittedAt: ts,
				Data: proxysdk.TurnCompletedData{StopReason: stopReason},
			})
		}
	}
	return streamID, events
}

func stableKimiID(prefix string, v any, hexLen int) string {
	raw, _ := proxysdk.MarshalCompactJSON(v)
	sum := sha256.Sum256(raw)
	h := hex.EncodeToString(sum[:])
	if hexLen > 0 && hexLen < len(h) {
		h = h[:hexLen]
	}
	return prefix + "-" + h
}
