package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// ProxyOptions configures the Claude Code gian.proxy handler.
type ProxyOptions struct {
	BinaryPath          string
	CustomArgs          []string
	DataDir             string
	Env                 []string
	Getenv              func(string) string
	Emit                proxysdk.NotificationSink
	IdleTimeout         *time.Duration
	HistoryPollInterval time.Duration
}

type pendingInteraction struct {
	interactionID string
	reqID         string
	toolName      string
	actionIDs     map[string]bool
	inputs        []proxysdk.InteractionInput
	inputKeyMap   map[string]string            // wire input ID -> native question key
	choiceValMap  map[string]map[string]string // wire input ID -> (wire choice value -> native choice)
	publishing    bool
	published     bool
	pubDone       chan struct{}
	resolved      bool
	resolvedEmit  bool
	cancelOutcome string
}

type agentActivityMeta struct {
	title     string
	agentType string
}

type claudePendingEdit struct {
	toolName string
	input    map[string]any
}

type claudeDeferredPerm struct {
	scope proxysdk.TurnScope
	intID string
	reqID string
	data  proxysdk.InteractionRequestedData
}

type activeTurn struct {
	turnID                 string
	sourceTurnID           string
	requestedModel         string
	isCompact              bool
	contentOpen            map[string]string // active contentId -> kind
	contentText            map[string]string // active contentId -> accumulated text
	contentJSONLen         map[string]int    // active contentId -> JSON-encoded string bytes
	contentSeg             map[string]int    // base itemID -> current segment ordinal (0=base, 1=:2, ...)
	toolOpen               map[string]string // callId -> toolName
	toolEdits              map[string]claudePendingEdit
	agentOpen              map[string]agentActivityMeta
	interactions           map[string]*pendingInteraction
	conversationDeltaSteps map[string]bool
	interrupted            bool
	finished               bool
	publishingStart        bool
	deferredPerms          []*claudeDeferredPerm
	publishingResp         int
	deferredDone           bool
	deferredFailed         bool
	deferredFinalText      string
	deferredErrMsg         string
	deferredRetryable      bool
	done                   chan struct{}
}

func hasPendingClaudeInteractionLocked(turn *activeTurn) bool {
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

type claudeSession struct {
	toolProfile       proxysdk.ToolProfile
	reportedTools     *[]string
	id                string
	nativeSessionID   string
	streamID          string
	cwd               string
	roots             []string
	state             string
	displayName       string
	mcpServers        []MCPServer
	createdOnDisk     bool
	isSidechat        bool
	parentSessionID   string
	resumeRef         string
	anchor            proxysdk.SidechatAnchor
	createFingerprint string
	createdAt         string
	updatedAt         string
	lastError         *string

	proc           *StreamProcess
	detectedModel  string
	activeTurn     *activeTurn
	finishedTurns  []proxysdk.ForkBoundary
	replayTracker  *IncrementalReplayTracker
	historyWatcher *ClaudeNativeHistoryWatcher
	replayStream   string
	replayEvents   []proxysdk.ReplayEvent
	toldLimits     map[string]time.Time // notices about the plan's limits, until when
	closed         bool
	terminalBusy   int
	terminalDone   chan struct{}
}

type claudeForkLedgerEntry struct {
	fingerprint string
	result      proxysdk.SessionForkResult
}

// Proxy implements proxysdk.Handler for @gian/cc-proxy (`claude`).
type Proxy struct {
	opts        ProxyOptions
	getenv      func(string) string
	orderedSink *eventorder.OrderedStreamSink
	notifier    *proxysdk.Notifier
	seqs        *proxysdk.StreamSequencer
	sidechat    *proxysdk.OpaqueSidechatResumeStore
	scanner     *CustomizationScanner

	mu              sync.Mutex
	closed          bool
	initialized     bool
	protocolVersion string
	capsLoaded      bool
	caps            DiscoveredCapabilities
	catalog         proxysdk.CatalogResult
	sessions        map[string]*claudeSession
	prewarming      map[*StreamProcess]struct{}
	closedAttaches  map[string]string         // sessionID -> closed streamID
	interactions    map[string]*claudeSession // interactionID -> session
	turnFingerpr    map[string]string
	respLedger      map[string]string
	forkLedger      map[string]claudeForkLedgerEntry
	replaySnap      map[string]struct {
		streamID string
		events   []proxysdk.ReplayEvent
	}
}

var authErrRe = regexp.MustCompile(`(?i)(?:oauth|authenticat|not logged in|login required|credential).*(?:expired|failed|required|refresh|missing)|(?:expired|failed).*(?:oauth|authenticat|credential)`)

// NewProxy constructs a pure-Go Claude Code proxy handler.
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
	return &Proxy{
		opts:           opts,
		getenv:         getenv,
		orderedSink:    orderedSink,
		notifier:       proxysdk.NewNotifier(orderedSink.Emit, seqs),
		seqs:           seqs,
		sidechat:       store,
		scanner:        NewCustomizationScanner(getenv, customscan.DefaultLimits()),
		sessions:       make(map[string]*claudeSession),
		prewarming:     make(map[*StreamProcess]struct{}),
		closedAttaches: make(map[string]string),
		interactions:   make(map[string]*claudeSession),
		turnFingerpr:   make(map[string]string),
		respLedger:     make(map[string]string),
		forkLedger:     make(map[string]claudeForkLedgerEntry),
		replaySnap: make(map[string]struct {
			streamID string
			events   []proxysdk.ReplayEvent
		}),
	}, nil
}

// Dispatch handles a single gian.proxy JSON-RPC request.
func (p *Proxy) Dispatch(ctx context.Context, req proxysdk.WireRequest, respond proxysdk.RespondFunc) error {
	res, err := p.handle(ctx, req)
	respond(res, err)
	return nil
}

// Close stops all active Claude CLI subprocesses and native history watchers cleanly.
func (p *Proxy) Close() error {
	p.mu.Lock()
	p.closed = true
	procs := make([]*StreamProcess, 0, len(p.sessions)+len(p.prewarming))
	watchers := make([]*ClaudeNativeHistoryWatcher, 0, len(p.sessions))
	for _, s := range p.sessions {
		s.closed = true
		if s.proc != nil {
			procs = append(procs, s.proc)
		}
		if s.historyWatcher != nil {
			watchers = append(watchers, s.historyWatcher)
		}
	}
	for pr := range p.prewarming {
		procs = append(procs, pr)
	}
	p.sessions = make(map[string]*claudeSession)
	p.prewarming = make(map[*StreamProcess]struct{})
	p.mu.Unlock()

	for _, w := range watchers {
		w.Stop()
	}
	for _, pr := range procs {
		_ = pr.Stop()
	}
	return nil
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
		return p.handleSessionRename(req.Params)
	case proxysdk.MethodSessionNativeList:
		return p.handleSessionNativeList(req.Params)
	case proxysdk.MethodSessionNativeDelete:
		return nil, proxysdk.ErrCapabilityNotSupported("session.native.delete is not advertised by Claude Proxy.")
	case proxysdk.MethodSessionReplay:
		return p.handleSessionReplay(req.Params)
	case proxysdk.MethodTurnStart:
		return p.handleTurnStart(ctx, req.Params)
	case proxysdk.MethodTurnSteer:
		return p.handleTurnSteer(req.Params)
	case proxysdk.MethodTurnInterrupt:
		return p.handleTurnInterrupt(ctx, req.Params)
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
		return ReadOfficialQuota(ctx, p.opts.BinaryPath, p.opts.Env, p.getenv, params), nil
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
	if params.Host.Name == "" || params.Host.Version == "" {
		return proxysdk.InitializeResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "initialize.params.host is required."}
	}

	p.initialized = true
	p.protocolVersion = ver

	caps := map[string]int{
		proxysdk.CapInputLocalFile:           1,
		proxysdk.CapInputLocalImage:          1,
		proxysdk.CapCatalogResolve:           1,
		proxysdk.CapSessionRename:            1,
		proxysdk.CapSessionNativeList:        1,
		proxysdk.CapSessionReplay:            1,
		proxysdk.CapSidechat:                 1,
		proxysdk.CapSessionFork:              1,
		proxysdk.CapSessionForkAtTurn:        1,
		proxysdk.CapIntegrationMCPStreamable: 1,
		proxysdk.CapInteraction:              1,
		proxysdk.CapTurnSteer:                1,
		proxysdk.CapEventReasoning:           1,
		proxysdk.CapEventPlan:                1,
		proxysdk.CapEventDiff:                1,
		proxysdk.CapEventUsage:               1,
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
		Process:      proxysdk.ProcessDescriptor{Scope: proxysdk.ProcessScopeSession},
		Capabilities: proxysdk.WithToolProfile(caps, proxysdk.Strict),
	}, nil
}

func (p *Proxy) ensureCapabilities(ctx context.Context) DiscoveredCapabilities {
	p.mu.Lock()
	if p.capsLoaded {
		c := p.caps
		p.mu.Unlock()
		return c
	}
	p.mu.Unlock()

	c := DiscoverCapabilities(ctx, p.opts.BinaryPath, p.opts.Env, p.getenv)
	p.mu.Lock()
	if !p.capsLoaded {
		p.caps = c
		p.capsLoaded = true
	}
	res := p.caps
	p.mu.Unlock()
	return res
}

func (p *Proxy) handleCatalogList(ctx context.Context) (proxysdk.CatalogResult, error) {
	caps := p.ensureCapabilities(ctx)
	p.mu.Lock()
	cwd := ""
	for _, s := range p.sessions {
		if !s.isSidechat {
			cwd = s.cwd
			break
		}
	}
	p.mu.Unlock()

	cat := BuildCatalog(caps, nil, p.scanner.SlashCommands(cwd))
	p.mu.Lock()
	p.catalog = cat
	p.mu.Unlock()
	return cat, nil
}

func (p *Proxy) handleCatalogResolve(ctx context.Context, raw json.RawMessage) (proxysdk.CatalogResolveResult, error) {
	var params proxysdk.CatalogResolveParams
	if err := json.Unmarshal(raw, &params); err != nil || params.CatalogRevision == "" {
		return proxysdk.CatalogResolveResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "catalogRevision is required."}
	}
	if (params.SessionID == "") != (params.StreamID == "") {
		return proxysdk.CatalogResolveResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId and streamId must be sent together."}
	}
	cwd := ""
	if params.SessionID != "" {
		s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
		if err != nil {
			return proxysdk.CatalogResolveResult{}, err
		}
		cwd = s.cwd
	}
	caps := p.ensureCapabilities(ctx)
	baseCat := BuildCatalog(caps, params.TurnConfig, p.scanner.SlashCommands(cwd))
	normalizePermissionMode(params.TurnConfig, caps.PermissionModes)
	if err := validateConfig(baseCat.ConfigOptions, params.SessionConfig, "session"); err != nil {
		return proxysdk.CatalogResolveResult{}, err
	}
	if err := validateConfig(baseCat.ConfigOptions, params.TurnConfig, "turn"); err != nil {
		return proxysdk.CatalogResolveResult{}, err
	}
	effectiveTurn := effectiveConfig(baseCat.ConfigOptions, params.TurnConfig, "turn")
	if err := validateEnabledConditions(baseCat.ConfigOptions, effectiveTurn, "turn"); err != nil {
		return proxysdk.CatalogResolveResult{}, err
	}
	resolvedTurn := proxysdk.ConfigMap{}
	for _, opt := range baseCat.ConfigOptions {
		if opt.Binding != "turn" {
			continue
		}
		if _, explicit := params.TurnConfig[opt.ID]; !explicit {
			if val, ok := effectiveTurn[opt.ID]; ok {
				resolvedTurn[opt.ID] = val
			}
		}
	}
	p.mu.Lock()
	p.catalog = baseCat
	p.mu.Unlock()
	return proxysdk.CatalogResolveResult{
		CatalogResult: baseCat,
		ResolvedDefaults: proxysdk.ResolvedDefaults{
			SessionConfig: proxysdk.ConfigMap{},
			TurnConfig:    resolvedTurn,
		},
	}, nil
}

// Only normalize turn-bound values. Keep native auto separate from Gian auto,
// and validate the result against the CLI's actual advertised choices.
func normalizePermissionMode(cfg proxysdk.ConfigMap, discovered []string) {
	v, native := cfg["permission_mode"]
	if canonical, ok := cfg["approval_mode"]; ok {
		if !native || v == nil {
			v = canonical
			if v == "auto" {
				v = "acceptEdits"
			}
		}
		delete(cfg, "approval_mode")
	} else if !native {
		return
	}
	switch v {
	case "ask", "custom", "manual", "default":
		v = "default"
		if len(discovered) == 0 || slices.Contains(discovered, "manual") {
			v = "manual"
		}
	case "full-access":
		v = "bypassPermissions"
	}
	cfg["permission_mode"] = v
}

func isValidScalarConfigValue(v any) bool {
	switch val := v.(type) {
	case nil, string, bool, int, int64, int32:
		return true
	case float64:
		return !mathIsNaNOrInf(val)
	default:
		return false
	}
}

func mathIsNaNOrInf(f float64) bool {
	return f != f || f > 1e308 || f < -1e308
}

func configValuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func validateConfig(options []proxysdk.ConfigOption, cfg proxysdk.ConfigMap, binding string) error {
	byID := make(map[string]proxysdk.ConfigOption, len(options))
	for _, o := range options {
		byID[o.ID] = o
	}
	for k, v := range cfg {
		opt, ok := byID[k]
		if !ok {
			return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown config option %s.", k))
		}
		if opt.Binding != binding {
			return proxysdk.ErrConfigBindingInvalid(fmt.Sprintf("Claude config %s is %s-bound, not %s-bound.", k, opt.Binding, binding))
		}
		if !isValidScalarConfigValue(v) {
			return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Claude config %s must be a config value.", k))
		}
		if v == nil {
			continue
		}
		if opt.Control == "select" && len(opt.Choices) > 0 {
			found := false
			for _, ch := range opt.Choices {
				if configValuesEqual(ch.Value, v) {
					found = true
					break
				}
			}
			if !found {
				return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown choice for %s.", k))
			}
		}
	}
	for _, opt := range options {
		if opt.Binding == binding && opt.Required {
			if _, exists := cfg[opt.ID]; !exists {
				return proxysdk.ErrConfigRequired(fmt.Sprintf("Claude config %s is required.", opt.ID))
			}
		}
	}
	return nil
}

func effectiveConfig(options []proxysdk.ConfigOption, explicit proxysdk.ConfigMap, binding string) proxysdk.ConfigMap {
	next := make(proxysdk.ConfigMap, len(options))
	for _, opt := range options {
		if opt.Binding != binding {
			continue
		}
		val, hasExplicit := explicit[opt.ID]
		if !hasExplicit {
			val = opt.DefaultValue
		}
		// Omitted or cleared model resolves to the configured default.
		// Other null values (such as effort) remain explicit clears.
		if opt.ID == "model" && val == nil {
			val = opt.DefaultValue
		}
		if val != nil && isValidScalarConfigValue(val) {
			next[opt.ID] = val
		}
	}
	// An optional default must not enable a control the selected model does not
	// support. Explicit non-null values still fail validateEnabledConditions.
	for _, opt := range options {
		if opt.Binding != binding {
			continue
		}
		if _, hasExplicit := explicit[opt.ID]; hasExplicit {
			continue
		}
		if len(opt.EnabledWhen) > 0 && !conditionsMatch(opt.EnabledWhen, next) {
			delete(next, opt.ID)
		}
	}
	return next
}

func conditionsMatch(conditions []proxysdk.ConfigCondition, cfg proxysdk.ConfigMap) bool {
	for _, cond := range conditions {
		val, exists := cfg[cond.OptionID]
		if !exists || val == nil {
			return false
		}
		matched := false
		for _, allowed := range cond.OneOf {
			if configValuesEqual(allowed, val) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func validateEnabledConditions(options []proxysdk.ConfigOption, effective proxysdk.ConfigMap, binding string) error {
	for _, opt := range options {
		if opt.Binding != binding {
			continue
		}
		if _, exists := effective[opt.ID]; !exists {
			continue
		}
		if len(opt.EnabledWhen) > 0 && !conditionsMatch(opt.EnabledWhen, effective) {
			return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Claude config %s is not enabled for the current draft.", opt.ID))
		}
	}
	return nil
}

func parseHostServices(services []proxysdk.HostServiceDescriptor) ([]MCPServer, error) {
	if len(services) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool)
	out := make([]MCPServer, 0, len(services))
	for _, svc := range services {
		if svc.ID == "" || svc.ID == "cc_approval" || seen[svc.ID] ||
			svc.Protocol != "mcp" || svc.Transport.Type != "streamable-http" || svc.Transport.URL == "" {
			return nil, &proxysdk.WireRequestError{
				Code:    proxysdk.CodeInvalidParams,
				Message: "hostServices contains an invalid or duplicate Streamable HTTP MCP descriptor.",
			}
		}
		seen[svc.ID] = true
		hdrs := make(map[string]string, len(svc.Transport.Headers))
		for k, v := range svc.Transport.Headers {
			hdrs[k] = v
		}
		out = append(out, MCPServer{Name: svc.ID, URL: svc.Transport.URL, Headers: hdrs})
	}
	return out, nil
}

func isClaudeTranslationRequested(cfg proxysdk.ConfigMap, rawExt json.RawMessage) (bool, bool) {
	if rawVal, exists := cfg["gian.translation"]; exists {
		b, ok := rawVal.(bool)
		if !ok {
			return true, true // invalid type -> reject fail-closed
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

func claudeContentFormat(kind string) string {
	if kind == "text" {
		return "markdown"
	}
	return ""
}

func shouldPrewarmSession(s *claudeSession, isResume bool) bool {
	if s == nil || s.isSidechat || isResume {
		return false
	}
	return s.toolProfile == proxysdk.HostOnly
}

func (p *Proxy) handleSessionCreate(ctx context.Context, req proxysdk.WireRequest) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionCreateParams
	if err := proxysdk.DecodeSessionCreate(req.Params, &params); err != nil {
		return proxysdk.SessionResult{}, err
	}
	if params.SessionID == "" || params.Workspace.CWD == "" || len(params.Workspace.Roots) == 0 {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, workspace.cwd, and workspace.roots are required."}
	}
	if requested, invalidType := isClaudeTranslationRequested(params.Config, req.Extensions); requested {
		if invalidType {
			return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("gian.translation must be a boolean.")
		}
		return proxysdk.SessionResult{}, proxysdk.ErrConfigValueInvalid("Isolated gian.translation sessions are not supported by cc-proxy.")
	}
	if params.ToolProfile == proxysdk.HostOnly {
		for _, path := range []string{"/Library/Application Support/ClaudeCode/managed-settings.json", "/etc/claude-code/managed-settings.json"} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				return proxysdk.SessionResult{}, proxysdk.ErrCapabilityNotSupported("Cannot guarantee host_only with managed Claude settings.")
			}
		}
	}
	mcpServers, err := parseHostServices(params.HostServices)
	if err != nil {
		return proxysdk.SessionResult{}, err
	}

	caps := p.ensureCapabilities(ctx)
	cat := BuildCatalog(caps, nil, nil)
	if err := validateConfig(cat.ConfigOptions, params.Config, "session"); err != nil {
		return proxysdk.SessionResult{}, err
	}

	nativeID := ""
	history := "none"
	if params.NativeSession != nil {
		if params.NativeSession.ID == "" {
			return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "nativeSession.id is required."}
		}
		nativeID = params.NativeSession.ID
		if params.NativeSession.History != "" {
			if params.NativeSession.History != "none" && params.NativeSession.History != "replay" {
				return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "nativeSession.history must be none or replay."}
			}
			history = params.NativeSession.History
		}
	}

	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"cwd":          params.Workspace.CWD,
		"roots":        params.Workspace.Roots,
		"nativeId":     nativeID,
		"history":      history,
		"config":       params.Config,
		"hostServices": params.HostServices,
	})
	fp := string(fpBytes)
	if params.ToolProfile == proxysdk.HostOnly {
		fp = "host_only:" + fp
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return proxysdk.SessionResult{}, proxysdk.ErrCancelled("Claude proxy is closed.")
	}
	if existing, ok := p.sessions[params.SessionID]; ok {
		if existing.isSidechat {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session not found.")
		}
		if existing.createFingerprint != fp {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrConflict(fmt.Sprintf("Session %s was reused with different parameters.", params.SessionID))
		}
		snap := p.serializeSessionLocked(existing)
		p.mu.Unlock()
		return proxysdk.SessionResult{Session: snap}, nil
	}

	isResume := nativeID != ""
	if nativeID == "" {
		nativeID = proxysdk.NewUUID()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sess := &claudeSession{
		toolProfile:       params.ToolProfile,
		id:                params.SessionID,
		nativeSessionID:   nativeID,
		streamID:          proxysdk.NewUUID(),
		cwd:               params.Workspace.CWD,
		roots:             append([]string(nil), params.Workspace.Roots...),
		state:             "idle",
		mcpServers:        mcpServers,
		createdOnDisk:     isResume,
		createFingerprint: fp,
		createdAt:         now,
		updatedAt:         now,
	}
	sess.proc = p.newStreamProcessFor(sess)
	sess.proc.SetForwardSubagentText(caps.SupportsForwardSubagentText)
	if !shouldPrewarmSession(sess, isResume) {
		delete(p.closedAttaches, sess.id)
		p.sessions[sess.id] = sess
		if sess.toolProfile != proxysdk.HostOnly {
			p.attachNativeReplayLocked(sess, isResume && history == "replay")
		}
		snap := p.serializeSessionLocked(sess)
		p.mu.Unlock()
		return proxysdk.SessionResult{Session: snap}, nil
	}
	if p.prewarming == nil {
		p.prewarming = make(map[*StreamProcess]struct{})
	}
	p.prewarming[sess.proc] = struct{}{}
	p.mu.Unlock()

	prewarmErr := sess.proc.Prewarm(ctx, sess.nativeSessionID, "", "default", "", nil, sess.mcpServers, sess.displayName)

	p.mu.Lock()
	delete(p.prewarming, sess.proc)
	if prewarmErr != nil {
		p.mu.Unlock()
		_ = sess.proc.Stop()
		return proxysdk.SessionResult{}, prewarmErr
	}
	if p.closed {
		p.mu.Unlock()
		_ = sess.proc.Stop()
		return proxysdk.SessionResult{}, proxysdk.ErrCancelled("Claude proxy closed during session prewarm.")
	}
	if existing, ok := p.sessions[params.SessionID]; ok {
		if existing.isSidechat {
			p.mu.Unlock()
			_ = sess.proc.Stop()
			return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session not found.")
		}
		if existing.createFingerprint != fp {
			p.mu.Unlock()
			_ = sess.proc.Stop()
			return proxysdk.SessionResult{}, proxysdk.ErrConflict(fmt.Sprintf("Session %s was reused with different parameters.", params.SessionID))
		}
		snap := p.serializeSessionLocked(existing)
		p.mu.Unlock()
		_ = sess.proc.Stop()
		return proxysdk.SessionResult{Session: snap}, nil
	}
	delete(p.closedAttaches, sess.id)
	p.sessions[sess.id] = sess
	snap := p.serializeSessionLocked(sess)
	p.mu.Unlock()
	return proxysdk.SessionResult{Session: snap}, nil
}

func (p *Proxy) attachNativeReplayLocked(s *claudeSession, includeHistory bool) {
	fullStream, fullEvents := ReplayNativeSession(s.id, s.nativeSessionID, s.cwd, p.getenv)
	tracker := NewIncrementalReplayTracker()
	tracker.Attach(NativeReplay{StreamID: fullStream, Events: fullEvents}, includeHistory)
	s.replayTracker = tracker
	snap := tracker.Replay()
	s.replayStream = snap.StreamID
	s.replayEvents = snap.Events

	watcher := NewClaudeNativeHistoryWatcher(
		s.nativeSessionID,
		s.cwd,
		p.getenv,
		func() {
			p.onNativeHistoryChanged(s)
		},
		p.opts.HistoryPollInterval,
	)
	s.historyWatcher = watcher
	watcher.Start()
}

func (p *Proxy) onNativeHistoryChanged(s *claudeSession) {
	p.mu.Lock()
	if s.closed || p.sessions[s.id] != s || s.replayTracker == nil {
		p.mu.Unlock()
		return
	}
	nativeID := s.nativeSessionID
	cwd := s.cwd
	p.mu.Unlock()

	fullStream, fullEvents := ReplayNativeSession(s.id, nativeID, cwd, p.getenv)

	p.mu.Lock()
	if s.closed || p.sessions[s.id] != s || s.replayTracker == nil || s.nativeSessionID != nativeID {
		p.mu.Unlock()
		return
	}
	if !s.replayTracker.Observe(NativeReplay{StreamID: fullStream, Events: fullEvents}) {
		p.mu.Unlock()
		return
	}
	snap := s.replayTracker.Replay()
	s.replayStream = snap.StreamID
	s.replayEvents = snap.Events
	scope := proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}
	p.mu.Unlock()

	p.notifier.HistoryChanged(scope, "native-history-changed", "")
}

func (p *Proxy) rebaseHistory(s *claudeSession) {
	p.mu.Lock()
	if s.closed || s.replayTracker == nil {
		p.mu.Unlock()
		return
	}
	nativeID := s.nativeSessionID
	cwd := s.cwd
	p.mu.Unlock()

	fullStream, fullEvents := ReplayNativeSession(s.id, nativeID, cwd, p.getenv)

	p.mu.Lock()
	if s.closed || s.replayTracker == nil || s.nativeSessionID != nativeID {
		p.mu.Unlock()
		return
	}
	s.replayTracker.Rebase(NativeReplay{StreamID: fullStream, Events: fullEvents})
	snap := s.replayTracker.Replay()
	s.replayStream = snap.StreamID
	s.replayEvents = snap.Events
	p.mu.Unlock()
}

func (p *Proxy) handleSessionGet(raw json.RawMessage) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionGetParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId is required."}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, closed := p.closedAttaches[params.SessionID]; closed {
		return proxysdk.SessionResult{}, proxysdk.ErrSessionClosed("Session is closed.")
	}
	s, ok := p.sessions[params.SessionID]
	if !ok || s.isSidechat {
		return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("Session not found.")
	}
	return proxysdk.SessionResult{Session: p.serializeSessionLocked(s)}, nil
}

func (p *Proxy) beginClaudeTerminalPubLocked(s *claudeSession) {
	s.terminalBusy++
	if s.terminalDone == nil {
		s.terminalDone = make(chan struct{})
	}
}

func (p *Proxy) endClaudeTerminalPub(s *claudeSession) {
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
		p.mu.Lock()
		if closedStream, closed := p.closedAttaches[params.SessionID]; closed {
			p.mu.Unlock()
			if closedStream == params.StreamID {
				return proxysdk.OKResult{OK: true}, nil
			}
			return proxysdk.OKResult{}, proxysdk.ErrSessionClosed("Session is closed.")
		}
		p.mu.Unlock()

		s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
		if err != nil {
			return proxysdk.OKResult{}, err
		}
		p.mu.Lock()
		if p.sessions[s.id] != s {
			p.mu.Unlock()
			return proxysdk.OKResult{}, proxysdk.ErrSessionNotFound("Session not found.")
		}
		s.closed = true
		if s.activeTurn != nil && !s.activeTurn.finished {
			turn := s.activeTurn
			turn.interrupted = true
			doneCh := turn.done
			stopProc := s.proc
			p.mu.Unlock()
			if stopProc != nil {
				_ = stopProc.Stop()
			}
			p.finishTurnCancelledForClose(s, turn)
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-ctx.Done():
					return proxysdk.OKResult{}, proxysdk.ErrCancelled("Session close cancelled while stopping active turn.")
				}
			}
			continue
		}
		// P1-4: Fence session.close through any in-flight terminal turn publication so
		// stream sequencer and orderedSink state are never deleted mid-emission.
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
		proc := s.proc
		watcher := s.historyWatcher
		streamID := s.streamID
		delete(p.sessions, s.id)
		delete(p.replaySnap, s.id)
		prefix := s.id + "\x00"
		for k := range p.turnFingerpr {
			if strings.HasPrefix(k, prefix) {
				delete(p.turnFingerpr, k)
			}
		}
		for k := range p.respLedger {
			if strings.HasPrefix(k, prefix) {
				delete(p.respLedger, k)
			}
		}
		p.closedAttaches[s.id] = streamID
		p.mu.Unlock()

		if watcher != nil {
			watcher.Stop()
		}
		if proc != nil {
			_ = proc.Stop()
		}
		p.orderedSink.WaitDrained(streamID)
		p.orderedSink.Delete(streamID)
		p.seqs.Delete(streamID)
		return proxysdk.OKResult{OK: true}, nil
	}
}

func (p *Proxy) handleSessionRename(raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionRenameParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and name are required."}
	}
	clean := SanitizeDisplayName(params.Name)
	if clean == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "name must not be empty."}
	}
	s, err := p.requireOrdinaryStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.OKResult{}, err
	}
	p.mu.Lock()
	s.displayName = clean
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	nativeID := s.nativeSessionID
	cwd := s.cwd
	p.mu.Unlock()
	_ = RenameNativeSession(nativeID, cwd, clean, p.getenv)
	return proxysdk.OKResult{OK: true}, nil
}

func (p *Proxy) handleSessionNativeList(raw json.RawMessage) (proxysdk.SessionNativeListResult, error) {
	var params proxysdk.SessionNativeListParams
	_ = json.Unmarshal(raw, &params)
	list := ListNativeSessions(params.CWD, p.getenv)
	offset := 0
	if params.Cursor != nil && *params.Cursor != "" {
		n, err := strconv.Atoi(*params.Cursor)
		if err != nil || n < 0 || n > len(list) {
			return proxysdk.SessionNativeListResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid cursor."}
		}
		offset = n
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 50
	}
	end := offset + limit
	if end > len(list) {
		end = len(list)
	}
	var next *string
	if end < len(list) {
		s := strconv.Itoa(end)
		next = &s
	}
	return proxysdk.SessionNativeListResult{
		Sessions:   list[offset:end],
		NextCursor: next,
	}, nil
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
		nativeID := s.nativeSessionID
		cwd := s.cwd
		hasActive := s.activeTurn != nil && !s.activeTurn.finished
		hasTracker := s.replayTracker != nil
		p.mu.Unlock()

		var fullStream string
		var fullEvents []proxysdk.ReplayEvent
		if !hasActive || !hasTracker {
			fullStream, fullEvents = ReplayNativeSession(s.id, nativeID, cwd, p.getenv)
		}

		p.mu.Lock()
		if s.replayTracker != nil {
			if !hasActive && s.nativeSessionID == nativeID {
				s.replayTracker.Observe(NativeReplay{StreamID: fullStream, Events: fullEvents})
			}
			snap := s.replayTracker.Replay()
			s.replayStream = snap.StreamID
			s.replayEvents = snap.Events
			streamID = snap.StreamID
			events = snap.Events
		} else {
			streamID = fullStream
			events = fullEvents
		}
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
		if s.replayTracker != nil {
			s.replayTracker.Acknowledge()
			snap := s.replayTracker.Replay()
			s.replayStream = snap.StreamID
			s.replayEvents = snap.Events
		}
		p.mu.Unlock()
	}
	return proxysdk.SessionReplayResult{
		ReplayStreamID: streamID,
		Events:         events[offset:end],
		NextCursor:     next,
	}, nil
}

func buildPromptFromInput(items []proxysdk.InputItem, cwd string) (string, error) {
	built, err := buildClaudePrompt(items, cwd)
	if err != nil {
		return "", err
	}
	return built.TextSummary, nil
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
	builtPrompt, err := buildClaudePrompt(params.Input, s.cwd)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	promptText := builtPrompt.TextSummary

	// Validate turn config against current catalog (including enabledWhen).
	caps := p.ensureCapabilities(ctx)
	cat := BuildCatalog(caps, params.Config, nil)
	normalizePermissionMode(params.Config, caps.PermissionModes)
	if err := validateConfig(cat.ConfigOptions, params.Config, "turn"); err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	effectiveTurn := effectiveConfig(cat.ConfigOptions, params.Config, "turn")
	if err := validateEnabledConditions(cat.ConfigOptions, effectiveTurn, "turn"); err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}

	// Idempotent turn ledger check.
	turnKey := s.id + "\x00" + s.streamID + "\x00" + params.TurnID
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{"input": params.Input, "config": params.Config})
	fp := string(fpBytes)

	// CC-P1-3: Wait on any in-flight interrupt barrier before starting the next turn.
	for {
		p.mu.Lock()
		if prevFP, exists := p.turnFingerpr[turnKey]; exists {
			p.mu.Unlock()
			if prevFP != fp {
				return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict(fmt.Sprintf("Turn %s was reused with different input.", params.TurnID))
			}
			return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
		}
		if s.closed {
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Session is closing.")
		}
		if s.activeTurn != nil && !s.activeTurn.finished {
			if s.activeTurn.interrupted {
				doneCh := s.activeTurn.done
				waitProc := s.proc
				p.mu.Unlock()
				if waitProc != nil {
					if err := waitProc.WaitPendingInterrupt(ctx); err != nil {
						return proxysdk.AcceptedTurnResult{}, err
					}
				}
				if doneCh != nil {
					select {
					case <-doneCh:
					case <-ctx.Done():
						return proxysdk.AcceptedTurnResult{}, proxysdk.ErrCancelled("Turn start cancelled while waiting for interrupt to settle.")
					}
				}
				continue
			}
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Session already has an active turn.", true)
		}
		if s.proc != nil && s.proc.HasPendingInterrupt() {
			waitProc := s.proc
			p.mu.Unlock()
			if err := waitProc.WaitPendingInterrupt(ctx); err != nil {
				return proxysdk.AcceptedTurnResult{}, err
			}
			continue
		}
		break
	}
	p.turnFingerpr[turnKey] = fp

	// Handle `/clear` intercept: rotate native Claude session ID without spawning.
	if strings.TrimSpace(promptText) == "/clear" {
		oldProc := s.proc
		s.nativeSessionID = proxysdk.NewUUID()
		s.reportedTools = nil
		s.createdOnDisk = false
		s.detectedModel = ""
		s.finishedTurns = nil
		s.proc = p.newStreamProcessFor(s)
		watcher := s.historyWatcher
		if s.replayTracker != nil {
			emptyStream, emptyEvents := ReplayNativeSession(s.id, s.nativeSessionID, s.cwd, p.getenv)
			s.replayTracker.Attach(NativeReplay{StreamID: emptyStream, Events: emptyEvents}, false)
			snap := s.replayTracker.Replay()
			s.replayStream = snap.StreamID
			s.replayEvents = snap.Events
		}
		var avail map[string]proxysdk.AvailableAction
		if !s.isSidechat {
			avail = p.availableActionsLocked(s)
		}
		newNativeID := s.nativeSessionID
		cwd := s.cwd
		scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: params.TurnID, SourceTurnID: params.TurnID}
		p.mu.Unlock()
		if oldProc != nil {
			_ = oldProc.Stop()
		}
		if watcher != nil {
			watcher.Retarget(newNativeID, cwd)
		}
		p.notifier.TurnStarted(scope)
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: "clear-" + params.TurnID,
			Kind:      "status",
			Content:   "Conversation cleared. Next message starts a fresh Claude session.",
		})
		p.notifier.TurnCompleted(scope, "completed")
		sessScope := proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}
		p.notifier.SessionUpdated(sessScope, proxysdk.SessionUpdatedData{
			NativeSession:    &proxysdk.NativeSessionID{ID: newNativeID},
			State:            "idle",
			AvailableActions: avail,
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		})
		p.notifier.SessionUsageUpdated(sessScope, proxysdk.UsageUpdatedData{
			HasContext:   true,
			Context:      nil,
			Conversation: &proxysdk.ConversationUsage{Mode: "reset"},
		})
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
	}

	// Resolve CLI model, effort, permission_mode.
	cliModel := ""
	if mid, ok := effectiveTurn["model"].(string); ok && mid != "" {
		cliModel = mid
		for _, m := range caps.Models {
			if m.ID == mid {
				cliModel = m.Model
				break
			}
		}
	}
	effort, _ := effectiveTurn["effort"].(string)
	permMode, _ := effectiveTurn["permission_mode"].(string)
	if permMode == "" || permMode == "manual" {
		permMode = "default"
	}

	promptFields := strings.Fields(strings.TrimSpace(promptText))
	isCompact := len(promptFields) > 0 && strings.EqualFold(promptFields[0], "/compact")

	turnIdx := CountReplayableNativeTurns(s.nativeSessionID, s.cwd, p.getenv)
	if turnIdx < len(s.finishedTurns) {
		turnIdx = len(s.finishedTurns)
	}
	sourceTurnID := NativeTurnSourceID(s.nativeSessionID, NormalizeNativePrompt(promptText), turnIdx)
	turn := &activeTurn{
		turnID:          params.TurnID,
		sourceTurnID:    sourceTurnID,
		requestedModel:  cliModel,
		isCompact:       isCompact,
		contentOpen:     make(map[string]string),
		contentText:     make(map[string]string),
		toolOpen:        make(map[string]string),
		toolEdits:       make(map[string]claudePendingEdit),
		agentOpen:       make(map[string]agentActivityMeta),
		interactions:    make(map[string]*pendingInteraction),
		publishingStart: true,
		done:            make(chan struct{}),
	}
	s.activeTurn = turn
	s.state = "running"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	proc := s.proc
	watcher := s.historyWatcher
	nativeID := s.nativeSessionID
	resume := s.createdOnDisk
	mcpServers := s.mcpServers
	dn := s.displayName
	extraDirs := extraDirectories(s.cwd, s.roots, params.Input)
	p.mu.Unlock()

	if watcher != nil {
		watcher.Pause()
	}

	proc.SetForwardSubagentText(caps.SupportsForwardSubagentText)
	if err := proc.EnsureRunning(ctx, nativeID, resume, cliModel, permMode, effort, extraDirs, mcpServers, dn); err != nil {
		p.mu.Lock()
		turn.publishingStart = false
		turn.finished = true
		delete(p.turnFingerpr, turnKey)
		if s.activeTurn == turn {
			s.activeTurn = nil
			s.state = "idle"
		}
		p.mu.Unlock()
		close(turn.done)
		p.rebaseHistory(s)
		if watcher != nil {
			watcher.Resume()
		}
		return proxysdk.AcceptedTurnResult{}, err
	}

	// R12-P1-4 parity: Fence TurnStarted + SessionUpdated(running) against early
	// permission callbacks via turn.publishingStart.
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.notifier.TurnStarted(scope)
	if isCompact {
		p.notifier.TurnUsageUpdated(scope, proxysdk.UsageUpdatedData{
			HasContext: true,
			Context:    nil,
		})
	}
	p.mu.Lock()
	canEmitRunning := s.activeTurn == turn && !turn.finished && !turn.interrupted && !turn.deferredDone &&
		s.state == "running" && !hasPendingClaudeInteractionLocked(turn) && len(turn.deferredPerms) == 0
	var runningAvail map[string]proxysdk.AvailableAction
	if canEmitRunning && !s.isSidechat {
		runningAvail = p.availableActionsLocked(s)
	}
	p.mu.Unlock()
	if canEmitRunning {
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:            "running",
			AvailableActions: runningAvail,
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	for {
		p.mu.Lock()
		if len(turn.deferredPerms) == 0 {
			turn.publishingStart = false
			runDeferred := turn.publishingResp == 0 && turn.deferredDone && !turn.finished && s.activeTurn == turn
			failed := turn.deferredFailed
			finalText := turn.deferredFinalText
			errMsg := turn.deferredErrMsg
			retryable := turn.deferredRetryable
			p.mu.Unlock()
			if runDeferred {
				if failed {
					p.finishTurnFailed(s, turn, errMsg, retryable)
				} else {
					p.onTurnCompleted(s, finalText)
				}
			}
			break
		}
		dp := turn.deferredPerms[0]
		turn.deferredPerms = turn.deferredPerms[1:]
		pi := turn.interactions[dp.intID]
		if pi == nil || pi.resolved || turn.interrupted || turn.finished || turn.deferredDone || s.activeTurn != turn {
			denyProc := s.proc
			if pi != nil && !pi.resolved {
				pi.resolved = true
				delete(p.interactions, dp.intID)
			}
			p.mu.Unlock()
			if denyProc != nil {
				_ = denyProc.RespondPermission(dp.reqID, "deny", nil, "The turn is no longer active.")
			}
			continue
		}
		pi.publishing = true
		if pi.pubDone == nil {
			pi.pubDone = make(chan struct{})
		}
		pubDone := pi.pubDone
		p.mu.Unlock()

		p.notifier.InteractionRequested(dp.scope, dp.data)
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
		emitWaiting := !emitDeferredCancel && s.activeTurn == turn && !turn.finished && !turn.interrupted && !turn.deferredDone &&
			s.state == "waiting_interaction" && hasPendingClaudeInteractionLocked(turn)
		var waitAvail map[string]proxysdk.AvailableAction
		if emitWaiting && !s.isSidechat {
			waitAvail = p.availableActionsLocked(s)
		}
		denyProc := s.proc
		p.mu.Unlock()
		if emitDeferredCancel {
			p.notifier.InteractionResolved(dp.scope, proxysdk.InteractionResolvedData{
				InteractionID: dp.intID,
				Outcome:       cancelOutcome,
			})
			p.orderedSink.WaitPublished(s.streamID)
			if denyProc != nil {
				_ = denyProc.RespondPermission(dp.reqID, "deny", nil, "The turn was interrupted.")
			}
		} else if emitWaiting {
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:            "waiting_interaction",
				AvailableActions: waitAvail,
				UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}

	if err := proc.SendPromptContent(builtPrompt.WireContent); err != nil {
		p.finishTurnFailed(s, turn, err.Error(), true)
		return proxysdk.AcceptedTurnResult{}, err
	}
	p.mu.Lock()
	s.createdOnDisk = true
	p.mu.Unlock()
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) handleTurnSteer(raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnSteerParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId, streamId, and turnId are required."}
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	builtSteer, err := buildClaudePrompt(params.Input, s.cwd)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	// R11-P1-4: Validate active-turn identity and turn.finished strictly under p.mu.
	p.mu.Lock()
	turn := s.activeTurn
	proc := s.proc
	active := turn != nil && !turn.finished && turn.turnID == params.TurnID && proc != nil
	p.mu.Unlock()
	if !active {
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("No active turn to steer.")
	}
	if err := proc.SteerContent(builtSteer.WireContent); err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) handleTurnInterrupt(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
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
	proc := s.proc
	if turn == nil || turn.finished || turn.turnID != params.TurnID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("Turn is not active.")
	}
	turn.interrupted = true
	turn.publishingResp++
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	var toResolve []string
	var toDenyReqIDs []string
	for id, pi := range turn.interactions {
		if !pi.resolved {
			pi.resolved = true
			delete(p.interactions, id)
			if !(pi.publishing && !pi.published) {
				toDenyReqIDs = append(toDenyReqIDs, pi.reqID)
			}
		}
		if pi.published && !pi.resolvedEmit {
			pi.resolvedEmit = true
			toResolve = append(toResolve, id)
		} else if pi.publishing && !pi.published {
			// P1-1 & R11-P1-3: Defer both interaction.resolved AND native deny response
			// to onPermissionRequest immediately after InteractionRequested publishes.
			pi.cancelOutcome = "cancelled"
		}
	}
	slices.Sort(toResolve)
	if len(toResolve) > 0 && s.state == "waiting_interaction" {
		s.state = "running"
		s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	p.mu.Unlock()

	// R9-P1-4 & R11-P1-3: Resolve every published open interaction strictly once and
	// wait for actual sink delivery BEFORE denying pending control requests or interrupting.
	for _, intID := range toResolve {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       "cancelled",
		})
	}
	if len(toResolve) > 0 {
		p.orderedSink.WaitPublished(s.streamID)
	}
	p.releaseClaudePublishFence(s, turn)

	if proc == nil {
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeUnavailable("Claude Code process is not running.", true)
	}
	for _, reqID := range toDenyReqIDs {
		_ = proc.RespondPermission(reqID, "deny", nil, "The turn was interrupted.")
	}
	if err := proc.Interrupt(ctx); err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) handleInteractionRespond(raw json.RawMessage) (proxysdk.InteractionRespondResult, error) {
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawObj); err != nil {
		return proxysdk.InteractionRespondResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid interaction.respond params."}
	}
	if rawVals, exists := rawObj["values"]; exists {
		trimmed := strings.TrimSpace(string(rawVals))
		if trimmed == "" || trimmed[0] != '{' {
			return proxysdk.InteractionRespondResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "values must be an object."}
		}
	}
	var params proxysdk.InteractionRespondParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" ||
		params.TurnID == "" || params.ResponseID == "" || params.InteractionID == "" || params.ActionID == "" {
		return proxysdk.InteractionRespondResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid interaction.respond params."}
	}
	if params.Values == nil {
		params.Values = map[string]any{}
	}
	s, err := p.requireAnyStream(params.SessionID, params.StreamID)
	if err != nil {
		return proxysdk.InteractionRespondResult{}, err
	}
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"interactionId": params.InteractionID,
		"actionId":      params.ActionID,
		"values":        params.Values,
	})
	fp := string(fpBytes)

	respKey := params.SessionID + "\x00" + params.ResponseID
	var (
		turn         *activeTurn
		reqID        string
		inputCount   int
		inputKeyMap  map[string]string
		choiceValMap map[string]map[string]string
		proc         *StreamProcess
		scope        proxysdk.TurnScope
		emitRunning  bool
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
		pi, ok := turn.interactions[params.InteractionID]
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
		if !pi.actionIDs[params.ActionID] {
			p.mu.Unlock()
			return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionActionNotFound("Interaction action was not advertised.")
		}
		if err := validateInteractionValues(pi.inputs, params.Values); err != nil {
			p.mu.Unlock()
			return proxysdk.InteractionRespondResult{}, err
		}
		pi.resolved = true
		pi.resolvedEmit = true
		turn.publishingResp++
		p.respLedger[respKey] = fp
		delete(p.interactions, params.InteractionID)
		reqID = pi.reqID
		inputCount = len(pi.inputs)
		inputKeyMap = pi.inputKeyMap
		choiceValMap = pi.choiceValMap
		proc = s.proc
		scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		anyPending := hasPendingClaudeInteractionLocked(turn)
		emitRunning = !anyPending && !turn.finished && !turn.interrupted && !turn.deferredDone
		if emitRunning {
			s.state = "running"
			s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		p.mu.Unlock()
		break
	}

	behavior := "deny"
	allowSession := false
	if params.ActionID == "allow_once" || params.ActionID == "allow_session" || params.ActionID == "approve" || params.ActionID == "submit" {
		behavior = "allow"
		allowSession = params.ActionID == "allow_session"
	}
	answers := flattenInteractionValues(params.Values, inputKeyMap, choiceValMap)
	resolvedData := proxysdk.InteractionResolvedData{
		InteractionID: params.InteractionID,
		Outcome:       "submitted",
		ActionID:      params.ActionID,
	}
	if inputCount == 0 {
		resolvedData.DisplaySummary = params.ActionID
	}
	// Emit interaction.resolved (and session.updated:running only when zero pending
	// interactions remain) strictly BEFORE forwarding control_response to Claude CLI.
	p.notifier.InteractionResolved(scope, resolvedData)
	if emitRunning {
		p.mu.Lock()
		stillRunning := s.activeTurn == turn && !turn.finished && !turn.interrupted && !turn.deferredDone &&
			s.state == "running" && !hasPendingClaudeInteractionLocked(turn)
		var avail map[string]proxysdk.AvailableAction
		if stillRunning && !s.isSidechat {
			avail = p.availableActionsLocked(s)
		}
		p.mu.Unlock()
		if stillRunning {
			p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
				State:            "running",
				AvailableActions: avail,
				UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}
	// R11-P1-3: Wait for actual sink delivery without holding p.mu BEFORE forwarding
	// control_response to Claude CLI.
	p.orderedSink.WaitPublished(s.streamID)
	p.releaseClaudePublishFence(s, turn)
	if proc != nil {
		_ = proc.RespondPermissionWithScope(reqID, behavior, allowSession, answers, "The user declined this action.")
	}
	return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
}

func validateInteractionValues(inputs []proxysdk.InteractionInput, values map[string]any) error {
	byID := make(map[string]proxysdk.InteractionInput, len(inputs))
	for _, inp := range inputs {
		byID[inp.ID] = inp
	}
	for k := range values {
		if _, ok := byID[k]; !ok {
			return &proxysdk.WireRequestError{
				Code:    proxysdk.CodeInvalidParams,
				Message: fmt.Sprintf("Interaction input %s was not advertised.", k),
			}
		}
	}
	for _, inp := range inputs {
		val, exists := values[inp.ID]
		if !exists {
			if inp.Required {
				return &proxysdk.WireRequestError{
					Code:    proxysdk.CodeInvalidParams,
					Message: fmt.Sprintf("Interaction input %s is required.", inp.ID),
				}
			}
			continue
		}
		switch inp.Type {
		case "text", "multiline_text":
			if _, ok := val.(string); !ok {
				return &proxysdk.WireRequestError{
					Code:    proxysdk.CodeInvalidParams,
					Message: fmt.Sprintf("Interaction input %s must be a string.", inp.ID),
				}
			}
		case "boolean":
			if _, ok := val.(bool); !ok {
				return &proxysdk.WireRequestError{
					Code:    proxysdk.CodeInvalidParams,
					Message: fmt.Sprintf("Interaction input %s must be a boolean.", inp.ID),
				}
			}
		case "single_select":
			s, ok := val.(string)
			if !ok || !hasInteractionChoice(inp.Choices, s) {
				return &proxysdk.WireRequestError{
					Code:    proxysdk.CodeInvalidParams,
					Message: fmt.Sprintf("Interaction input %s has an invalid choice.", inp.ID),
				}
			}
		case "multi_select":
			arr, ok := val.([]any)
			if !ok {
				return &proxysdk.WireRequestError{
					Code:    proxysdk.CodeInvalidParams,
					Message: fmt.Sprintf("Interaction input %s has invalid choices.", inp.ID),
				}
			}
			for _, elem := range arr {
				s, ok := elem.(string)
				if !ok || !hasInteractionChoice(inp.Choices, s) {
					return &proxysdk.WireRequestError{
						Code:    proxysdk.CodeInvalidParams,
						Message: fmt.Sprintf("Interaction input %s has invalid choices.", inp.ID),
					}
				}
			}
		}
	}
	return nil
}

func hasInteractionChoice(choices []proxysdk.InteractionChoice, val string) bool {
	for _, ch := range choices {
		if ch.Value == val {
			return true
		}
	}
	return false
}

func (p *Proxy) handleSessionFork(ctx context.Context, raw json.RawMessage) (proxysdk.SessionForkResult, error) {
	var params proxysdk.SessionForkParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SourceSessionID == "" || params.SourceStreamID == "" || params.SessionID == "" {
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sourceSessionId, sourceStreamId, and sessionId are required."}
	}
	mcpServers, err := parseHostServices(params.HostServices)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	src, err := p.requireOrdinaryStream(params.SourceSessionID, params.SourceStreamID)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}

	if src.toolProfile == proxysdk.HostOnly {
		return proxysdk.SessionForkResult{}, proxysdk.ErrCapabilityNotSupported("Cannot fork host_only sessions.")
	}
	forkFPBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"sourceSessionId": params.SourceSessionID,
		"sourceStreamId":  params.SourceStreamID,
		"anchor":          params.Anchor,
		"hostServices":    params.HostServices,
	})
	forkFP := string(forkFPBytes)

	p.mu.Lock()
	if prev, ok := p.forkLedger[params.SessionID]; ok {
		p.mu.Unlock()
		if prev.fingerprint != forkFP {
			return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("Fork target sessionId reused with different parameters.")
		}
		return prev.result, nil
	}
	if _, exists := p.sessions[params.SessionID]; exists {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("sessionId already exists.")
	}
	if src.activeTurn != nil && !src.activeTurn.finished {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrSessionBusy("Cannot fork while a turn is active.", true)
	}
	var origin proxysdk.ForkOrigin
	throughSource := ""
	switch params.Anchor.Type {
	case "head":
		if len(src.finishedTurns) == 0 {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("Source session has no completed turn to fork from.")
		}
		last := src.finishedTurns[len(src.finishedTurns)-1]
		throughSource = last.SourceTurnID
		origin = proxysdk.ForkOrigin{Kind: "fork", SessionID: src.id, TurnID: last.TurnID, SourceTurnID: last.SourceTurnID}
	case "turn":
		if params.Anchor.TurnID == "" || params.Anchor.SourceTurnID == "" {
			p.mu.Unlock()
			return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "anchor.turnId and anchor.sourceTurnId are required."}
		}
		throughSource = params.Anchor.SourceTurnID
		origin = proxysdk.ForkOrigin{Kind: "fork", SessionID: src.id, TurnID: params.Anchor.TurnID, SourceTurnID: params.Anchor.SourceTurnID}
	default:
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "anchor.type must be head or turn."}
	}
	srcNativeID := src.nativeSessionID
	cwd := src.cwd
	roots := append([]string(nil), src.roots...)
	p.mu.Unlock()

	targetNativeID := proxysdk.NewUUID()
	copied, err := ForkNativeSession(srcNativeID, targetNativeID, cwd, throughSource, p.getenv)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	forked := &claudeSession{
		id:              params.SessionID,
		nativeSessionID: targetNativeID,
		streamID:        proxysdk.NewUUID(),
		cwd:             cwd,
		roots:           roots,
		state:           "idle",
		mcpServers:      mcpServers,
		createdOnDisk:   copied > 0,
		createdAt:       now,
		updatedAt:       now,
	}
	forked.proc = p.newStreamProcessFor(forked)

	p.mu.Lock()
	delete(p.closedAttaches, forked.id)
	p.sessions[forked.id] = forked
	p.attachNativeReplayLocked(forked, true)
	res := proxysdk.SessionForkResult{
		Session: p.serializeSessionLocked(forked),
		Origin:  origin,
	}
	p.forkLedger[forked.id] = claudeForkLedgerEntry{fingerprint: forkFP, result: res}
	p.mu.Unlock()
	_ = ctx
	return res, nil
}

func cloneMCPServers(src []MCPServer) []MCPServer {
	if len(src) == 0 {
		return nil
	}
	out := make([]MCPServer, len(src))
	for i, s := range src {
		var hdrs map[string]string
		if len(s.Headers) > 0 {
			hdrs = make(map[string]string, len(s.Headers))
			for k, v := range s.Headers {
				hdrs[k] = v
			}
		}
		out[i] = MCPServer{Name: s.Name, URL: s.URL, Headers: hdrs}
	}
	return out
}

func (p *Proxy) handleSidechatCreate(_ context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatCreateParams
	if err := json.Unmarshal(raw, &params); err != nil || params.ParentSessionID == "" || params.ParentStreamID == "" || params.SidechatID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "parentSessionId, parentStreamId, and sidechatId are required."}
	}
	parent, err := p.requireOrdinaryStream(params.ParentSessionID, params.ParentStreamID)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}

	if parent.toolProfile == proxysdk.HostOnly {
		return proxysdk.SidechatResult{}, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	p.mu.Lock()
	if existing, ok := p.sessions[params.SidechatID]; ok {
		if existing.isSidechat && existing.parentSessionID == params.ParentSessionID {
			snap := p.serializeSidechatLocked(existing)
			p.mu.Unlock()
			return proxysdk.SidechatResult{Sidechat: snap}, nil
		}
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict("sidechatId already exists.")
	}
	if parent.activeTurn != nil && !parent.activeTurn.finished {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrSessionBusy("Side Chat requires an idle parent Session.", true)
	}
	anchor := proxysdk.SidechatAnchor{Type: "empty"}
	through := ""
	if len(parent.finishedTurns) > 0 {
		last := parent.finishedTurns[len(parent.finishedTurns)-1]
		anchor = proxysdk.SidechatAnchor{Type: "turn", TurnID: last.TurnID, SourceTurnID: last.SourceTurnID}
		through = last.SourceTurnID
	}
	parentNative := parent.nativeSessionID
	cwd := parent.cwd
	roots := append([]string(nil), parent.roots...)
	parentMCP := cloneMCPServers(parent.mcpServers)
	p.mu.Unlock()

	targetNativeID := proxysdk.NewUUID()
	copied := 0
	if through != "" {
		var ferr error
		copied, ferr = ForkNativeSession(parentNative, targetNativeID, cwd, through, p.getenv)
		if ferr != nil {
			// Fall back to empty sidechat if transcript has not flushed yet.
			copied = 0
		}
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	token, err := p.sidechat.Seal(proxysdk.SidechatResumeRecord{
		SidechatID:      params.SidechatID,
		ParentSessionID: params.ParentSessionID,
		NativeSessionID: targetNativeID,
		Anchor:          anchor,
		SessionConfig:   proxysdk.ConfigMap{"cwd": cwd},
		CreatedAt:       now,
	})
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	sc := &claudeSession{
		id:              params.SidechatID,
		nativeSessionID: targetNativeID,
		streamID:        proxysdk.NewUUID(),
		cwd:             cwd,
		roots:           roots,
		state:           "idle",
		mcpServers:      parentMCP,
		createdOnDisk:   copied > 0,
		isSidechat:      true,
		parentSessionID: params.ParentSessionID,
		resumeRef:       token,
		anchor:          anchor,
		createdAt:       now,
		updatedAt:       now,
	}
	sc.proc = p.newStreamProcessFor(sc)

	p.mu.Lock()
	p.sessions[sc.id] = sc
	snap := p.serializeSidechatLocked(sc)
	p.mu.Unlock()
	return proxysdk.SidechatResult{Sidechat: snap}, nil
}

func (p *Proxy) handleSidechatResume(_ context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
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
	if rec.SidechatID != params.SidechatID || rec.ParentSessionID != params.ParentSessionID {
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("Resume reference does not match sidechat identity.")
	}

	cwd, _ := rec.SessionConfig["cwd"].(string)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	p.mu.Lock()
	if existing, ok := p.sessions[params.SidechatID]; ok {
		snap := p.serializeSidechatLocked(existing)
		p.mu.Unlock()
		return proxysdk.SidechatResult{Sidechat: snap}, nil
	}
	var parentMCP []MCPServer
	roots := []string{cwd}
	if parent, ok := p.sessions[params.ParentSessionID]; ok && !parent.isSidechat {
		if parent.toolProfile == proxysdk.HostOnly {
			p.mu.Unlock()
			return proxysdk.SidechatResult{}, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
		}
		if parent.cwd != "" {
			cwd = parent.cwd
		}
		if len(parent.roots) > 0 {
			roots = append([]string(nil), parent.roots...)
		}
		parentMCP = cloneMCPServers(parent.mcpServers)
	}
	p.mu.Unlock()

	hasNativeTurns := CountReplayableNativeTurns(rec.NativeSessionID, cwd, p.getenv) > 0

	p.mu.Lock()
	if existing, ok := p.sessions[params.SidechatID]; ok {
		snap := p.serializeSidechatLocked(existing)
		p.mu.Unlock()
		return proxysdk.SidechatResult{Sidechat: snap}, nil
	}
	sc := &claudeSession{
		id:              params.SidechatID,
		nativeSessionID: rec.NativeSessionID,
		streamID:        proxysdk.NewUUID(),
		cwd:             cwd,
		roots:           roots,
		state:           "idle",
		mcpServers:      parentMCP,
		createdOnDisk:   hasNativeTurns,
		isSidechat:      true,
		parentSessionID: params.ParentSessionID,
		resumeRef:       params.ResumeRef.ID,
		anchor:          rec.Anchor,
		createdAt:       rec.CreatedAt,
		updatedAt:       now,
	}
	sc.proc = p.newStreamProcessFor(sc)
	p.sessions[sc.id] = sc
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

	var proc *StreamProcess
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
		if params.StreamID != "" && sc.streamID != params.StreamID {
			p.mu.Unlock()
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSessionStale("Stream is no longer active.")
		}
		sc.closed = true
		// R11-P1-2 parity: Stop any active sidechat turn and wait for its terminal
		// publication BEFORE removing stream sequencing state.
		if sc.activeTurn != nil && !sc.activeTurn.finished {
			turn := sc.activeTurn
			doneCh := turn.done
			stopProc := sc.proc
			p.mu.Unlock()
			if stopProc != nil {
				_ = stopProc.Stop()
			}
			p.finishTurnFailed(sc, turn, "Side Chat closed while turn was active.", false)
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
		proc = sc.proc
		streamID = sc.streamID
		delete(p.sessions, sc.id)
		p.mu.Unlock()
		break
	}

	if proc != nil {
		_ = proc.Stop()
	}
	if streamID != "" {
		p.orderedSink.WaitDrained(streamID)
		p.orderedSink.Delete(streamID)
		p.seqs.Delete(streamID)
	}
	// Match legacy v2-adapter.ts: Claude Code has no stable non-destructive
	// delete API for JSONL history, so invalidate Gian's resume ref and report
	// providerDataDeleted=false without unlinking native JSONL files.
	deleted := false
	if err := p.sidechat.MarkClosed(params.ResumeRef.ID, params.SidechatID, deleted); err != nil {
		return proxysdk.SidechatCloseResult{}, err
	}
	return proxysdk.SidechatCloseResult{
		OK:                  true,
		SidechatID:          params.SidechatID,
		ProviderDataDeleted: deleted,
	}, nil
}

func (p *Proxy) newStreamProcessFor(s *claudeSession) *StreamProcess {
	sp := NewStreamProcess(p.opts.BinaryPath, s.cwd, p.opts.Env, p.getenv, StreamCallbacks{
		OnTextDelta: func(itemID, delta string) {
			p.onContentDelta(s, itemID, "text", delta)
		},
		OnReasoningDelta: func(itemID, delta string) {
			p.onContentDelta(s, itemID, "reasoning", delta)
		},
		OnToolUse: func(callID, toolName string, input map[string]any) {
			p.onToolUse(s, callID, toolName, input)
		},
		OnToolProgress: func(update ToolProgressUpdate) {
			p.onToolProgress(s, update)
		},
		OnToolResult: func(callID string, output any, isError bool) {
			p.onToolResultWithMeta(s, callID, output, isError, nil)
		},
		OnToolResultMeta: func(callID string, output any, isError bool, toolUseResult any) {
			p.onToolResultWithMeta(s, callID, output, isError, toolUseResult)
		},
		OnAgentTask: func(update AgentTaskUpdate) {
			p.onAgentTask(s, update)
		},
		OnLimitEvent: func(ev map[string]any) {
			p.onLimitEvent(s, ev)
		},
		OnUnknownEvent: func(ev map[string]any) {
			p.onUnknownClaudeEvent(s, ev)
		},
		OnAutoClassifierDenied: func(action, reason string, consecutive, total int) {
			p.onAutoClassifierDenied(s, action, reason, consecutive, total)
		},
		OnAutoCircuitBreaker: func(trigger string, consecutive, total int) {
			p.onAutoCircuitBreaker(s, trigger, consecutive, total)
		},
		OnPermissionRequest: func(reqID, toolName, description string, input map[string]any) {
			p.onPermissionRequestWithMeta(s, reqID, toolName, description, input, nil, false)
		},
		OnPermissionRequestMeta: func(reqID, toolName, description string, input map[string]any, suggestions []any, managedRulesOnly bool) {
			p.onPermissionRequestWithMeta(s, reqID, toolName, description, input, suggestions, managedRulesOnly)
		},
		OnPermissionCancelled: func(reqID string) {
			p.onPermissionCancelled(s, reqID)
		},
		OnUsage: func(usage proxysdk.UsageUpdatedData) {
			p.onUsage(s, usage)
		},
		OnToolReport: func(tools *[]string) {
			p.mu.Lock()
			s.reportedTools = tools
			p.mu.Unlock()
		},
		OnDetectedModel: func(modelID string) {
			p.onDetectedModel(s, modelID)
		},
		OnTurnCompleted: func(finalText string) {
			p.onTurnCompleted(s, finalText)
		},
		OnTurnFailed: func(errMsg string, retryable bool) {
			p.mu.Lock()
			turn := s.activeTurn
			p.mu.Unlock()
			if turn != nil {
				p.finishTurnFailed(s, turn, errMsg, retryable)
			}
		},
	})
	sp.hostOnly = s.toolProfile == proxysdk.HostOnly
	sp.hostServers = s.mcpServers
	if len(p.opts.CustomArgs) > 0 {
		sp.SetCustomArgs(p.opts.CustomArgs)
	}
	if p.opts.IdleTimeout != nil {
		sp.SetIdleTimeout(*p.opts.IdleTimeout)
	}
	return sp
}

func (p *Proxy) onDetectedModel(s *claudeSession, modelID string) {
	p.mu.Lock()
	s.detectedModel = modelID
	changed := p.capsLoaded && LabelDefaultModel(p.caps.Models, modelID)
	rev := p.catalog.CatalogRevision
	p.mu.Unlock()
	if changed {
		p.notifier.CatalogChanged("default-model", rev)
	}
}

func (p *Proxy) onAgentTask(s *claudeSession, update AgentTaskUpdate) {
	if update.TaskID == "" {
		return
	}
	state := "running"
	actStatus := "running"
	switch update.Status {
	case "done", "completed":
		state = "completed"
		actStatus = "succeeded"
	case "error", "failed":
		state = "failed"
		actStatus = "failed"
	case "interrupted":
		state = "interrupted"
		actStatus = "cancelled"
	}
	safeDesc := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.Description), eventorder.MaxWireLabelBytes)
	title := safeDesc
	if strings.TrimSpace(title) == "" {
		title = "Agent"
	}
	safeAgentType := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.AgentType), eventorder.MaxWireLabelBytes)
	safeSummary := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.Summary), eventorder.MaxWireDescBytes)
	safeText := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.Text), eventorder.MaxWireDescBytes)
	safeLastTool := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.LastToolName), eventorder.MaxWireLabelBytes)
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	if turn.agentOpen == nil {
		turn.agentOpen = make(map[string]agentActivityMeta)
	}
	if prev, ok := turn.agentOpen[update.TaskID]; ok {
		if title == "Agent" && prev.title != "" {
			title = prev.title
		}
		if safeAgentType == "" && prev.agentType != "" {
			safeAgentType = prev.agentType
		}
	}
	if state == "running" {
		turn.agentOpen[update.TaskID] = agentActivityMeta{title: title, agentType: safeAgentType}
	} else {
		delete(turn.agentOpen, update.TaskID)
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	data := map[string]any{
		"agentId": update.TaskID,
		"state":   state,
	}
	if safeAgentType != "" {
		data["displayName"] = safeAgentType
	}
	output := safeSummary
	if output == "" {
		output = safeText
	}
	if output != "" {
		data["output"] = output
	}
	if safeLastTool != "" {
		data["lastToolName"] = safeLastTool
	}
	if len(update.Usage) > 0 {
		data["usage"] = proxysdk.RedactToolValue(update.Usage)
	}
	actSummary := safeSummary
	if actSummary == "" && safeLastTool != "" {
		actSummary = "Running " + safeLastTool
	} else if actSummary == "" && safeText != "" {
		actSummary = safeText
	}
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: update.TaskID,
		Kind:       "agent",
		Title:      title,
		Status:     actStatus,
		Summary:    actSummary,
		Presentation: proxysdk.ActivityPresentation{
			Type: "agent",
			Data: proxysdk.BoundPresentationData("agent", data, proxysdk.MaxActivityJSONBytes),
		},
	})
}

func (p *Proxy) onUnknownClaudeEvent(s *claudeSession, ev map[string]any) {
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	evType, _ := ev["type"].(string)
	if evType == "" {
		evType = "unknown"
	}
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: proxysdk.NewUUID(),
		Kind:       "claude." + evType,
		Title:      "Claude event: " + evType,
		Status:     "succeeded",
		Presentation: proxysdk.ActivityPresentation{
			Type: "generic",
			Tone: "info",
		},
		Details: map[string]any{
			"event": proxysdk.BoundJSONField(ev, proxysdk.MaxActivityJSONBytes),
		},
	})
}

func (p *Proxy) onAutoClassifierDenied(s *claudeSession, action, reason string, consecutive, total int) {
	_, _ = consecutive, total
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	msg := reason
	if msg == "" {
		msg = action
	}
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: proxysdk.NewUUID(),
		Kind:       "notice",
		Title:      "Action blocked",
		Status:     "succeeded",
		Presentation: proxysdk.ActivityPresentation{
			Type: "notice",
			Tone: "warning",
			Data: map[string]any{
				"message": msg,
				"code":    "CLAUDE_AUTO_CLASSIFIER_DENIED",
			},
		},
	})
}

func (p *Proxy) onAutoCircuitBreaker(s *claudeSession, trigger string, consecutive, total int) {
	_, _ = consecutive, total
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	if trigger == "" {
		trigger = "limit"
	}
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: proxysdk.NewUUID(),
		Kind:       "notice",
		Title:      "Automatic execution stopped",
		Status:     "succeeded",
		Presentation: proxysdk.ActivityPresentation{
			Type: "notice",
			Tone: "danger",
			Data: map[string]any{
				"message": fmt.Sprintf("Claude stopped after repeated blocked actions (%s).", trigger),
				"code":    "CLAUDE_AUTO_CIRCUIT_BREAKER",
			},
		},
	})
}

// claudeSegmentCID encodes (baseID, seg) injectively so native item IDs can
// never collide with generated segment IDs (R12-P1-2 parity).
func claudeSegmentCID(baseID string, seg int) string {
	if seg < 0 {
		seg = 0
	}
	return fmt.Sprintf("cc:v2:%s|%d", eventorder.EncodeInjectiveIDPart(baseID), seg+1)
}

func (p *Proxy) onContentDelta(s *claudeSession, itemID, kind, delta string) {
	if delta == "" {
		return
	}
	chunks := eventorder.SplitContentForFrameBudget(delta, eventorder.MaxContentFrameJSONBytes)
	for _, chunk := range chunks {
		chunkJSON := eventorder.JsonEncodedStringLen(chunk)
		var (
			closeCID  string
			closeText string
			emitCID   string
			scope     proxysdk.TurnScope
		)
		p.mu.Lock()
		turn := s.activeTurn
		if turn == nil || turn.finished {
			p.mu.Unlock()
			return
		}
		if turn.contentSeg == nil {
			turn.contentSeg = make(map[string]int)
		}
		if turn.contentJSONLen == nil {
			turn.contentJSONLen = make(map[string]int)
		}
		seg := turn.contentSeg[itemID]
		cid := claudeSegmentCID(itemID, seg)
		curJSON := turn.contentJSONLen[cid]
		// P1-5: Rotate content block before accumulated content.completed would exceed frame budget.
		if curJSON > 0 && curJSON+chunkJSON > eventorder.MaxContentFrameJSONBytes {
			closeCID = cid
			closeText = turn.contentText[cid]
			delete(turn.contentOpen, cid)
			delete(turn.contentText, cid)
			delete(turn.contentJSONLen, cid)
			seg++
			turn.contentSeg[itemID] = seg
			cid = claudeSegmentCID(itemID, seg)
			curJSON = 0
		}
		turn.contentOpen[cid] = kind
		turn.contentText[cid] += chunk
		if curJSON == 0 {
			turn.contentJSONLen[cid] = chunkJSON
		} else {
			turn.contentJSONLen[cid] = curJSON + chunkJSON - 2
		}
		emitCID = cid
		scope = proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		p.mu.Unlock()

		if closeCID != "" {
			p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
				ContentID: closeCID,
				Kind:      kind,
				Format:    claudeContentFormat(kind),
				Content:   closeText,
			})
		}
		p.notifier.ContentDelta(scope, proxysdk.ContentDeltaData{
			ContentID: emitCID,
			Kind:      kind,
			Format:    claudeContentFormat(kind),
			Delta:     chunk,
		})
	}
}

func (p *Proxy) onToolUse(s *claudeSession, callID, toolName string, input map[string]any) {
	if toolName == "AskUserQuestion" || toolName == "ExitPlanMode" {
		return
	}
	// R13-P1-3: Always encode tool call IDs into disjoint tagged namespaces.
	wireCallID := eventorder.EncodeDisjointWireID("cc-tc", callID)
	safeTool := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(toolName), eventorder.MaxWireLabelBytes)
	if strings.TrimSpace(safeTool) == "" {
		safeTool = "Tool"
	}
	safeInput := proxysdk.RedactToolValue(input)
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	turn.toolOpen[wireCallID] = safeTool
	if isClaudeFileEditTool(toolName) {
		if turn.toolEdits == nil {
			turn.toolEdits = make(map[string]claudePendingEdit)
		}
		turn.toolEdits[wireCallID] = claudePendingEdit{toolName: toolName, input: input}
	}
	nativeSessionID := s.nativeSessionID
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: wireCallID,
		Kind:       "tool",
		Title:      safeTool,
		Status:     "running",
		Presentation: proxysdk.ActivityPresentation{
			Type: "tool",
			Data: proxysdk.BoundPresentationData("tool", map[string]any{"name": safeTool, "input": safeInput}, proxysdk.MaxActivityJSONBytes),
		},
	})
	if planData, ok := extractClaudePlanUpdate(nativeSessionID, toolName, input); ok {
		p.notifier.PlanUpdated(scope, planData)
	}
}

func (p *Proxy) onToolProgress(s *claudeSession, update ToolProgressUpdate) {
	if update.ToolUseID == "" {
		return
	}
	wireCallID := eventorder.EncodeDisjointWireID("cc-tc", update.ToolUseID)
	safeTool := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.ToolName), eventorder.MaxWireLabelBytes)
	safeDesc := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.Description), eventorder.MaxWireDescBytes)
	safeText := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(update.Text), eventorder.MaxWireDescBytes)

	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	existingName, tracked := turn.toolOpen[wireCallID]
	// Ignore empty no-op heartbeats for untracked tool IDs so subagent or
	// placeholder heartbeats never create orphaned unnamed tool rows.
	if !tracked && safeTool == "" && safeDesc == "" && safeText == "" && !update.HasElapsed {
		p.mu.Unlock()
		return
	}
	title := existingName
	if title == "" {
		title = safeTool
	}
	if strings.TrimSpace(title) == "" {
		title = "Tool"
	}
	if !tracked {
		turn.toolOpen[wireCallID] = title
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	summary := safeText
	if summary == "" {
		summary = safeDesc
	}
	if summary == "" && update.HasElapsed {
		summary = fmt.Sprintf("Running (%ds)", update.ElapsedTimeSeconds)
	}
	data := map[string]any{"name": title}
	if summary != "" {
		data["progress"] = summary
	}
	if update.HasElapsed {
		data["elapsedSeconds"] = update.ElapsedTimeSeconds
	}
	if update.Heartbeat {
		data["heartbeat"] = true
	}
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: wireCallID,
		Kind:       "tool",
		Title:      title,
		Status:     "running",
		Summary:    summary,
		Presentation: proxysdk.ActivityPresentation{
			Type: "tool",
			Data: proxysdk.BoundPresentationData("tool", data, proxysdk.MaxActivityJSONBytes),
		},
	})
}

func (p *Proxy) onToolResult(s *claudeSession, callID string, output any, isError bool) {
	p.onToolResultWithMeta(s, callID, output, isError, nil)
}

func (p *Proxy) onToolResultWithMeta(s *claudeSession, callID string, output any, isError bool, toolUseResult any) {
	wireCallID := eventorder.EncodeDisjointWireID("cc-tc", callID)
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	toolName, tracked := turn.toolOpen[wireCallID]
	delete(turn.toolOpen, wireCallID)
	pendingEdit, hasEdit := turn.toolEdits[wireCallID]
	delete(turn.toolEdits, wireCallID)
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()
	if !tracked {
		return
	}
	status := "succeeded"
	if isError {
		status = "failed"
	}
	safeOutput := proxysdk.RedactToolValue(output)
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: wireCallID,
		Kind:       "tool",
		Title:      toolName,
		Status:     status,
		Presentation: proxysdk.ActivityPresentation{
			Type: "tool",
			Data: proxysdk.BoundPresentationData("tool", map[string]any{"name": toolName, "output": safeOutput}, proxysdk.MaxActivityJSONBytes),
		},
	})
	if !isError && hasEdit {
		if diffData, ok := buildClaudeDiffUpdate(callID, pendingEdit.toolName, pendingEdit.input, toolUseResult); ok {
			p.notifier.DiffUpdated(scope, diffData)
		}
	}
}

func (p *Proxy) onPermissionRequest(s *claudeSession, reqID, toolName, description string, input map[string]any) {
	p.onPermissionRequestWithMeta(s, reqID, toolName, description, input, nil, false)
}

func (p *Proxy) onPermissionRequestWithMeta(s *claudeSession, reqID, toolName, description string, input map[string]any, suggestions []any, managedRulesOnly bool) {
	_ = suggestions
	// R13-P1-2 & R13-P1-3: Use disjoint tagged wire ID for interactionId.
	interactionID := eventorder.EncodeDisjointWireID("cc-int", reqID)

	inputs, inputKeyMap, choiceValMap := buildQuestionInputs(input)
	if inputs == nil {
		inputs = []proxysdk.InteractionInput{}
	}
	isQuestion := toolName == "AskUserQuestion" || len(inputs) > 0

	var actions []proxysdk.InteractionAction
	presKind := "permission"
	presTone := "warning"
	if isQuestion {
		presKind = "question"
		presTone = "neutral"
		actions = []proxysdk.InteractionAction{
			{ID: "allow_once", Label: "Submit", Style: "primary"},
			{ID: "reject_once", Label: "Cancel", Style: "danger"},
		}
	} else if managedRulesOnly {
		actions = []proxysdk.InteractionAction{
			{ID: "allow_once", Label: "Allow once", Style: "primary"},
			{ID: "reject_once", Label: "Reject", Style: "danger"},
		}
	} else {
		actions = []proxysdk.InteractionAction{
			{ID: "allow_once", Label: "Allow once", Style: "primary"},
			{ID: "allow_session", Label: "Allow for this session", Style: "secondary"},
			{ID: "reject_once", Label: "Reject", Style: "danger"},
		}
	}

	safeTool := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(toolName), eventorder.MaxWireLabelBytes)
	title := "Review request"
	if strings.TrimSpace(safeTool) != "" {
		title = fmt.Sprintf("%s requires approval", safeTool)
	}
	inputPreview := ""
	if input != nil {
		if raw, err := proxysdk.MarshalCompactJSON(proxysdk.RedactToolValue(input)); err == nil {
			inputPreview = string(raw)
		}
	}
	reqData, fitOK := eventorder.BoundInteractionRequest(proxysdk.InteractionRequestedData{
		InteractionID: interactionID,
		Title:         title,
		Description:   proxysdk.RedactToolText(description),
		Presentation:  proxysdk.InteractionPresentation{Kind: presKind, Tone: presTone},
		Inputs:        inputs,
		Actions:       actions,
		Context: map[string]any{
			"subject": map[string]any{
				"toolName":     safeTool,
				"inputPreview": inputPreview,
			},
		},
	}, eventorder.MaxInteractionPayloadJSONBytes)
	if !fitOK {
		// R14-P1-3: Fail closed cleanly without advertising a truncated interaction or
		// submitting partial native answers. Schedule/emit turn.failed BEFORE denying
		// the native control request so a racing CLI result cannot override failure.
		p.mu.Lock()
		turn := s.activeTurn
		proc := s.proc
		p.mu.Unlock()
		if turn != nil {
			p.finishTurnFailed(s, turn, "Interaction request exceeds protocol frame budget and cannot be represented without dropping decisions.", false)
		}
		if proc != nil {
			_ = proc.RespondPermission(reqID, "deny", nil, "Interaction request exceeds protocol frame budget.")
		}
		return
	}

	actionSet := make(map[string]bool, len(reqData.Actions))
	for _, a := range reqData.Actions {
		actionSet[a.ID] = true
	}

	p.mu.Lock()
	turn := s.activeTurn
	proc := s.proc
	if turn == nil || turn.finished || turn.interrupted || turn.deferredDone {
		p.mu.Unlock()
		if proc != nil {
			_ = proc.RespondPermission(reqID, "deny", nil, "The turn is no longer active.")
		}
		return
	}

	pi := &pendingInteraction{
		interactionID: interactionID,
		reqID:         reqID,
		toolName:      toolName,
		actionIDs:     actionSet,
		inputs:        append([]proxysdk.InteractionInput(nil), reqData.Inputs...),
		inputKeyMap:   inputKeyMap,
		choiceValMap:  choiceValMap,
	}
	turn.interactions[interactionID] = pi
	p.interactions[interactionID] = s
	s.state = "waiting_interaction"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	if turn.publishingStart {
		turn.deferredPerms = append(turn.deferredPerms, &claudeDeferredPerm{
			scope: scope,
			intID: interactionID,
			reqID: reqID,
			data:  reqData,
		})
		p.mu.Unlock()
		return
	}
	pubDone := make(chan struct{})
	pi.publishing = true
	pi.pubDone = pubDone
	turn.publishingResp++
	p.mu.Unlock()

	// P1-1: Allocate and publish InteractionRequested while pi.publishing=true, pi.published=false
	// so any concurrent interrupt defers interaction.resolved until strictly AFTER this returns.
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
	emitWaiting := !emitDeferredCancel && s.activeTurn == turn && !turn.finished && !turn.interrupted && !turn.deferredDone &&
		s.state == "waiting_interaction" && hasPendingClaudeInteractionLocked(turn)
	var waitAvail map[string]proxysdk.AvailableAction
	if emitWaiting && !s.isSidechat {
		waitAvail = p.availableActionsLocked(s)
	}
	p.mu.Unlock()

	if emitDeferredCancel {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: interactionID,
			Outcome:       cancelOutcome,
		})
		// R11-P1-3: Wait for actual publication before forwarding deny to Claude CLI.
		p.orderedSink.WaitPublished(s.streamID)
		if proc != nil {
			_ = proc.RespondPermission(reqID, "deny", nil, "The turn was interrupted.")
		}
	} else if emitWaiting {
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State:            "waiting_interaction",
			AvailableActions: waitAvail,
			UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	p.releaseClaudePublishFence(s, turn)
}

func (p *Proxy) releaseClaudePublishFence(s *claudeSession, turn *activeTurn) {
	p.mu.Lock()
	turn.publishingResp--
	runDeferred := !turn.publishingStart && turn.publishingResp == 0 && turn.deferredDone && !turn.finished && s.activeTurn == turn
	failed := turn.deferredFailed
	finalText := turn.deferredFinalText
	errMsg := turn.deferredErrMsg
	retryable := turn.deferredRetryable
	p.mu.Unlock()
	if runDeferred {
		if failed {
			p.finishTurnFailed(s, turn, errMsg, retryable)
		} else {
			p.onTurnCompleted(s, finalText)
		}
	}
}

func (p *Proxy) onPermissionCancelled(s *claudeSession, reqID string) {
	interactionID := eventorder.EncodeDisjointWireID("cc-int", reqID)
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil {
		p.mu.Unlock()
		return
	}
	pi, ok := turn.interactions[interactionID]
	if !ok || pi.reqID != reqID || pi.resolvedEmit {
		p.mu.Unlock()
		return
	}
	pi.resolved = true
	delete(p.interactions, interactionID)
	if pi.publishing && !pi.published {
		pi.cancelOutcome = "cancelled"
		p.mu.Unlock()
		return
	}
	published := pi.published
	if published {
		pi.resolvedEmit = true
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	if published {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: interactionID,
			Outcome:       "cancelled",
		})
	}
}

func (p *Proxy) onUsage(s *claudeSession, usage proxysdk.UsageUpdatedData) {
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	if turn.isCompact {
		// Suppress pre-compact assistant/result context numerators during /compact
		// while preserving conversation deltas.
		usage.HasContext = false
		usage.Context = nil
		if usage.Conversation == nil {
			p.mu.Unlock()
			return
		}
	}
	if usage.Context != nil && usage.Context.Window == nil {
		effectiveModel := s.detectedModel
		if effectiveModel == "" && s.proc != nil {
			effectiveModel = s.proc.DetectedModel()
		}
		if effectiveModel == "" {
			effectiveModel = turn.requestedModel
		}
		if w := inferContextWindow(effectiveModel); w != nil {
			ctxCopy := *usage.Context
			ctxCopy.Window = w
			usage.Context = &ctxCopy
		}
	}
	if usage.Conversation != nil && usage.Conversation.Mode == "delta" {
		if turn.conversationDeltaSteps == nil {
			turn.conversationDeltaSteps = make(map[string]bool)
		}
		if turn.conversationDeltaSteps[usage.StepID] {
			usage.Conversation = nil
			if !usage.HasContext && usage.Context == nil {
				p.mu.Unlock()
				return
			}
		} else {
			turn.conversationDeltaSteps[usage.StepID] = true
		}
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()
	p.notifier.TurnUsageUpdated(scope, usage)
}

func (p *Proxy) onTurnCompleted(s *claudeSession, finalText string) {
	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	if turn.publishingStart || turn.publishingResp > 0 {
		if !(turn.deferredDone && turn.deferredFailed) {
			turn.deferredDone = true
			turn.deferredFailed = false
			turn.deferredFinalText = finalText
		}
		p.mu.Unlock()
		return
	}
	turn.finished = true
	s.activeTurn = nil
	p.beginClaudeTerminalPubLocked(s)
	s.state = "idle"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	s.finishedTurns = append(s.finishedTurns, proxysdk.ForkBoundary{
		TurnID:       turn.turnID,
		SourceTurnID: turn.sourceTurnID,
	})
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	openContent := turn.contentOpen
	openText := turn.contentText
	openTools := turn.toolOpen
	openAgents := turn.agentOpen
	interrupted := turn.interrupted
	watcher := s.historyWatcher
	var avail map[string]proxysdk.AvailableAction
	if !s.isSidechat {
		avail = p.availableActionsLocked(s)
	}
	var toResolve []string
	for id, pi := range turn.interactions {
		delete(p.interactions, id)
		pi.resolved = true
		if pi.published && !pi.resolvedEmit {
			pi.resolvedEmit = true
			toResolve = append(toResolve, id)
		}
	}
	slices.Sort(toResolve)
	p.mu.Unlock()
	defer func() {
		p.orderedSink.WaitPublished(s.streamID)
		p.endClaudeTerminalPub(s)
		if turn.done != nil {
			close(turn.done)
		}
		p.rebaseHistory(s)
		if watcher != nil {
			watcher.Resume()
		}
	}()
	for _, intID := range toResolve {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       "cancelled",
		})
	}

	if finalText != "" && len(openContent) == 0 {
		for idx, segText := range eventorder.SplitContentForFrameBudget(finalText, eventorder.MaxContentFrameJSONBytes) {
			cid := claudeSegmentCID("reply-"+turn.turnID, idx)
			p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
				ContentID: cid,
				Kind:      "text",
				Format:    "markdown",
				Content:   segText,
			})
		}
	} else {
		for cid, kind := range openContent {
			p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
				ContentID: cid,
				Kind:      kind,
				Format:    claudeContentFormat(kind),
				Content:   openText[cid],
			})
		}
	}
	for callID, toolName := range openTools {
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID: callID,
			Kind:       "tool",
			Title:      toolName,
			Status:     "cancelled",
			Presentation: proxysdk.ActivityPresentation{
				Type: "tool",
				Data: map[string]any{"name": toolName},
			},
		})
	}
	for agentID, meta := range openAgents {
		finalState := "completed"
		finalStatus := "succeeded"
		if interrupted {
			finalState = "interrupted"
			finalStatus = "cancelled"
		}
		data := map[string]any{"agentId": agentID, "state": finalState}
		if meta.agentType != "" {
			data["displayName"] = meta.agentType
		}
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID: agentID,
			Kind:       "agent",
			Title:      meta.title,
			Status:     finalStatus,
			Presentation: proxysdk.ActivityPresentation{
				Type: "agent",
				Data: data,
			},
		})
	}
	stopReason := "completed"
	if interrupted {
		stopReason = "interrupted"
	}
	p.notifier.TurnCompleted(scope, stopReason)
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
		State:            "idle",
		AvailableActions: avail,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func (p *Proxy) finishTurnCancelledForClose(s *claudeSession, turn *activeTurn) {
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	if turn.publishingStart || turn.publishingResp > 0 {
		if !(turn.deferredDone && turn.deferredFailed) {
			turn.deferredDone = true
			turn.deferredFailed = false
			turn.deferredFinalText = ""
		}
		p.mu.Unlock()
		return
	}
	turn.finished = true
	s.activeTurn = nil
	p.beginClaudeTerminalPubLocked(s)
	s.state = "idle"
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	openContent := turn.contentOpen
	openText := turn.contentText
	openTools := turn.toolOpen
	openAgents := turn.agentOpen
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	var toResolve []string
	for id, pi := range turn.interactions {
		delete(p.interactions, id)
		pi.resolved = true
		if pi.published && !pi.resolvedEmit {
			pi.resolvedEmit = true
			toResolve = append(toResolve, id)
		}
	}
	slices.Sort(toResolve)
	p.mu.Unlock()
	defer func() {
		p.orderedSink.WaitPublished(s.streamID)
		p.endClaudeTerminalPub(s)
		if turn.done != nil {
			close(turn.done)
		}
	}()

	for _, intID := range toResolve {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       "turn_ended",
		})
	}
	for cid, kind := range openContent {
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: cid,
			Kind:      kind,
			Format:    claudeContentFormat(kind),
			Content:   openText[cid],
		})
	}
	for callID, toolName := range openTools {
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID: callID,
			Kind:       "tool",
			Title:      toolName,
			Status:     "cancelled",
			Presentation: proxysdk.ActivityPresentation{
				Type: "tool",
				Data: map[string]any{"name": toolName},
			},
		})
	}
	for agentID, meta := range openAgents {
		data := map[string]any{"agentId": agentID, "state": "interrupted"}
		if meta.agentType != "" {
			data["displayName"] = meta.agentType
		}
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID: agentID,
			Kind:       "agent",
			Title:      meta.title,
			Status:     "cancelled",
			Presentation: proxysdk.ActivityPresentation{
				Type: "agent",
				Data: data,
			},
		})
	}
	p.notifier.TurnCompleted(scope, "cancelled")
}

func (p *Proxy) finishTurnFailed(s *claudeSession, turn *activeTurn, errMsg string, retryable bool) {
	p.mu.Lock()
	if s.activeTurn != turn || turn.finished {
		p.mu.Unlock()
		return
	}
	if turn.publishingStart || turn.publishingResp > 0 {
		turn.deferredDone = true
		turn.deferredFailed = true
		turn.deferredErrMsg = errMsg
		turn.deferredRetryable = retryable
		p.mu.Unlock()
		return
	}
	turn.finished = true
	s.activeTurn = nil
	p.beginClaudeTerminalPubLocked(s)
	s.state = "idle"
	s.lastError = &errMsg
	s.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	openContent := turn.contentOpen
	openText := turn.contentText
	openTools := turn.toolOpen
	openAgents := turn.agentOpen
	watcher := s.historyWatcher
	var avail map[string]proxysdk.AvailableAction
	if !s.isSidechat {
		avail = p.availableActionsLocked(s)
	}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	var toResolve []string
	for id, pi := range turn.interactions {
		delete(p.interactions, id)
		pi.resolved = true
		if pi.published && !pi.resolvedEmit {
			pi.resolvedEmit = true
			toResolve = append(toResolve, id)
		}
	}
	slices.Sort(toResolve)
	p.mu.Unlock()
	defer func() {
		p.orderedSink.WaitPublished(s.streamID)
		p.endClaudeTerminalPub(s)
		if turn.done != nil {
			close(turn.done)
		}
		p.rebaseHistory(s)
		if watcher != nil {
			watcher.Resume()
		}
	}()

	// R9-P1-4: Resolve open published interactions and close open content streams
	// and running tools strictly BEFORE turn.failed.
	for _, intID := range toResolve {
		p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
			InteractionID: intID,
			Outcome:       "runtime_ended",
		})
	}
	for cid, kind := range openContent {
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: cid,
			Kind:      kind,
			Format:    claudeContentFormat(kind),
			Content:   openText[cid],
		})
	}
	for callID, toolName := range openTools {
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID: callID,
			Kind:       "tool",
			Title:      toolName,
			Status:     "failed",
			Presentation: proxysdk.ActivityPresentation{
				Type: "tool",
				Data: map[string]any{"name": toolName},
			},
		})
	}
	for agentID, meta := range openAgents {
		data := map[string]any{"agentId": agentID, "state": "failed"}
		if meta.agentType != "" {
			data["displayName"] = meta.agentType
		}
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID: agentID,
			Kind:       "agent",
			Title:      meta.title,
			Status:     "failed",
			Presentation: proxysdk.ActivityPresentation{
				Type: "agent",
				Data: data,
			},
		})
	}

	code := proxysdk.DomainRuntimeError
	if authErrRe.MatchString(errMsg) {
		code = proxysdk.DomainRuntimeAuthRequired
	}
	p.notifier.TurnFailed(scope, proxysdk.RuntimeErrorData{
		DomainCode: code,
		Message:    errMsg,
		Retryable:  retryable,
		Details:    map[string]any{},
	})
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
		State:            "idle",
		LastError:        &errMsg,
		AvailableActions: avail,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func (p *Proxy) requireOrdinaryStream(sessionID, streamID string) (*claudeSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, closed := p.closedAttaches[sessionID]; closed {
		return nil, proxysdk.ErrSessionClosed("Session is closed.")
	}
	s, ok := p.sessions[sessionID]
	if !ok || s.isSidechat {
		return nil, proxysdk.ErrSessionNotFound(fmt.Sprintf("Session %s is not attached.", sessionID))
	}
	if s.streamID != streamID {
		return nil, proxysdk.ErrSessionStale(fmt.Sprintf("Stream %s is no longer active.", streamID))
	}
	return s, nil
}

func (p *Proxy) requireAnyStream(sessionID, streamID string) (*claudeSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, closed := p.closedAttaches[sessionID]; closed {
		return nil, proxysdk.ErrSessionClosed("Session is closed.")
	}
	s, ok := p.sessions[sessionID]
	if !ok {
		return nil, proxysdk.ErrSessionNotFound(fmt.Sprintf("Session %s is not attached.", sessionID))
	}
	if s.streamID != streamID {
		return nil, proxysdk.ErrSessionStale(fmt.Sprintf("Stream %s is no longer active.", streamID))
	}
	return s, nil
}

func (p *Proxy) availableActionsLocked(s *claudeSession) map[string]proxysdk.AvailableAction {
	busy := (s.activeTurn != nil && !s.activeTurn.finished) || s.state != "idle"
	hasBoundary := len(s.finishedTurns) > 0
	historyEmpty := len(s.replayEvents) == 0
	reason := "No stable terminal turn is available in this attach generation."
	if busy {
		reason = "Wait for the active turn to finish."
	}
	action := func(enabled bool) proxysdk.AvailableAction {
		if enabled {
			return proxysdk.AvailableAction{Enabled: true}
		}
		return proxysdk.AvailableAction{Enabled: false, Reason: reason}
	}
	return map[string]proxysdk.AvailableAction{
		"sidechat.create":     action(!busy && (hasBoundary || historyEmpty)),
		"session.fork":        action(!busy && hasBoundary),
		"session.fork.atTurn": action(!busy && hasBoundary),
	}
}

func (p *Proxy) serializeSessionLocked(s *claudeSession) proxysdk.Session {
	return proxysdk.Session{
		ToolProfile:      s.toolProfile,
		ReportedTools:    s.reportedTools,
		ID:               s.id,
		NativeSession:    &proxysdk.NativeSessionID{ID: s.nativeSessionID},
		StreamID:         s.streamID,
		State:            s.state,
		SessionConfig:    proxysdk.ConfigMap{},
		LastError:        s.lastError,
		AvailableActions: p.availableActionsLocked(s),
		CreatedAt:        s.createdAt,
		UpdatedAt:        s.updatedAt,
	}
}

func (p *Proxy) serializeSidechatLocked(s *claudeSession) proxysdk.SideChatSnapshot {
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

// buildQuestionInputs maps Claude AskUserQuestion items into bounded wire inputs
// with compact, collision-free reversible wire->native ID and choice maps (R13-P1-2).
func buildQuestionInputs(payload map[string]any) ([]proxysdk.InteractionInput, map[string]string, map[string]map[string]string) {
	rawQs, _ := payload["questions"].([]any)
	inputs := make([]proxysdk.InteractionInput, 0, len(rawQs))
	keyMap := make(map[string]string, len(rawQs))
	choiceMap := make(map[string]map[string]string)
	for _, rq := range rawQs {
		q, _ := rq.(map[string]any)
		if q == nil {
			continue
		}
		nativeLabel, _ := q["question"].(string)
		if nativeLabel == "" {
			nativeLabel, _ = q["header"].(string)
		}
		if nativeLabel == "" {
			continue
		}
		desc := ""
		if h, ok := q["header"].(string); ok && h != nativeLabel {
			desc = eventorder.BoundWireStringJSON(h, eventorder.MaxWireDescBytes)
		}
		wireInputID := fmt.Sprintf("q-%d", len(inputs)+1)
		keyMap[wireInputID] = nativeLabel

		rawOpts, _ := q["options"].([]any)
		var choices []proxysdk.InteractionChoice
		usedChoiceVals := make(map[string]bool)
		valMap := make(map[string]string)
		for _, ro := range rawOpts {
			o, _ := ro.(map[string]any)
			if o == nil {
				continue
			}
			nativeVal, _ := o["label"].(string)
			if nativeVal == "" {
				nativeVal, _ = o["value"].(string)
			}
			if nativeVal == "" {
				continue
			}
			wireVal := nativeVal
			if len(wireVal) > 64 || eventorder.JsonEncodedStringLen(wireVal) > 64 || usedChoiceVals[wireVal] {
				wireVal = fmt.Sprintf("opt-%d", len(choices)+1)
				for usedChoiceVals[wireVal] {
					wireVal += "_"
				}
			}
			usedChoiceVals[wireVal] = true
			valMap[wireVal] = nativeVal
			choices = append(choices, proxysdk.InteractionChoice{
				Value:       wireVal,
				DisplayName: eventorder.BoundWireStringJSON(nativeVal, eventorder.MaxWireLabelBytes),
			})
		}
		if len(valMap) > 0 {
			choiceMap[wireInputID] = valMap
		}
		multi, _ := q["multiSelect"].(bool)
		if !multi {
			multi, _ = q["allow_multiple"].(bool)
		}
		itype := "text"
		if len(choices) > 0 {
			if multi {
				itype = "multi_select"
			} else {
				itype = "single_select"
			}
		}
		inputs = append(inputs, proxysdk.InteractionInput{
			ID:          wireInputID,
			Type:        itype,
			Label:       eventorder.BoundWireStringJSON(nativeLabel, eventorder.MaxWireLabelBytes),
			Required:    false,
			Description: desc,
			Choices:     choices,
		})
	}
	return inputs, keyMap, choiceMap
}

func flattenInteractionValues(values map[string]any, keyMap map[string]string, choiceMap map[string]map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		nativeKey := k
		if nk, ok := keyMap[k]; ok && nk != "" {
			nativeKey = nk
		}
		cMap := choiceMap[k]
		mapVal := func(s string) string {
			if cMap != nil {
				if nv, ok := cMap[s]; ok {
					return nv
				}
			}
			return s
		}
		switch val := v.(type) {
		case string:
			out[nativeKey] = mapVal(val)
		case []any:
			var parts []string
			for _, elem := range val {
				if s, ok := elem.(string); ok {
					parts = append(parts, mapVal(s))
				}
			}
			if len(parts) > 0 {
				out[nativeKey] = strings.Join(parts, ", ")
			}
		}
	}
	return out
}

func extraDirectories(cwd string, roots []string, items []proxysdk.InputItem) []string {
	cleanCWD := filepath.Clean(cwd)
	var extra []string
	add := func(dir string) {
		clean := filepath.Clean(dir)
		if clean != "" && clean != cleanCWD && !slices.Contains(extra, clean) {
			extra = append(extra, clean)
		}
	}
	for _, r := range roots {
		add(r)
	}
	for _, item := range items {
		if (item.Type != "localFile" && item.Type != "localImage") || strings.TrimSpace(item.Path) == "" {
			continue
		}
		abs := item.Path
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cwd, abs)
		}
		add(filepath.Dir(abs))
	}
	return extra
}
