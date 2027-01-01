package antigravity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	defaultMaxNativeSessions     = 32
	boundedSessionCreateTimeout  = 26 * time.Second
	defaultColdStartModelWait    = 16 * time.Second
	defaultColdStartModeWait     = 5 * time.Second
	defaultColdStartPollInterval = 1500 * time.Millisecond
	defaultConfigRefreshTimeout  = 10 * time.Second
	modeHydrationDeadlineReserve = 3 * time.Second
	minColdStartRetryBudget      = 4 * time.Second
	defaultSteerAcceptWait       = 15 * time.Second
	defaultCancelTimeout         = 10 * time.Second
	maxImageBytes                = 20 * 1024 * 1024
)

// ProxyOptions configures the Antigravity gian.proxy handler.
type ProxyOptions struct {
	BinaryPath            string
	DataDir               string
	SelfExecutable        string
	ExtraArgs             []string
	Env                   []string
	Getenv                func(string) string
	Emit                  proxysdk.NotificationSink
	MaxNativeSessions     int
	Qualification         *QualificationConfig
	OSUserHome            string
	CreateTimeout         time.Duration
	LaunchConfirmTimeout  time.Duration
	ColdStartModelWait    time.Duration
	ColdStartModeWait     time.Duration
	ColdStartPollInterval time.Duration
	ConfigRefreshTimeout  time.Duration
	SteerAcceptWait       time.Duration
	CancelTimeout         time.Duration
}

type nativeLaneKey struct {
	laneKey  string
	nativeID string
}

type nativeGenKey struct {
	laneKey  string
	gen      int64
	nativeID string
}

type pendingOptionsWaiter struct {
	gen    int64
	ch     chan []ACPConfigOption
	cancel chan struct{}
	closed bool
}

type agyPendingPerm struct {
	interactionID string
	actions       map[string]bool
	replyCh       chan ACPPermissionResponse
	resolving     bool
	resolved      bool
	failed        bool
}

type promptOutcome struct {
	seq    int64
	raw    json.RawMessage
	err    error
	hasErr bool
}

type agyToolActivity struct {
	activityID    string
	activityKind  string
	agentToolName string
	toolKind      string
	title         string
	status        string
	summary       string
	presentation  proxysdk.ActivityPresentation
	details       map[string]any
}

type agyActiveTurn struct {
	usage            *proxysdk.ConversationUsage
	turnID           string
	sourceTurnID     string
	gen              int64
	contentOpen      map[string]string
	contentText      map[string]string
	activityOpen     map[string]string
	activities       map[string]*agyToolActivity
	toolDiffs        map[string][]toolDiffItem
	toolTitles       map[string]string
	toolKinds        map[string]string
	perms            map[string]*agyPendingPerm
	cancelled        bool
	promptSent       chan struct{} // Closed after the latest prompt write succeeds or fails.
	steered          bool
	promptSeq        int64
	promptOwner      int64
	superseded       *promptOutcome
	supersedeWaiters map[int64]chan struct{}
	terminating      bool
	terminatingCh    chan struct{}
	inflightRespond  int
	done             chan struct{}
	finished         bool
}

// priorAttempt tracks a predecessor timed-out attempt in a same-session retry chain
// so arbitrarily deep retry chains (2nd, 3rd, Nth retry) never discard earlier
// predecessors or strand prior_settled slots (R5-P1-2, R7-P1-2, R8-P1-1).
type priorAttempt struct {
	token   int64
	slot    *nativeSlot
	settled bool
	gen     int64
	client  *ACPClient
}

// nativeLogicalOwner tracks logical ownership of a (laneKey, nativeID) pair
// across attaching, late_settling, live, hibernated, closing, and unclosed_leaked states.
// Checked & reserved BEFORE capacity admission/eviction across ALL attachment paths
// (ordinary resume, detached sidechat resume, wake, fork) to enforce R4-P1-1, R4-P1-2, R4-P1-6,
// R5-P1-2 (transactional reclaim), R5-P1-3 (hibernated persistence), R5-P1-4 (direct leak reclaim),
// R8-P1-1 (full predecessor attempt chain), and R8-P1-2 (explicit attempt-token retry verification).
type nativeLogicalOwner struct {
	sessionID    string
	attemptToken int64
	state        string // "attaching" | "late_settling" | "live" | "hibernated" | "closing" | "unclosed_leaked"
	lateSlot     *nativeSlot
	priors       []*priorAttempt
}

func (lo *nativeLogicalOwner) findPrior(token int64, slot *nativeSlot) (int, *priorAttempt) {
	if lo == nil || token == 0 || slot == nil {
		return -1, nil
	}
	for i, pa := range lo.priors {
		if pa != nil && pa.token == token && pa.slot == slot {
			return i, pa
		}
	}
	return -1, nil
}

func (lo *nativeLogicalOwner) removePrior(token int64, slot *nativeSlot) bool {
	idx, _ := lo.findPrior(token, slot)
	if idx < 0 {
		return false
	}
	lo.priors = append(lo.priors[:idx], lo.priors[idx+1:]...)
	return true
}

func (lo *nativeLogicalOwner) hasPriorSlot(slot *nativeSlot) bool {
	if lo == nil || slot == nil {
		return false
	}
	for _, pa := range lo.priors {
		if pa != nil && pa.slot == slot {
			return true
		}
	}
	return false
}

func (lo *nativeLogicalOwner) activePriorsLocked(p *Proxy, excludeSlot *nativeSlot) []*priorAttempt {
	if lo == nil || len(lo.priors) == 0 {
		return nil
	}
	out := make([]*priorAttempt, 0, len(lo.priors))
	for _, pa := range lo.priors {
		if pa == nil || pa.slot == nil || pa.slot == excludeSlot {
			continue
		}
		if p.slots[pa.slot.id] != pa.slot {
			continue
		}
		out = append(out, pa)
	}
	return out
}

func (lo *nativeLogicalOwner) consumeSettledPriorsLocked(p *Proxy, excludeSlot *nativeSlot) {
	if lo == nil || len(lo.priors) == 0 {
		return
	}
	kept := lo.priors[:0]
	for _, pa := range lo.priors {
		if pa == nil || pa.slot == nil || pa.slot == excludeSlot || p.slots[pa.slot.id] != pa.slot {
			continue
		}
		if pa.settled {
			delete(p.slots, pa.slot.id)
			p.finishReclaimLocked(pa.slot)
			continue
		}
		kept = append(kept, pa)
	}
	if len(kept) == 0 {
		lo.priors = nil
	} else {
		lo.priors = kept
	}
}

func (lo *nativeLogicalOwner) dedupSettledPriorsLocked(p *Proxy, keep *priorAttempt, laneKey string, gen int64, nativeID string) {
	if lo == nil || len(lo.priors) == 0 {
		return
	}
	kept := lo.priors[:0]
	for _, pa := range lo.priors {
		if pa == nil || pa.slot == nil || p.slots[pa.slot.id] != pa.slot {
			continue
		}
		if pa != keep && pa.settled && pa.gen == gen && pa.slot.laneKey == laneKey && pa.slot.nativeID == nativeID {
			delete(p.slots, pa.slot.id)
			p.finishReclaimLocked(pa.slot)
			continue
		}
		kept = append(kept, pa)
	}
	if len(kept) == 0 {
		lo.priors = nil
	} else {
		lo.priors = kept
	}
}

// nativeSlot models one occupied capacity slot out of Proxy.maxNative.
// Total occupied capacity is strictly len(Proxy.slots) <= Proxy.maxNative.
// Unclosed native sessions stay in Proxy.slots as "unclosed_leaked" (or "reclaiming"
// while a single-flight session/close is in progress) until session/close succeeds or
// the runtime generation stops (R4-P1-4, R4-P1-5, R6-P1-3, R6-P1-4); returned native-ID
// collisions stay in Proxy.slots as "collision_held" until generation stops without
// closing another owner (R5-P1-8, R6-P1-7).
type nativeSlot struct {
	id                 int64
	laneKey            string
	gen                int64
	nativeID           string
	ownerSessionID     string
	attemptToken       int64
	state              string // "reserved" | "late_settling" | "prior_settled" | "live" | "evicting" | "unclosed_leaked" | "reclaiming" | "collision_held"
	hostCloseRequested bool
	reclaimDone        chan struct{}
	client             *ACPClient
}

// earlyOptionEntry buffers a config_option_update ONLY during an active
// session.create in the matching runtime generation (R4-P2-1).
type earlyOptionEntry struct {
	gen        int64
	opts       []ACPConfigOption
	receivedAt time.Time
}

type toolDiffItem struct {
	Path    string
	OldText *string
	NewText string
}

type historyCollector struct {
	sessionID      string
	replayStreamID string
	cwd            string
	processCWD     string
	events         []proxysdk.ReplayEvent
	turnSeq        int
	curTurnID      string
	curUserText    string
	lastWasUser    bool
	curText        string
	curReasoning   string
	activities     map[string]*agyToolActivity
}

func (hc *historyCollector) appendEvent(method string, data any) {
	if hc.curTurnID == "" {
		hc.turnSeq++
		hc.curTurnID = fmt.Sprintf("history-turn-%d", hc.turnSeq)
	}
	hc.events = append(hc.events, proxysdk.ReplayEvent{
		Method:         method,
		EventID:        proxysdk.NewUUID(),
		SessionID:      hc.sessionID,
		ReplayStreamID: hc.replayStreamID,
		Sequence:       len(hc.events) + 1,
		SourceTurnID:   hc.curTurnID,
		EmittedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		Data:           data,
	})
}

func (hc *historyCollector) flushUser() {
	if hc.curUserText != "" {
		if strings.TrimSpace(hc.curUserText) != "" {
			hc.appendEvent(proxysdk.NotifyInputRecorded, proxysdk.InputRecordedData{
				Input: []proxysdk.InputItem{{Type: "text", Text: hc.curUserText}},
			})
		}
		hc.curUserText = ""
	}
	hc.lastWasUser = false
}

func (hc *historyCollector) flushAssistant() {
	hc.flushUser()
	if hc.curReasoning != "" {
		hc.appendEvent(proxysdk.NotifyContentCompleted, proxysdk.ContentCompletedData{
			ContentID: "reasoning:0",
			Kind:      "reasoning",
			Content:   hc.curReasoning,
		})
		hc.curReasoning = ""
	}
	if hc.curText != "" {
		hc.appendEvent(proxysdk.NotifyContentCompleted, proxysdk.ContentCompletedData{
			ContentID: "text:0",
			Kind:      "text",
			Content:   hc.curText,
		})
		hc.curText = ""
	}
	hc.activities = nil
}

func (hc *historyCollector) recordUpdate(upd map[string]any) {
	kind, _ := upd["sessionUpdate"].(string)
	switch kind {
	case "user_message_chunk":
		if !hc.lastWasUser {
			if hc.curTurnID != "" {
				hc.flushAssistant()
				hc.appendEvent(proxysdk.NotifyTurnCompleted, proxysdk.TurnCompletedData{StopReason: "completed"})
			}
			hc.turnSeq++
			hc.curTurnID = fmt.Sprintf("history-turn-%d", hc.turnSeq)
			hc.appendEvent(proxysdk.NotifyTurnStarted, map[string]any{})
		}
		hc.curUserText += extractUserChunkText(upd)
		hc.lastWasUser = true
	case "agent_thought_chunk":
		hc.flushUser()
		hc.curReasoning += extractChunkText(upd)
	case "agent_message_chunk":
		hc.flushUser()
		hc.curText += extractChunkText(upd)
	case "tool_call", "tool_call_update":
		hc.flushUser()
		if hc.activities == nil {
			hc.activities = make(map[string]*agyToolActivity)
		}
		actData, _, ok := projectToolActivity(hc.activities, upd, kind == "tool_call", hc.cwd, hc.processCWD)
		if !ok {
			return
		}
		hc.appendEvent(proxysdk.NotifyActivityUpdated, actData)
	case "plan":
		hc.flushUser()
		if entries, ok := upd["entries"].([]any); ok {
			steps := buildPlanSteps(entries)
			if len(entries) > 0 && len(steps) == 0 {
				return
			}
			hc.appendEvent(proxysdk.NotifyPlanUpdated, proxysdk.PlanUpdatedData{
				PlanID: "plan:" + hc.curTurnID,
				Title:  "Plan",
				Steps:  steps,
			})
		}
	case "plan_update":
		hc.flushUser()
		if planData, ok := buildPlanUpdateData("plan:"+hc.curTurnID, upd); ok {
			hc.appendEvent(proxysdk.NotifyPlanUpdated, planData)
		}
	case "plan_removed":
		hc.flushUser()
		if pid, ok := upd["id"].(string); ok && pid != "" {
			hc.appendEvent(proxysdk.NotifyPlanUpdated, proxysdk.PlanUpdatedData{
				PlanID: "plan:" + hc.curTurnID + ":" + pid,
				Title:  "",
				Steps:  []proxysdk.PlanStep{},
			})
		}
	}
}

func (hc *historyCollector) finish() []proxysdk.ReplayEvent {
	if hc.curTurnID != "" {
		hc.flushAssistant()
		hc.appendEvent(proxysdk.NotifyTurnCompleted, proxysdk.TurnCompletedData{StopReason: "completed"})
	}
	return hc.events
}

type agySession struct {
	toolProfile                   proxysdk.ToolProfile
	id                            string
	streamID                      string
	nativeSessionID               string
	cwd                           string
	state                         string
	sessionConfig                 proxysdk.ConfigMap
	nativeOptions                 []ACPConfigOption
	hostServices                  []proxysdk.HostServiceDescriptor
	mcpServers                    []map[string]any
	relay                         *StdioMCPRelay
	gianTools                     bool
	laneKey                       string
	client                        *ACPClient
	slot                          *nativeSlot
	attemptToken                  int64
	pinCount                      int
	createFingerprint             string
	credentialAgnosticFingerprint string
	hibernated                    bool
	isSidechat                    bool
	parentSessionID               string
	resumeRef                     string
	anchor                        proxysdk.SidechatAnchor
	createdAt                     string
	updatedAt                     string
	lastActiveAt                  time.Time
	lastError                     *string

	activeTurn        *agyActiveTurn
	turnsRun          int
	finishedTurns     []proxysdk.ForkBoundary
	turnFingerprints  map[string]string
	interactionLedger map[string]string
	replayLog         []proxysdk.ReplayEvent
	replayPages       map[string][]proxysdk.ReplayEvent
	replayStreamID    string
	slashCommands     []proxysdk.SlashCommand
	hostClosed        bool
	retired           bool
}

type warmCatalogEntry struct {
	native    []ACPConfigOption
	fetchedAt time.Time
	helper    helperFingerprint
}

type agyRecordedFork struct {
	fingerprint string
	result      proxysdk.SessionForkResult
}

type cliModelsFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	opt      ACPConfigOption
	timedOut bool
	err      error
}

const forkSharesToolsReason = "Antigravity shares a conversation's Gian tools with its forks, so a conversation with Gian tools cannot be forked. Use a Side Chat instead."

// Proxy implements proxysdk.Handler for @gian/antigravity-proxy (v0.1.11 parity).
type Proxy struct {
	opts                  ProxyOptions
	getenv                func(string) string
	notifier              *proxysdk.Notifier
	seqs                  *proxysdk.StreamSequencer
	sidechat              *proxysdk.OpaqueSidechatResumeStore
	quota                 *CLIQuotaReader
	customizations        *CustomizationScanner
	helperCtx             context.Context
	helperCancel          context.CancelFunc
	modelsFlightMu        sync.Mutex
	modelsFlight          *cliModelsFlight
	maxNative             int
	createTimeout         time.Duration
	coldStartModelWait    time.Duration
	coldStartModeWait     time.Duration
	coldStartPollInterval time.Duration
	configRefreshTimeout  time.Duration
	steerAcceptWait       time.Duration
	cancelTimeout         time.Duration
	agyCWD                string
	laneRoot              string
	extraArgs             []string
	permSeq               atomic.Int64
	slotSeq               atomic.Int64
	attemptSeq            atomic.Int64

	mu              sync.Mutex
	permCond        *sync.Cond
	initialized     bool
	protocolVersion string
	plainClient     *ACPClient
	lanes           map[string]*ACPClient
	negotiated      *ACPInitializeResponse
	sessions        map[string]*agySession
	byNative        map[nativeLaneKey]*agySession
	loadingHistory  map[nativeLaneKey]*historyCollector
	pendingOptions  map[nativeGenKey]*pendingOptionsWaiter
	earlyOptions    map[nativeLaneKey]earlyOptionEntry
	activeCreates   map[string]int
	nativeOwners    map[nativeLaneKey]string
	logicalOwners   map[nativeLaneKey]*nativeLogicalOwner
	slots           map[int64]*nativeSlot
	creating        map[string]chan struct{}
	forks           map[string]agyRecordedFork
	liveMode        *ACPConfigOption
	coldCatalog     *warmCatalogEntry
	warmCatalog     *warmCatalogEntry
	slashCommands   []proxysdk.SlashCommand
	relaySeq        int
}

// NewProxy constructs a production Antigravity Proxy handler.
func NewProxy(opts ProxyOptions) (*Proxy, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	maxNative := opts.MaxNativeSessions
	if maxNative <= 0 {
		maxNative = defaultMaxNativeSessions
	}
	createTimeout := opts.CreateTimeout
	if createTimeout <= 0 {
		createTimeout = boundedSessionCreateTimeout
	}
	coldModelWait := opts.ColdStartModelWait
	if coldModelWait <= 0 {
		coldModelWait = defaultColdStartModelWait
	}
	coldModeWait := opts.ColdStartModeWait
	if coldModeWait <= 0 {
		coldModeWait = defaultColdStartModeWait
	}
	coldPoll := opts.ColdStartPollInterval
	if coldPoll <= 0 {
		coldPoll = defaultColdStartPollInterval
	}
	cfgRefresh := opts.ConfigRefreshTimeout
	if cfgRefresh <= 0 {
		cfgRefresh = defaultConfigRefreshTimeout
	}
	steerWait := opts.SteerAcceptWait
	if steerWait <= 0 {
		steerWait = defaultSteerAcceptWait
	}
	cancelTimeout := opts.CancelTimeout
	if cancelTimeout <= 0 {
		cancelTimeout = defaultCancelTimeout
	}
	seqs := proxysdk.NewStreamSequencer()
	store, err := proxysdk.NewOpaqueSidechatResumeStore(opts.DataDir)
	if err != nil {
		return nil, err
	}
	selfExe := opts.SelfExecutable
	if selfExe == "" {
		selfExe, _ = os.Executable()
	}
	opts.SelfExecutable = selfExe

	// P0-2: Child CWD uses private `<DataDir>/agy-cwd`, NEVER DataDir itself.
	var agyCWD, laneRoot string
	if opts.DataDir != "" && filepath.IsAbs(opts.DataDir) {
		agyCWD = filepath.Join(opts.DataDir, "agy-cwd")
		laneRoot = filepath.Join(opts.DataDir, "agy-lanes")
		if err := os.MkdirAll(agyCWD, 0o700); err != nil {
			return nil, fmt.Errorf("create private agy-cwd: %w", err)
		}
	}

	helperCtx, helperCancel := context.WithCancel(context.Background())

	qr := NewCLIQuotaReader(opts.BinaryPath, getenv)
	qr.osUserHome = opts.OSUserHome
	qr.env = opts.Env
	qr.parentCtx = helperCtx

	extraArgs := append([]string(nil), opts.ExtraArgs...)
	if envCustom := ParseCustomArgsEnv(getenv); len(envCustom) > 0 {
		extraArgs = append(extraArgs, envCustom...)
	}

	p := &Proxy{
		opts:                  opts,
		getenv:                getenv,
		notifier:              proxysdk.NewNotifier(opts.Emit, seqs),
		seqs:                  seqs,
		sidechat:              store,
		quota:                 qr,
		customizations:        NewCustomizationScanner(getenv, customscan.DefaultLimits()),
		helperCtx:             helperCtx,
		helperCancel:          helperCancel,
		maxNative:             maxNative,
		createTimeout:         createTimeout,
		coldStartModelWait:    coldModelWait,
		coldStartModeWait:     coldModeWait,
		coldStartPollInterval: coldPoll,
		configRefreshTimeout:  cfgRefresh,
		steerAcceptWait:       steerWait,
		cancelTimeout:         cancelTimeout,
		agyCWD:                agyCWD,
		laneRoot:              laneRoot,
		extraArgs:             extraArgs,
		lanes:                 make(map[string]*ACPClient),
		sessions:              make(map[string]*agySession),
		byNative:              make(map[nativeLaneKey]*agySession),
		loadingHistory:        make(map[nativeLaneKey]*historyCollector),
		pendingOptions:        make(map[nativeGenKey]*pendingOptionsWaiter),
		earlyOptions:          make(map[nativeLaneKey]earlyOptionEntry),
		activeCreates:         make(map[string]int),
		nativeOwners:          make(map[nativeLaneKey]string),
		logicalOwners:         make(map[nativeLaneKey]*nativeLogicalOwner),
		slots:                 make(map[int64]*nativeSlot),
		creating:              make(map[string]chan struct{}),
		forks:                 make(map[string]agyRecordedFork),
	}
	p.permCond = sync.NewCond(&p.mu)

	plain := p.newLaneClient(AgyLaunchProfile{})
	p.plainClient = plain
	p.lanes[AgyLaunchProfile{}.Key()] = plain
	return p, nil
}

func (p *Proxy) newLaneClient(profile AgyLaunchProfile) *ACPClient {
	laneKey := profile.Key()
	args := append([]string(nil), p.extraArgs...)
	if profile.HostOnly {
		args = nil
	}
	return NewACPClient(ACPClientOptions{
		BinaryPath:           p.opts.BinaryPath,
		CWD:                  p.agyCWD,
		LaneRoot:             p.laneRoot,
		Launch:               profile,
		LaunchConfirmTimeout: p.opts.LaunchConfirmTimeout,
		Qualification:        p.opts.Qualification,
		Env:                  p.opts.Env,
		ExtraArgs:            args,
		OnSessionUpdate: func(n ACPSessionNotification) {
			p.onSessionUpdate(laneKey, n)
		},
		PermissionHandler: func(req ACPPermissionRequest) ACPPermissionResponse {
			return p.onPermissionRequest(laneKey, req)
		},
		OnRuntimeStopped: func(gen int64, err error) {
			p.onLaneRuntimeStopped(laneKey, gen, err)
		},
		OnGenerationStopped: func(gen int64, _ error) {
			p.onGenerationStopped(laneKey, gen)
		},
	})
}

func (p *Proxy) getOrCreateLaneClient(profile AgyLaunchProfile) *ACPClient {
	key := profile.Key()
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.lanes[key]; ok {
		return c
	}
	c := p.newLaneClient(profile)
	p.lanes[key] = c
	return c
}

// Dispatch handles one gian.proxy/2.2-2.3 request.
func (p *Proxy) Dispatch(ctx context.Context, req proxysdk.WireRequest, respond proxysdk.RespondFunc) error {
	res, err := p.handle(ctx, req)
	respond(res, err)
	return nil
}

// Close shuts down all ACP lanes, in-flight CLI helpers, and MCP relays cleanly.
func (p *Proxy) Close() error {
	if p.helperCancel != nil {
		p.helperCancel()
	}
	p.mu.Lock()
	clients := make([]*ACPClient, 0, len(p.lanes))
	for _, c := range p.lanes {
		clients = append(clients, c)
	}
	var relays []*StdioMCPRelay
	for _, s := range p.sessions {
		if s.relay != nil {
			relays = append(relays, s.relay)
		}
	}
	p.mu.Unlock()

	for _, r := range relays {
		_ = r.Close()
	}
	var firstErr error
	for _, c := range clients {
		if err := c.Stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (p *Proxy) handle(ctx context.Context, req proxysdk.WireRequest) (any, error) {
	if req.Method == proxysdk.MethodInitialize {
		return p.handleInitialize(ctx, req.Params)
	}
	if req.Method == proxysdk.MethodShutdown {
		return proxysdk.OKResult{OK: true}, nil
	}

	p.mu.Lock()
	init := p.initialized
	ver := p.protocolVersion
	p.mu.Unlock()
	if !init {
		return nil, proxysdk.ErrNotInitialized("")
	}

	switch req.Method {
	case proxysdk.MethodCatalogList:
		return p.handleCatalogList(ctx)
	case proxysdk.MethodCatalogResolve:
		return p.handleCatalogResolve(ctx, req.Params)
	case proxysdk.MethodSessionCreate:
		return p.handleSessionCreate(ctx, req.Params)
	case proxysdk.MethodSessionGet:
		return p.handleSessionGet(req.Params)
	case proxysdk.MethodSessionClose:
		return p.handleSessionClose(ctx, req.Params)
	case proxysdk.MethodSessionNativeList:
		return p.handleSessionNativeList(ctx, req.Params)
	case proxysdk.MethodSessionReplay:
		return p.handleSessionReplay(req.Params)
	case proxysdk.MethodSessionFork:
		return p.handleSessionFork(ctx, req.Params)
	case proxysdk.MethodSidechatCreate:
		return p.handleSidechatCreate(ctx, req.Params)
	case proxysdk.MethodSidechatResume:
		return p.handleSidechatResume(ctx, req.Params)
	case proxysdk.MethodSidechatClose:
		return p.handleSidechatClose(ctx, req.Params)
	case proxysdk.MethodTurnStart:
		return p.handleTurnStart(ctx, req.Params)
	case proxysdk.MethodTurnInterrupt:
		return p.handleTurnInterrupt(ctx, req.Params)
	case proxysdk.MethodTurnSteer:
		return p.handleTurnSteer(ctx, req.Params)
	case proxysdk.MethodInteractionRespond:
		return p.handleInteractionRespond(ctx, req.Params)
	case proxysdk.MethodRuntimeDiscover:
		return Discover(ctx, p.getenv)
	case proxysdk.MethodRuntimeProbe:
		var params proxysdk.RuntimeProbeParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Path == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid runtime.probe params."}
		}
		return Probe(ctx, params.Path, p.getenv)
	case proxysdk.MethodRuntimeInstallPlan:
		var params proxysdk.RuntimeInstallPlanParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid runtime.install.plan params."}
		}
		return PlanInstall(ctx, params)
	case proxysdk.MethodAccountQuotaRead:
		if ver != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("account.quota.read requires gian.proxy/2.3.")
		}
		// R2-P2-2: Validate quota request params & lowercase 64-char hex identityNonce BEFORE launching helpers.
		if err := validateQuotaReadParams(req.Params); err != nil {
			return nil, err
		}
		var params proxysdk.QuotaReadParams
		_ = json.Unmarshal(req.Params, &params)
		return p.quota.ReadWithNonce(ctx, params.IdentityNonce), nil
	case proxysdk.MethodCustomizationList:
		if ver != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("customization.list requires gian.proxy/2.3.")
		}
		var params proxysdk.CustomizationListParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Kind == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid customization.list params."}
		}
		return p.customizations.List(ctx, params, p.isHostOnlyForCustomization(params.CWD)), nil
	case proxysdk.MethodCustomizationDetail:
		if ver != proxysdk.ProtocolV23 {
			return nil, proxysdk.ErrCapabilityNotSupported("customization.detail requires gian.proxy/2.3.")
		}
		var params proxysdk.CustomizationDetailParams
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Kind == "" || params.ID == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid customization.detail params."}
		}
		return p.customizations.Detail(ctx, params, p.isHostOnlyForCustomization(params.CWD))
	case proxysdk.MethodSessionRename, proxysdk.MethodSessionNativeDelete:
		return nil, proxysdk.ErrCapabilityNotSupported(fmt.Sprintf("%s is not supported by antigravity-proxy.", req.Method))
	default:
		return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeMethodNotFound, Message: fmt.Sprintf("Method %q not found.", req.Method)}
	}
}

// nativeHttpAllowed enforces P0-1 (matching a6d3a11:v2-adapter.ts:221-226):
// A bound `agy` CLI must NEVER receive a Host MCP bearer token directly,
// even when its ACP handshake advertises `mcpCapabilities.http: true`.
// Only a legacy standalone ACP server (non-CLI binary & non-CLIAgentName) may use native HTTP MCP.
func (p *Proxy) nativeHttpAllowedLocked() bool {
	if IsCLIBinary(p.opts.BinaryPath) {
		return false
	}
	if p.negotiated == nil || p.negotiated.AgentCapabilities == nil || p.negotiated.AgentCapabilities.MCPCapabilities == nil {
		return false
	}
	if p.negotiated.AgentInfo != nil && p.negotiated.AgentInfo.Name == CLIAgentName {
		return false
	}
	return p.negotiated.AgentCapabilities.MCPCapabilities.HTTP
}

// canRelayLocked verifies P0-1 binary qualification: fast-path SHA-256 match
// against known-good builds, or capability/SemVer qualification for newer agy
// builds (>= 1.5.20 and < 2.0.0) unless GIAN_AGY_STRICT_SHA256=1 or an explicit
// RelayBuilds allowlist (such as subscription-only mode) is active.
func (p *Proxy) canRelayLocked() bool {
	if p.negotiated == nil || p.negotiated.AgentInfo == nil {
		return false
	}
	if p.negotiated.AgentInfo.Name != CLIAgentName {
		return false
	}
	qual := p.opts.Qualification
	if qual == nil && p.getenv("GIAN_AGY_SUBSCRIPTION_ONLY") == "1" {
		qual = &QualificationConfig{
			RelayBuilds: []QualifiedBuild{DefaultSubscriptionOnlyBuild},
		}
	}
	_, ok := QualifyRelayBuild(p.opts.BinaryPath, p.negotiated, qual, p.getenv)
	return ok
}

// usesScopedRelayLocked reports whether this agy build uses isolated per-session
// scoped relays (agy 1.5.27+ advertising mcpCapabilities.http: true and sending
// _meta["antigravity.google/conversation_id"]), vs older non-isolated shared
// relays (1.5.20/1.5.24) where _meta conversation_id is not sent (AGY-P1-6).
func (p *Proxy) usesScopedRelayLocked() bool {
	return p.negotiated != nil && p.negotiated.AgentCapabilities != nil &&
		p.negotiated.AgentCapabilities.MCPCapabilities != nil &&
		p.negotiated.AgentCapabilities.MCPCapabilities.HTTP
}

func (p *Proxy) permissionOptionsEnabled() bool {
	return IsCLIBinary(p.opts.BinaryPath) && p.getenv("GIAN_AGY_SUBSCRIPTION_ONLY") != "1"
}

func (p *Proxy) handleInitialize(ctx context.Context, raw json.RawMessage) (proxysdk.InitializeResult, error) {
	var params proxysdk.InitializeParams
	if err := json.Unmarshal(raw, &params); err != nil || params.Protocol.Name != proxysdk.ProtocolName || len(params.Protocol.Versions) == 0 {
		return proxysdk.InitializeResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid initialize params."}
	}

	p.mu.Lock()
	if p.initialized {
		p.mu.Unlock()
		return proxysdk.InitializeResult{}, proxysdk.ErrAlreadyInitialized("")
	}
	ver, ok := proxysdk.NegotiateVersion(params.Protocol.Versions, []string{proxysdk.ProtocolV23, proxysdk.ProtocolV22})
	if !ok {
		p.mu.Unlock()
		return proxysdk.InitializeResult{}, proxysdk.ErrIncompatibleProtocol("Antigravity proxy requires gian.proxy 2.2 or 2.3.")
	}
	p.mu.Unlock()

	initResp, err := p.plainClient.EnsureStarted(ctx)
	if err != nil {
		return proxysdk.InitializeResult{}, mapACPErr(err)
	}

	p.mu.Lock()
	p.initialized = true
	p.protocolVersion = ver
	p.negotiated = initResp

	caps := map[string]int{
		proxysdk.CapCatalogResolve:       1,
		proxysdk.CapCatalogModeSemantics: 1,
		proxysdk.CapInteraction:          1,
		proxysdk.CapEventReasoning:       1,
		proxysdk.CapEventPlan:            1,
		proxysdk.CapEventDiff:            1,
		proxysdk.CapEventUsage:           1,
		proxysdk.CapTurnSteer:            1,
		proxysdk.CapRuntimeDiscover:      1,
		proxysdk.CapRuntimeProbe:         1,
		proxysdk.CapRuntimeInstallPlan:   1,
		proxysdk.CapInputLocalFile:       1,
	}
	if ver == proxysdk.ProtocolV23 {
		caps[proxysdk.CapAccountQuotaRead] = 1
		caps[proxysdk.CapCustomizationList] = 1
	}
	if p.nativeHttpAllowedLocked() || p.canRelayLocked() {
		caps[proxysdk.CapIntegrationMCPStreamable] = 1
	}
	if ac := initResp.AgentCapabilities; ac != nil {
		if ac.SessionCapabilities != nil && ac.SessionCapabilities.List != nil {
			caps[proxysdk.CapSessionNativeList] = 1
		}
		if ac.LoadSession {
			caps[proxysdk.CapSessionReplay] = 1
			if ac.SessionCapabilities != nil && ac.SessionCapabilities.Fork != nil {
				caps[proxysdk.CapSessionFork] = 1
				caps[proxysdk.CapSidechat] = 1
			}
		}
		if ac.PromptCapabilities != nil && ac.PromptCapabilities.Image {
			caps[proxysdk.CapInputLocalImage] = 1
		}
	}
	p.mu.Unlock()

	return proxysdk.InitializeResult{
		Protocol:     proxysdk.ProtocolNegotiated{Name: proxysdk.ProtocolName, Version: ver},
		Plugin:       proxysdk.PluginIdentity{ID: PluginID, Name: PluginName, Version: PluginVersion},
		Process:      proxysdk.ProcessDescriptor{Scope: proxysdk.ProcessScopeShared},
		Capabilities: proxysdk.WithToolProfile(caps, proxysdk.BestEffort, "resourcesAndTasks"),
	}, nil
}

func (p *Proxy) supportsImage() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.negotiated != nil && p.negotiated.AgentCapabilities != nil &&
		p.negotiated.AgentCapabilities.PromptCapabilities != nil &&
		p.negotiated.AgentCapabilities.PromptCapabilities.Image
}

func (p *Proxy) supportsFork() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.supportsForkLocked()
}

func (p *Proxy) supportsForkLocked() bool {
	return p.negotiated != nil && p.negotiated.AgentCapabilities != nil &&
		p.negotiated.AgentCapabilities.LoadSession &&
		p.negotiated.AgentCapabilities.SessionCapabilities != nil &&
		p.negotiated.AgentCapabilities.SessionCapabilities.Fork != nil
}

func (p *Proxy) queryCLIModelsSingleFlight(ctx context.Context) (ACPConfigOption, bool, error) {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ACPConfigOption{}, true, proxysdk.ErrRuntimeUnavailable("Antigravity model catalog query timed out.", true)
		}
		return ACPConfigOption{}, false, proxysdk.ErrCancelled("Antigravity model catalog query was cancelled.")
	}
	parent := p.helperCtx
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return ACPConfigOption{}, false, proxysdk.ErrCancelled("Antigravity model catalog query was cancelled.")
	}

	p.modelsFlightMu.Lock()
	flight := p.modelsFlight
	if flight != nil {
		flight.waiters++
		p.modelsFlightMu.Unlock()
	} else {
		flightCtx, cancel := context.WithCancel(parent)
		flight = &cliModelsFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		p.modelsFlight = flight
		p.modelsFlightMu.Unlock()

		go func(f *cliModelsFlight, fCtx context.Context) {
			opt, timedOut, err := QueryCLIModelsWithOptions(fCtx, CLIModelsOptions{
				BinaryPath: p.opts.BinaryPath,
				Timeout:    productionCLIModelsTimeout,
				Env:        p.opts.Env,
				Getenv:     p.getenv,
				OSUserHome: p.opts.OSUserHome,
			})
			p.modelsFlightMu.Lock()
			f.opt = opt
			f.timedOut = timedOut
			f.err = err
			if p.modelsFlight == f {
				p.modelsFlight = nil
			}
			close(f.done)
			p.modelsFlightMu.Unlock()
			f.cancel()
		}(flight, flightCtx)
	}

	select {
	case <-flight.done:
		return flight.opt, flight.timedOut, flight.err
	case <-ctx.Done():
		p.modelsFlightMu.Lock()
		flight.waiters--
		shouldCancel := flight.waiters == 0
		p.modelsFlightMu.Unlock()
		if shouldCancel {
			flight.cancel()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ACPConfigOption{}, true, proxysdk.ErrRuntimeUnavailable("Antigravity model catalog query timed out.", true)
		}
		return ACPConfigOption{}, false, proxysdk.ErrCancelled("Antigravity model catalog query was cancelled.")
	case <-parent.Done():
		return ACPConfigOption{}, false, proxysdk.ErrCancelled("Antigravity model catalog query was cancelled.")
	}
}

func (p *Proxy) getColdNativeOptions(ctx context.Context) ([]ACPConfigOption, error) {
	fp, fpErr := statHelper(p.opts.BinaryPath)

	p.mu.Lock()
	if p.coldCatalog != nil && time.Since(p.coldCatalog.fetchedAt) < coldCatalogTTL && fpErr == nil && p.coldCatalog.helper == fp {
		out := append([]ACPConfigOption(nil), p.coldCatalog.native...)
		p.mu.Unlock()
		return out, nil
	}
	warm := p.warmCatalog
	liveMode := p.liveMode
	p.mu.Unlock()

	modelOpt, timedOut, err := p.queryCLIModelsSingleFlight(ctx)
	if err != nil {
		if timedOut && warm != nil && fpErr == nil && warm.helper == fp {
			p.mu.Lock()
			p.coldCatalog = warm
			p.mu.Unlock()
			return append([]ACPConfigOption(nil), warm.native...), nil
		}
		return nil, err
	}

	native := []ACPConfigOption{modelOpt, ColdModeOption(liveMode)}
	entry := &warmCatalogEntry{native: native, fetchedAt: time.Now(), helper: fp}
	p.mu.Lock()
	p.coldCatalog = entry
	p.warmCatalog = entry
	p.mu.Unlock()
	return native, nil
}

func (p *Proxy) isHostOnlyForCustomization(cwd string) bool {
	if strings.TrimSpace(p.getenv("GIAN_AGENT_TOOL_PROFILE")) == string(proxysdk.HostOnly) {
		return true
	}
	cleanCWD := ""
	if p := strings.TrimSpace(cwd); p != "" && filepath.IsAbs(p) {
		cleanCWD = filepath.Clean(p)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	activeCount := 0
	hostOnlyCount := 0
	cwdHasHostOnly := false
	cwdHasFull := false
	for _, s := range p.sessions {
		if s == nil || s.hostClosed || s.retired {
			continue
		}
		activeCount++
		if s.toolProfile == proxysdk.HostOnly {
			hostOnlyCount++
			if cleanCWD != "" && filepath.Clean(s.cwd) == cleanCWD {
				cwdHasHostOnly = true
			}
		} else if cleanCWD != "" && filepath.Clean(s.cwd) == cleanCWD {
			cwdHasFull = true
		}
	}
	if cwdHasHostOnly && !cwdHasFull {
		return true
	}
	return activeCount > 0 && activeCount == hostOnlyCount
}

func (p *Proxy) handleCatalogList(ctx context.Context) (proxysdk.CatalogResult, error) {
	native, err := p.getColdNativeOptions(ctx)
	if err != nil {
		return proxysdk.CatalogResult{}, err
	}
	p.mu.Lock()
	cmds := append([]proxysdk.SlashCommand(nil), p.slashCommands...)
	p.mu.Unlock()
	return WithSlashCommands(ProjectCatalog(native, nil, p.permissionOptionsEnabled(), p.supportsImage(), p.supportsFork()), cmds), nil
}

func (p *Proxy) handleCatalogResolve(ctx context.Context, raw json.RawMessage) (proxysdk.CatalogResolveResult, error) {
	var params proxysdk.CatalogResolveParams
	if err := json.Unmarshal(raw, &params); err != nil || params.CatalogRevision == "" {
		return proxysdk.CatalogResolveResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid catalog.resolve params."}
	}
	if (params.SessionID == "") != (params.StreamID == "") {
		return proxysdk.CatalogResolveResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "sessionId and streamId must both be present or omitted."}
	}
	for k := range params.TurnConfig {
		if agyOptionIDs[k] {
			return proxysdk.CatalogResolveResult{}, proxysdk.ErrConfigBindingInvalid(fmt.Sprintf("%s is session-bound, not turn-bound.", k))
		}
	}

	includePerms := p.permissionOptionsEnabled()
	supportsImg := p.supportsImage()
	supportsFk := p.supportsFork()

	var (
		native     []ACPConfigOption
		coldNative []ACPConfigOption
		coldRev    string
		cmds       []proxysdk.SlashCommand
	)
	p.mu.Lock()
	if p.coldCatalog != nil {
		coldNative = append([]ACPConfigOption(nil), p.coldCatalog.native...)
	}
	cmds = append([]proxysdk.SlashCommand(nil), p.slashCommands...)
	p.mu.Unlock()
	if len(coldNative) > 0 {
		coldRev = WithSlashCommands(ProjectCatalog(coldNative, nil, includePerms, supportsImg, supportsFk), cmds).CatalogRevision
	}

	if params.SessionID != "" {
		p.mu.Lock()
		sess := p.sessions[params.SessionID]
		if sess == nil || sess.hostClosed || sess.isSidechat || sess.streamID != params.StreamID {
			p.mu.Unlock()
			return proxysdk.CatalogResolveResult{}, proxysdk.ErrSessionNotFound("")
		}
		native = append([]ACPConfigOption(nil), sess.nativeOptions...)
		if len(sess.slashCommands) > 0 {
			cmds = append([]proxysdk.SlashCommand(nil), sess.slashCommands...)
		}
		p.mu.Unlock()
		if len(coldNative) == 0 {
			if fetched, ferr := p.getColdNativeOptions(ctx); ferr == nil && len(fetched) > 0 {
				coldNative = fetched
				coldRev = WithSlashCommands(ProjectCatalog(coldNative, nil, includePerms, supportsImg, supportsFk), cmds).CatalogRevision
			}
		}
	} else {
		var err error
		native, err = p.getColdNativeOptions(ctx)
		if err != nil {
			return proxysdk.CatalogResolveResult{}, err
		}
	}

	// P1-5: Hash the exact same catalog representation (with includePerms) as
	// session snapshots AND accept the latest cold catalog revision when resolving
	// against a live session!
	baseCat := WithSlashCommands(ProjectCatalog(native, nil, includePerms, supportsImg, supportsFk), cmds)
	if params.CatalogRevision != baseCat.CatalogRevision && (params.SessionID == "" || coldRev == "" || params.CatalogRevision != coldRev) {
		return proxysdk.CatalogResolveResult{}, proxysdk.ErrConflict("Catalog revision does not match current catalog.")
	}

	merged := proxysdk.ConfigMap{}
	for k, v := range params.SessionConfig {
		merged[k] = v
	}
	for k, v := range params.TurnConfig {
		if k == "model" && v == nil {
			continue
		}
		merged[k] = v
	}
	// P1-5: Target-model effort projection (medium preference) when switching live model.
	effectiveNative := native
	if params.SessionID != "" && len(coldNative) > 0 {
		effectiveNative = WithTargetThinking(native, coldNative, merged)
	}
	cat := WithSlashCommands(ProjectCatalog(effectiveNative, merged, includePerms, supportsImg, supportsFk), cmds)
	// R2-P1-4: Preserve original native catalogRevision after projecting dependent target-model choices
	// (matching TS a6d3a11:v2-adapter.ts:940) so reusing the returned revision never causes CONFLICT.
	cat.CatalogRevision = baseCat.CatalogRevision
	sessDefaults := proxysdk.ConfigMap{}
	turnDefaults := proxysdk.ConfigMap{}
	for _, opt := range cat.ConfigOptions {
		if opt.Binding == "session" {
			sessDefaults[opt.ID] = opt.DefaultValue
		} else {
			turnDefaults[opt.ID] = opt.DefaultValue
		}
	}
	for k, v := range params.SessionConfig {
		sessDefaults[k] = v
	}
	for k, v := range params.TurnConfig {
		if v != nil {
			turnDefaults[k] = v
		}
	}
	return proxysdk.CatalogResolveResult{
		CatalogResult: cat,
		ResolvedDefaults: proxysdk.ResolvedDefaults{
			SessionConfig: sessDefaults,
			TurnConfig:    turnDefaults,
		},
	}, nil
}

func withoutRotatedHostServiceAuth(params proxysdk.SessionCreateParams) proxysdk.SessionCreateParams {
	cp := params
	if len(params.HostServices) == 0 {
		return cp
	}
	cp.HostServices = make([]proxysdk.HostServiceDescriptor, len(params.HostServices))
	for i, svc := range params.HostServices {
		s := svc
		if len(svc.Transport.Headers) > 0 {
			h := make(map[string]string, len(svc.Transport.Headers))
			for k, v := range svc.Transport.Headers {
				if strings.EqualFold(k, "authorization") {
					continue
				}
				h[k] = v
			}
			s.Transport.Headers = h
		}
		cp.HostServices[i] = s
	}
	return cp
}

func hasHydratedModelOption(opts []ACPConfigOption) bool {
	for _, o := range opts {
		if (o.Category == "model" || (o.Category == "" && o.ID == "model")) && o.Type == "select" && len(flattenACPChoices(o.Options)) > 0 {
			return true
		}
	}
	return false
}

// rememberLiveModeLocked updates p.liveMode from a hydrated option set without
// ever downgrading a richer mode list to a smaller strict subset (matching TS c895dd23).
func (p *Proxy) rememberLiveModeLocked(opts []ACPConfigOption) {
	if !hasHydratedModelOption(opts) {
		return
	}
	var modeOpt *ACPConfigOption
	for i := range opts {
		if (opts[i].Category == "mode" || opts[i].ID == "mode") && opts[i].Type == "select" {
			cp := opts[i]
			modeOpt = &cp
			break
		}
	}
	if modeOpt == nil {
		return
	}
	if p.liveMode != nil && p.liveMode.Type == "select" {
		curVals := advertisedModeValues([]ACPConfigOption{*p.liveMode})
		nextVals := advertisedModeValues([]ACPConfigOption{*modeOpt})
		if len(nextVals) < len(curVals) {
			curSet := make(map[string]bool, len(curVals))
			for _, v := range curVals {
				curSet[v] = true
			}
			subset := true
			for _, v := range nextVals {
				if !curSet[v] {
					subset = false
					break
				}
			}
			if subset {
				return
			}
		}
	}
	p.liveMode = modeOpt
}

// probeConfigOptions sends a bounded, no-op `session/set_config_option` using an
// already-current select option so a cold-started worker returns its latest
// `configOptions` (matching TS c895dd23:probeConfigOptions).
func (p *Proxy) probeConfigOptions(
	ctx context.Context,
	client *ACPClient,
	nativeID string,
	curOpts []ACPConfigOption,
	timeout time.Duration,
) ([]ACPConfigOption, bool) {
	if client == nil || nativeID == "" {
		return nil, false
	}
	cfgID, val, ok := selectConfigProbe(curOpts)
	if !ok {
		return nil, false
	}
	probeCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		probeCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	raw, err := client.CallBounded(probeCtx, "session/set_config_option", map[string]any{
		"sessionId": nativeID,
		"configId":  cfgID,
		"value":     val,
	})
	if err != nil {
		return nil, false
	}
	var resp struct {
		ConfigOptions []ACPConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.ConfigOptions) == 0 {
		return nil, false
	}
	return resp.ConfigOptions, true
}

func shouldRefreshConfigOnTurnError(opts []ACPConfigOption, cfg proxysdk.ConfigMap, err error) bool {
	if len(cfg) == 0 || err == nil {
		return false
	}
	var domErr *proxysdk.DomainError
	if !errors.As(err, &domErr) {
		return false
	}
	if domErr.Code == proxysdk.DomainConfigRequired {
		return true
	}
	if domErr.Code != proxysdk.DomainConfigValueInvalid {
		return false
	}
	if !hasHydratedModelOption(opts) {
		return true
	}
	if modeVal, ok := cfg["mode"].(string); ok && modeVal == "auto" {
		hasAuto := false
		for _, v := range advertisedModeValues(opts) {
			if v == "auto" {
				hasAuto = true
				break
			}
		}
		if !hasAuto {
			return true
		}
	}
	if strings.HasPrefix(domErr.Message, "Unknown config id ") {
		for _, key := range []string{`"model"`, `"mode"`, `"thinking"`, `"thought_level"`, `"thinking_level"`} {
			if strings.Contains(domErr.Message, key) {
				return true
			}
		}
	}
	return false
}

// applyNativeConfig validates and applies requested config values to a native
// session, projecting target-model thinking options when switching live models
// and re-translating remaining options (e.g. thinking -> thought_level) after
// `session/set_config_option("model", ...)` returns updated configOptions.
func (p *Proxy) applyNativeConfig(
	ctx context.Context,
	client *ACPClient,
	nativeID string,
	nativeOpts []ACPConfigOption,
	requested proxysdk.ConfigMap,
) ([]ACPConfigOption, error) {
	cfg := proxysdk.ConfigMap{}
	for k, v := range requested {
		if !agyOptionIDs[k] && v != nil {
			cfg[k] = v
		}
	}
	if len(cfg) == 0 {
		return nativeOpts, nil
	}
	if len(nativeOpts) == 0 {
		return nativeOpts, proxysdk.ErrConfigRequired("Antigravity session configOptions are not yet available.")
	}

	switchingModel := SwitchesLiveModel(nativeOpts, cfg)
	targetOpts := nativeOpts
	effectiveCfg := cfg
	usedColdTarget := false

	if switchingModel {
		p.mu.Lock()
		var coldNative []ACPConfigOption
		if p.coldCatalog != nil {
			coldNative = append([]ACPConfigOption(nil), p.coldCatalog.native...)
		}
		p.mu.Unlock()
		if len(coldNative) == 0 && IsCLIBinary(p.opts.BinaryPath) {
			if fetched, ferr := p.getColdNativeOptions(ctx); ferr == nil {
				coldNative = fetched
			}
		}
		if len(coldNative) > 0 {
			projected := WithTargetThinking(nativeOpts, coldNative, cfg)
			if len(projected) > 0 && (len(projected) != len(nativeOpts) || &projected[0] != &nativeOpts[0]) {
				targetOpts = projected
				usedColdTarget = true
				effectiveCfg = DefaultTargetThinking(targetOpts, cfg)
			}
		}
	}

	assignments, err := TranslateNativeConfig(targetOpts, effectiveCfg)
	deferredRemainingAfterModel := false
	if err != nil && switchingModel && !usedColdTarget {
		// Without a cold catalog, validate the model switch first so ACP can
		// return the destination model's real thinking choices, then re-translate
		// the remaining keys against the updated configOptions.
		var modelID string
		for _, o := range nativeOpts {
			if isModelConfigOption(o) {
				modelID = o.ID
				break
			}
		}
		if modelID != "" {
			if mv, ok := effectiveCfg[modelID]; ok {
				if modelOnly, merr := TranslateNativeConfig(nativeOpts, proxysdk.ConfigMap{modelID: mv}); merr == nil && len(modelOnly) > 0 {
					assignments = modelOnly
					deferredRemainingAfterModel = true
					err = nil
				}
			}
		}
	}
	if err != nil {
		return nativeOpts, err
	}

	curOpts := append([]ACPConfigOption(nil), nativeOpts...)
	for i := 0; i < len(assignments); i++ {
		a := assignments[i]
		setRaw, serr := client.CallBounded(ctx, "session/set_config_option", map[string]any{
			"sessionId": nativeID,
			"configId":  a.ConfigID,
			"value":     a.Value,
		})
		if serr != nil {
			return curOpts, mapACPErr(serr)
		}
		var setResp struct {
			ConfigOptions []ACPConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(setRaw, &setResp) == nil && len(setResp.ConfigOptions) > 0 {
			curOpts = mergeConfigOptionsPreservingModel(curOpts, setResp.ConfigOptions)
		} else {
			for idx := range curOpts {
				if curOpts[idx].ID == a.ConfigID && curOpts[idx].Type == "select" {
					curOpts[idx].CurrentValue = a.Value
				}
			}
		}

		isModelAssign := false
		for _, o := range curOpts {
			if o.ID == a.ConfigID && isModelConfigOption(o) {
				isModelAssign = true
				break
			}
		}
		if isModelAssign && (switchingModel || deferredRemainingAfterModel) {
			// Build remaining config keys (excluding the model we just set) and
			// re-translate them against the target model's freshly returned configOptions.
			remCfg := proxysdk.ConfigMap{}
			for k, v := range effectiveCfg {
				if k != a.ConfigID {
					remCfg[k] = v
				}
			}
			// If switching models without an explicit thinking level and without
			// cold-target projection, check if the destination model's effort
			// currentValue is missing/invalid and pick PreferredThinking.
			if !usedColdTarget {
				_, hasExplicitThink := remCfg[projectedThinkingID]
				if !hasExplicitThink {
					for _, o := range curOpts {
						if (effortOptionIDs[o.Category] || effortOptionIDs[o.ID]) && o.Type == "select" {
							if _, hasNative := remCfg[o.ID]; hasNative {
								hasExplicitThink = true
								break
							}
							choices := flattenACPChoices(o.Options)
							curStr, _ := o.CurrentValue.(string)
							validCur := false
							levels := make([]string, 0, len(choices))
							for _, c := range choices {
								levels = append(levels, c.Value)
								if c.Value == curStr {
									validCur = true
								}
							}
							if !validCur && len(levels) > 0 {
								if pref := PreferredThinking(levels); pref != "" {
									remCfg[projectedThinkingID] = pref
								}
							}
						}
					}
				}
			}
			if len(remCfg) > 0 {
				remAssign, rerr := TranslateNativeConfig(curOpts, remCfg)
				if rerr != nil {
					return curOpts, rerr
				}
				assignments = append(assignments[:i+1], remAssign...)
			} else {
				assignments = assignments[:i+1]
			}
		}
	}
	return curOpts, nil
}

func (p *Proxy) handleSessionCreate(ctx context.Context, raw json.RawMessage) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionCreateParams
	if err := proxysdk.DecodeSessionCreate(raw, &params); err != nil {
		return proxysdk.SessionResult{}, err
	}
	if params.SessionID == "" || params.Workspace.CWD == "" {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid session.create params."}
	}
	if params.Config == nil {
		params.Config = proxysdk.ConfigMap{}
	}
	if err := ValidatePermissionOptions(params.Config); err != nil {
		return proxysdk.SessionResult{}, err
	}

	// P1-3: Start the 26s session.create deadline BEFORE takeover and capacity admission.
	createCtx, cancel := context.WithTimeout(ctx, p.createTimeout)
	defer cancel()

	// Serialize concurrent in-flight session.create requests for the same sessionId.
	for {
		p.mu.Lock()
		if waitCh, busy := p.creating[params.SessionID]; busy {
			p.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-createCtx.Done():
				return proxysdk.SessionResult{}, proxysdk.ErrCancelled("session.create timed out or cancelled.")
			}
		}
		ch := make(chan struct{})
		p.creating[params.SessionID] = ch
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.creating, params.SessionID)
			close(ch)
			p.mu.Unlock()
		}()
		break
	}

	fpBytes, _ := proxysdk.MarshalCompactJSON(params)
	fp := string(fpBytes)
	credAgnosticBytes, _ := proxysdk.MarshalCompactJSON(withoutRotatedHostServiceAuth(params))
	credAgnosticFP := string(credAgnosticBytes)

	p.mu.Lock()
	existing := p.sessions[params.SessionID]
	if existing != nil && existing.isSidechat {
		p.mu.Unlock()
		return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("")
	}

	if existing != nil && !existing.hostClosed && existing.toolProfile != params.ToolProfile {
		p.mu.Unlock()
		return proxysdk.SessionResult{}, proxysdk.ErrConflict("Cannot change the session toolProfile.")
	}
	sameLiveNative := existing != nil && !existing.hostClosed &&
		params.NativeSession != nil && params.NativeSession.ID != "" &&
		params.NativeSession.ID == existing.nativeSessionID &&
		filepath.Clean(params.Workspace.CWD) == filepath.Clean(existing.cwd) &&
		existing.state != "stale" && existing.state != "closed"

	orphanedCredentialRetry := existing != nil && !existing.hostClosed &&
		existing.state == "idle" &&
		existing.turnsRun == 0 &&
		existing.activeTurn == nil &&
		existing.createFingerprint != fp &&
		existing.credentialAgnosticFingerprint == credAgnosticFP

	if existing != nil && !existing.hostClosed && !sameLiveNative && !orphanedCredentialRetry {
		if existing.state == "stale" {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrSessionStale("Reattach with the exact native session id before continuing.")
		}
		if existing.createFingerprint != fp {
			p.mu.Unlock()
			return proxysdk.SessionResult{}, proxysdk.ErrConflict("Session id was reused with different creation parameters.")
		}
		snap := p.snapshotLocked(existing)
		p.mu.Unlock()
		return proxysdk.SessionResult{Session: snap}, nil
	}
	p.mu.Unlock()

	// Ask before a takeover: when Gian doesn't answer, the running session stays as it is.
	neverAsks, err := p.hostWantsNoQuestions(createCtx, params)
	if err != nil {
		return proxysdk.SessionResult{}, err
	}

	if existing != nil && (sameLiveNative || orphanedCredentialRetry) {
		if err := p.takeOverSession(createCtx, existing); err != nil {
			return proxysdk.SessionResult{}, err
		}
	}

	profile := BuildLaunchProfile(params.Config, neverAsks)
	if params.ToolProfile == proxysdk.HostOnly {
		profile = BuildLaunchProfile(proxysdk.ConfigMap{"agy_terminal_sandbox": "on", "agy_tool_permission": "request-review", "agy_outside_files": "ask"}, false)
		profile.HostOnly = true
	} else if len(params.HostServices) > 0 {
		var extNames []string
		seenExt := make(map[string]bool)
		for _, svc := range params.HostServices {
			if svc.ID != "" && svc.ID != "gian" && !seenExt[svc.ID] {
				seenExt[svc.ID] = true
				extNames = append(extNames, svc.ID)
			}
		}
		if len(extNames) > 0 {
			sort.Strings(extNames)
			profile.ExternalMCPNames = extNames
		}
	}
	laneKey := profile.Key()
	client := p.getOrCreateLaneClient(profile)
	createSucceeded := false
	defer func() {
		if !createSucceeded && laneKey != (AgyLaunchProfile{}).Key() {
			p.stopLaneIfIdle(laneKey)
		}
	}()
	attemptToken := p.attemptSeq.Add(1)

	// R4-P1-1 & R4-P1-2 & R4-P1-6 & R5-P1-4: Check and atomically reserve logical native
	// ownership BEFORE capacity admission/eviction and BEFORE any native RPC (directly
	// reclaiming any unclosed_leaked slot on the affected native ID if no open session owns it!).
	var reservedNativeKey nativeLaneKey
	hasLogicalReservation := false
	if params.NativeSession != nil && params.NativeSession.ID != "" {
		reservedNativeKey = nativeLaneKey{laneKey: laneKey, nativeID: params.NativeSession.ID}
		if err := p.reserveLogicalOwner(createCtx, reservedNativeKey, params.SessionID, attemptToken); err != nil {
			return proxysdk.SessionResult{}, err
		}
		hasLogicalReservation = true
		defer func() {
			if hasLogicalReservation {
				p.releaseLogicalOwner(reservedNativeKey, attemptToken)
			}
		}()
	}

	// P1-4 & R2-P1-3 & R4-P1-4 & R4-P1-5: Atomically reserve 1 native capacity slot.
	slot, err := p.reserveCapacitySlot(createCtx)
	if err != nil {
		return proxysdk.SessionResult{}, err
	}
	reserved := true
	defer func() {
		if reserved {
			p.releaseSlot(slot)
		}
	}()

	// P0-1: Prepare MCP servers (NEVER forward Host bearer directly to bound agy).
	mcpServers, relay, err := p.prepareMCPServers(params.SessionID, params.HostServices, params.ToolProfile == proxysdk.HostOnly)
	if err != nil {
		return proxysdk.SessionResult{}, err
	}
	cleanupRelay := true
	defer func() {
		if cleanupRelay && relay != nil {
			_ = relay.Close()
		}
	}()

	// R4-P2-1: Only buffer early config_option_update notifications during active creates!
	p.mu.Lock()
	p.activeCreates[laneKey]++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.activeCreates[laneKey]--
		if p.activeCreates[laneKey] <= 0 {
			delete(p.activeCreates, laneKey)
			for nk := range p.earlyOptions {
				if nk.laneKey == laneKey {
					delete(p.earlyOptions, nk)
				}
			}
		}
		p.mu.Unlock()
	}()

	// P1-11 & R2-P1-1: Register load-time history collector keyed by (laneKey, nativeID) BEFORE session/load.
	replayStreamID := proxysdk.NewUUID()
	var collector *historyCollector
	var loadKey nativeLaneKey
	if params.NativeSession != nil && params.NativeSession.ID != "" && params.NativeSession.History == "replay" {
		collector = &historyCollector{
			sessionID:      params.SessionID,
			replayStreamID: replayStreamID,
			cwd:            params.Workspace.CWD,
			processCWD:     p.processCWD(),
		}
		loadKey = nativeLaneKey{laneKey: laneKey, nativeID: params.NativeSession.ID}
		p.mu.Lock()
		p.loadingHistory[loadKey] = collector
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			if p.loadingHistory[loadKey] == collector {
				delete(p.loadingHistory, loadKey)
			}
			p.mu.Unlock()
		}()
	}

	// R2-P1-2 & R4-P1-2 & R4-P1-3 & R4-P1-4: Open native session with explicit latePending
	// tracking. If cancelled/expired BEFORE wire write (latePending==false), slot & logical
	// reservation are released immediately by defers. If timed out AFTER wire write
	// (latePending==true), slot & logical reservation transfer atomically to onLate, which
	// checks attemptToken before closing and retains unclosed slots on close failure!
	openNative := func(c *ACPClient) (string, []ACPConfigOption, int64, time.Time, error) {
		attemptStartedAt := time.Now()
		var method string
		var rpcParams map[string]any
		fallbackID := ""
		if params.NativeSession != nil && params.NativeSession.ID != "" {
			method = "session/resume"
			if params.NativeSession.History == "replay" {
				method = "session/load"
			}
			fallbackID = params.NativeSession.ID
			rpcParams = map[string]any{
				"sessionId":  params.NativeSession.ID,
				"cwd":        params.Workspace.CWD,
				"mcpServers": mcpServers,
			}
		} else {
			method = "session/new"
			rpcParams = map[string]any{
				"cwd":        params.Workspace.CWD,
				"mcpServers": mcpServers,
			}
		}

		if profile.HostOnly {
			rpcParams["disableBuiltInTools"] = true
		}
		onLate := func(lateGen int64, lateRaw json.RawMessage, lateErr error) {
			if lateErr != nil || len(lateRaw) == 0 {
				var (
					closePrior  bool
					priorClient *ACPClient
					priorGen    int64
					priorSlot   *nativeSlot
					priorToken  int64
				)
				p.mu.Lock()
				delete(p.slots, slot.id)
				p.finishReclaimLocked(slot)
				if reservedNativeKey.nativeID != "" {
					if lo := p.logicalOwners[reservedNativeKey]; lo != nil {
						if lo.removePrior(attemptToken, slot) {
							// Predecessor attempt errored late; head attempt keeps ownership.
						} else if lo.attemptToken == attemptToken {
							closePrior, priorClient, priorGen, priorSlot, priorToken = p.demoteOrCloseLogicalOwnerLocked(reservedNativeKey, slot, params.SessionID, attemptToken)
						}
					}
				}
				p.mu.Unlock()
				if closePrior {
					p.closeLateNativeAndReconcile(priorClient, laneKey, priorGen, reservedNativeKey.nativeID, params.SessionID, priorSlot, priorToken, reservedNativeKey)
				}
				return
			}
			lateNID, _ := parseACPSessionResponse(lateRaw, fallbackID)
			p.closeLateNativeAndReconcile(c, laneKey, lateGen, lateNID, params.SessionID, slot, attemptToken, reservedNativeKey)
		}

		resRaw, latePending, gen, callErr := c.CallBoundedWithLateCleanup(createCtx, method, rpcParams, onLate)
		if callErr != nil {
			if latePending {
				p.mu.Lock()
				if curSlot, ok := p.slots[slot.id]; ok && curSlot == slot && curSlot.state == "reserved" {
					curSlot.state = "late_settling"
					curSlot.gen = gen
					curSlot.laneKey = laneKey
					curSlot.nativeID = reservedNativeKey.nativeID
					curSlot.ownerSessionID = params.SessionID
					curSlot.attemptToken = attemptToken
					curSlot.client = c
				}
				if hasLogicalReservation {
					if lo := p.logicalOwners[reservedNativeKey]; lo != nil && lo.attemptToken == attemptToken && lo.state == "attaching" {
						lo.state = "late_settling"
						lo.lateSlot = slot
					}
				}
				p.mu.Unlock()
				reserved = false
				hasLogicalReservation = false
			}
			return "", nil, gen, attemptStartedAt, callErr
		}
		nid, opts := parseACPSessionResponse(resRaw, fallbackID)
		// R5-P1-5: Tag reserved slot with runtime generation immediately so generation
		// retirement during hydration cleans up accurately.
		p.mu.Lock()
		if p.slots[slot.id] == slot {
			slot.laneKey = laneKey
			slot.gen = gen
			slot.nativeID = nid
			slot.ownerSessionID = params.SessionID
			slot.attemptToken = attemptToken
			slot.client = c
		}
		p.mu.Unlock()
		return nid, opts, gen, attemptStartedAt, nil
	}

	// AGY-P1-2 & R2-P1-2 & R4-P2-1 & R5-P1-5: Wait boundedly for delayed
	// configOptions hydration (16s model window / 5s mode window with periodic
	// probeConfigOptions every 1.5s) strictly within (laneKey, gen, nativeID),
	// failing closed immediately if gen stops during hydration!
	waitForConfigCondition := func(nid string, gen int64, attemptStartedAt time.Time, curOpts []ACPConfigOption, budget time.Duration, satisfied func([]ACPConfigOption) bool) ([]ACPConfigOption, bool) {
		opts := append([]ACPConfigOption(nil), curOpts...)
		if satisfied(opts) {
			return opts, client.Generation() == gen
		}
		key := nativeLaneKey{laneKey: laneKey, nativeID: nid}
		genKey := nativeGenKey{laneKey: laneKey, gen: gen, nativeID: nid}
		p.mu.Lock()
		if client.Generation() != gen {
			p.mu.Unlock()
			return opts, false
		}
		if early, ok := p.earlyOptions[key]; ok {
			delete(p.earlyOptions, key)
			if early.gen == gen && !early.receivedAt.Before(attemptStartedAt) {
				opts = mergeConfigOptionsPreservingModel(opts, early.opts)
				if satisfied(opts) {
					p.mu.Unlock()
					return opts, true
				}
			}
		}
		w := &pendingOptionsWaiter{
			gen:    gen,
			ch:     make(chan []ACPConfigOption, 8),
			cancel: make(chan struct{}),
		}
		p.pendingOptions[genKey] = w
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			if p.pendingOptions[genKey] == w {
				delete(p.pendingOptions, genKey)
			}
			p.mu.Unlock()
		}()

		deadline := time.Now().Add(budget)
		if dl, ok := createCtx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		for !satisfied(opts) {
			if client.Generation() != gen {
				return opts, false
			}
			if createCtx.Err() != nil {
				return opts, client.Generation() == gen
			}
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			step := p.coldStartPollInterval
			if step <= 0 || rem < step {
				step = rem
			}
			timer := time.NewTimer(step)
			notified := false
			select {
			case updOpts := <-w.ch:
				timer.Stop()
				notified = true
				opts = mergeConfigOptionsPreservingModel(opts, updOpts)
			case <-w.cancel:
				timer.Stop()
				return opts, false
			case <-timer.C:
			case <-createCtx.Done():
				timer.Stop()
				return opts, client.Generation() == gen
			}
			if satisfied(opts) {
				return opts, client.Generation() == gen
			}
			if !notified {
				if client.Generation() != gen {
					return opts, false
				}
				probeRem := time.Until(deadline)
				if probeRem <= 0 {
					break
				}
				probeBudget := p.configRefreshTimeout
				if probeBudget <= 0 || probeRem < probeBudget {
					probeBudget = probeRem
				}
				if probed, ok := p.probeConfigOptions(createCtx, client, nid, opts, probeBudget); ok {
					opts = mergeConfigOptionsPreservingModel(opts, probed)
				}
				if client.Generation() != gen {
					return opts, false
				}
			}
		}
		return opts, client.Generation() == gen
	}

	nativeID, nativeOptions, nativeGen, attemptStartedAt, err := openNative(client)
	if err != nil {
		return proxysdk.SessionResult{}, mapACPErr(err)
	}
	if nativeID == "" {
		return proxysdk.SessionResult{}, proxysdk.ErrRuntimeError("Antigravity ACP did not return a sessionId.", false)
	}

	// R7-P1-3: Detect returned native-ID collision IMMEDIATELY after open — BEFORE
	// hydration, configuration, or slot recycling — and hold slot as "collision_held"!
	if colErr := p.checkReturnedNativeCollision(nativeLaneKey{laneKey: laneKey, nativeID: nativeID}, params.SessionID, attemptToken, slot, nativeGen, client); colErr != nil {
		reserved = false
		return proxysdk.SessionResult{}, colErr
	}

	// AGY-P1-2 & P1-3 & R2-P1-2 & R5-P1-5: Wait/probe boundedly for model hydration
	// in the exact runtime generation; recycle degraded worker once on retry, failing
	// closed immediately if gen stopped during hydration!
	if !hasHydratedModelOption(nativeOptions) {
		hasMCP := len(mcpServers) > 0
		for attempt := 0; attempt < 2; attempt++ {
			canRetryFresh := attempt == 0
			// When loadCodeAssist times out during cold boot, agy can skip MCP
			// preloading on that worker; recycle a degraded MCP session before
			// spending the full wait window (matching TS c895dd23).
			deferWaitUntilRetry := hasMCP && canRetryFresh
			if !deferWaitUntilRetry {
				_, _, canProbe := selectConfigProbe(nativeOptions)
				waitBudget := p.coldStartModelWait
				if !canProbe && canRetryFresh && p.coldStartPollInterval*2 < waitBudget {
					waitBudget = p.coldStartPollInterval * 2
				}
				if dl, ok := createCtx.Deadline(); ok {
					if rem := time.Until(dl); rem < waitBudget {
						waitBudget = rem
					}
				}
				if waitBudget > 0 {
					var sameGen bool
					nativeOptions, sameGen = waitForConfigCondition(nativeID, nativeGen, attemptStartedAt, nativeOptions, waitBudget, hasHydratedModelOption)
					if !sameGen {
						return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation stopped during session hydration.", true)
					}
				}
			}
			if hasHydratedModelOption(nativeOptions) {
				break
			}
			if !canRetryFresh {
				break
			}
			if dl, ok := createCtx.Deadline(); ok && time.Until(dl) < minColdStartRetryBudget {
				if createCtx.Err() != nil {
					break
				}
			}
			closeCtx, closeCancel := context.WithTimeout(createCtx, 2*time.Second)
			closeErr := p.closeNativeSyncChecked(closeCtx, client, laneKey, nativeID, attemptToken)
			closeCancel()
			if closeErr != nil {
				// R4-P1-4 & R7-P1-3: Retain slot as unclosed_leaked if native close failed in active generation.
				if client.Generation() == nativeGen {
					p.markSlotUnclosedLeaked(slot, laneKey, nativeGen, nativeID, params.SessionID, attemptToken, client, reservedNativeKey)
					reserved = false
					hasLogicalReservation = false
				}
				return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity session did not hydrate model configOptions.", true)
			}
			if createCtx.Err() != nil {
				return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity session.create timed out before config hydration.", true)
			}
			if client.Generation() != nativeGen {
				return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation stopped during session hydration.", true)
			}
			nativeID, nativeOptions, nativeGen, attemptStartedAt, err = openNative(client)
			if err != nil {
				return proxysdk.SessionResult{}, mapACPErr(err)
			}
			if colErr := p.checkReturnedNativeCollision(nativeLaneKey{laneKey: laneKey, nativeID: nativeID}, params.SessionID, attemptToken, slot, nativeGen, client); colErr != nil {
				reserved = false
				return proxysdk.SessionResult{}, colErr
			}
			if hasHydratedModelOption(nativeOptions) {
				break
			}
		}
		if !hasHydratedModelOption(nativeOptions) {
			reserved = false
			hasLogicalReservation = false
			p.rollbackFailedOpenSession(client, laneKey, nativeGen, nativeID, params.SessionID, slot, attemptToken, reservedNativeKey)
			return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity session did not hydrate model configOptions.", true)
		}
	}

	// Optional cold-start mode grace window (e.g. ListExperiments timeout omitting `auto`),
	// keeping a 3s deadline reserve so mode hydration never discards an already-hydrated session.
	if p.coldStartModeWait > 0 && needsModeHydration(nativeOptions, params.Config) {
		modeBudget := p.coldStartModeWait
		if dl, ok := createCtx.Deadline(); ok {
			rem := time.Until(dl) - modeHydrationDeadlineReserve
			if rem < modeBudget {
				modeBudget = rem
			}
		}
		if modeBudget > 0 {
			var sameGen bool
			nativeOptions, sameGen = waitForConfigCondition(nativeID, nativeGen, attemptStartedAt, nativeOptions, modeBudget, func(o []ACPConfigOption) bool {
				return !needsModeHydration(o, params.Config)
			})
			if !sameGen {
				return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation stopped during session hydration.", true)
			}
		}
	}

	// P1-3 & R2-P1-2 & R6-P1-2: Reap late-settling native session via unified rollback if deadline expired.
	if createCtx.Err() != nil {
		reserved = false
		hasLogicalReservation = false
		p.rollbackFailedOpenSession(client, laneKey, nativeGen, nativeID, params.SessionID, slot, attemptToken, reservedNativeKey)
		return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity session.create deadline exceeded.", true)
	}

	// P1-3: Apply initial native session config values (and default permissive mode on fresh sessions).
	initCfg := proxysdk.ConfigMap{}
	for k, v := range params.Config {
		if !agyOptionIDs[k] && v != nil {
			initCfg[k] = v
		}
	}
	if params.NativeSession == nil {
		if _, explicitMode := initCfg["mode"]; !explicitMode {
			for _, o := range nativeOptions {
				if (o.Category == "mode" || o.ID == "mode") && o.Type == "select" {
					cur, _ := o.CurrentValue.(string)
					if cur != "default" {
						for _, c := range flattenACPChoices(o.Options) {
							if c.Value == "default" {
								initCfg["mode"] = "default"
								break
							}
						}
					}
				}
			}
		}
	}
	if len(initCfg) > 0 {
		updatedOpts, aerr := p.applyNativeConfig(createCtx, client, nativeID, nativeOptions, initCfg)
		if aerr != nil {
			reserved = false
			hasLogicalReservation = false
			p.rollbackFailedOpenSession(client, laneKey, nativeGen, nativeID, params.SessionID, slot, attemptToken, reservedNativeKey)
			return proxysdk.SessionResult{}, aerr
		}
		nativeOptions = updatedOpts
	}

	p.mu.Lock()
	p.rememberLiveModeLocked(nativeOptions)
	p.mu.Unlock()

	var initialReplay []proxysdk.ReplayEvent
	if collector != nil {
		p.mu.Lock()
		initialReplay = collector.finish()
		delete(p.loadingHistory, loadKey)
		p.mu.Unlock()
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	sess := &agySession{
		toolProfile:                   params.ToolProfile,
		id:                            params.SessionID,
		streamID:                      proxysdk.NewUUID(),
		nativeSessionID:               nativeID,
		cwd:                           params.Workspace.CWD,
		state:                         "idle",
		sessionConfig:                 params.Config,
		nativeOptions:                 nativeOptions,
		hostServices:                  params.HostServices,
		mcpServers:                    mcpServers,
		relay:                         relay,
		gianTools:                     len(params.HostServices) > 0,
		laneKey:                       laneKey,
		client:                        client,
		slot:                          slot,
		attemptToken:                  attemptToken,
		createFingerprint:             fp,
		credentialAgnosticFingerprint: credAgnosticFP,
		createdAt:                     now,
		updatedAt:                     now,
		lastActiveAt:                  time.Now(),
		turnFingerprints:              make(map[string]string),
		interactionLedger:             make(map[string]string),
		replayLog:                     initialReplay,
		replayPages:                   make(map[string][]proxysdk.ReplayEvent),
		replayStreamID:                replayStreamID,
	}

	nk := nativeLaneKey{laneKey: laneKey, nativeID: sess.nativeSessionID}
	p.mu.Lock()
	// R5-P1-5: Revalidate runtime generation & live slot under lock BEFORE committing!
	if client.Generation() != nativeGen || p.slots[slot.id] != slot {
		p.mu.Unlock()
		return proxysdk.SessionResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended before session commit.", true)
	}
	// R2-P1-1 & R4-P1-1 & R5-P1-8: Verify no other logical owner holds nk in this lane!
	// If session/new returned a colliding native ID owned by another session, retain
	// the slot as "collision_held" (never releasing capacity OR closing the other owner!).
	if cur := p.logicalOwners[nk]; cur != nil && (cur.sessionID != sess.id || (cur.attemptToken != 0 && cur.attemptToken != attemptToken)) {
		slot.laneKey = laneKey
		slot.gen = nativeGen
		slot.nativeID = nativeID
		slot.ownerSessionID = ""
		slot.attemptToken = attemptToken
		slot.state = "collision_held"
		slot.client = client
		reserved = false
		p.mu.Unlock()
		return proxysdk.SessionResult{}, proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned in this lane by %s.", nativeID, cur.sessionID))
	}
	// R5-P1-2 & R8-P1-1: Upon committed takeover, consume all already-settled
	// prior slots and carry forward any still-in-flight unsettled predecessors so
	// late retry completions are recognized by attempt token without closing live!
	var livePriors []*priorAttempt
	if cur := p.logicalOwners[nk]; cur != nil {
		cur.consumeSettledPriorsLocked(p, slot)
		livePriors = cur.activePriorsLocked(p, slot)
	}
	delete(p.earlyOptions, nk)
	slot.laneKey = laneKey
	slot.gen = nativeGen
	slot.nativeID = nativeID
	slot.ownerSessionID = sess.id
	slot.attemptToken = attemptToken
	slot.state = "live"
	slot.hostCloseRequested = false
	slot.client = client
	p.logicalOwners[nk] = &nativeLogicalOwner{
		sessionID:    sess.id,
		attemptToken: attemptToken,
		state:        "live",
		priors:       livePriors,
	}
	p.nativeOwners[nk] = sess.id
	p.sessions[sess.id] = sess
	p.byNative[nk] = sess
	reserved = false
	hasLogicalReservation = false
	cleanupRelay = false
	createSucceeded = true
	snap := p.snapshotLocked(sess)
	p.mu.Unlock()

	return proxysdk.SessionResult{Session: snap}, nil
}

func (p *Proxy) finishReclaimLocked(slot *nativeSlot) {
	if slot != nil && slot.reclaimDone != nil {
		close(slot.reclaimDone)
		slot.reclaimDone = nil
	}
}

// findBlockingPhysicalSlotLocked returns any active-generation non-collision physical
// slot still referencing nk in p.slots (e.g. unclosed_leaked, reclaiming, evicting,
// late_settling, prior_settled, live). Enforces R6-P1-3 & R6-P1-4.
func (p *Proxy) findBlockingPhysicalSlotLocked(nk nativeLaneKey) *nativeSlot {
	if nk.nativeID == "" {
		return nil
	}
	for _, s := range p.slots {
		if s.laneKey != nk.laneKey || s.nativeID != nk.nativeID || s.state == "collision_held" {
			continue
		}
		if s.client != nil && s.gen > 0 && s.client.Generation() != s.gen {
			continue
		}
		return s
	}
	return nil
}

// reconcileLogicalOwnerAfterPhysicalReleaseLocked updates logicalOwners[nk] when a
// physical nativeSlot is closed, reclaimed, or purged on generation stop, or when a
// hibernated session is explicitly closed (R5-P1-3, R6-P1-3, R6-P1-4).
// Invariants preserved:
//  1. An open session with a DIFFERENT live slot is NEVER marked hibernated (`!(active && hibernated)`).
//  2. An open session without a live slot retains logical ownership in state "hibernated".
//  3. If NO open session owns nk, but an active-generation physical slot (unclosed_leaked /
//     reclaiming / evicting / late_settling) still exists for nk, logicalOwners[nk] MUST
//     retain that physical guard state so nk cannot be rebound until physical reconciliation finishes!
func (p *Proxy) reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk nativeLaneKey, releasedSlot *nativeSlot, ownerSessionID string, attemptToken int64) {
	// 1. Check if an open session still logically owns nk.
	var openSess *agySession
	if ownerSessionID != "" {
		if s := p.sessions[ownerSessionID]; s != nil && !s.hostClosed && !s.retired &&
			s.laneKey == nk.laneKey && s.nativeSessionID == nk.nativeID {
			openSess = s
		}
	}
	if openSess == nil {
		if lo := p.logicalOwners[nk]; lo != nil && lo.sessionID != "" {
			if s := p.sessions[lo.sessionID]; s != nil && !s.hostClosed && !s.retired &&
				s.laneKey == nk.laneKey && s.nativeSessionID == nk.nativeID {
				openSess = s
			}
		}
	}
	if openSess != nil {
		// R6-P1-4: If openSess is ALREADY live on a different physical slot, never corrupt it!
		if openSess.slot != nil && openSess.slot != releasedSlot && openSess.slot.state == "live" {
			openSess.hibernated = false
			return
		}
		openSess.slot = nil
		openSess.hibernated = true
		var carryPriors []*priorAttempt
		if cur := p.logicalOwners[nk]; cur != nil && cur.sessionID == openSess.id {
			carryPriors = cur.activePriorsLocked(p, releasedSlot)
		}
		p.logicalOwners[nk] = &nativeLogicalOwner{
			sessionID: openSess.id,
			state:     "hibernated",
			priors:    carryPriors,
		}
		return
	}

	// 2. No open session owns nk: check if any active-generation physical slot still guards nk (R6-P1-3).
	if phys := p.findBlockingPhysicalSlotLocked(nk); phys != nil && phys != releasedSlot {
		var carryPriors []*priorAttempt
		if cur := p.logicalOwners[nk]; cur != nil {
			for _, pa := range cur.activePriorsLocked(p, releasedSlot) {
				if pa.slot != phys {
					carryPriors = append(carryPriors, pa)
				}
			}
		}
		p.logicalOwners[nk] = &nativeLogicalOwner{
			sessionID:    phys.ownerSessionID,
			attemptToken: phys.attemptToken,
			state:        phys.state,
			lateSlot:     phys,
			priors:       carryPriors,
		}
		return
	}

	// 3. No open session and no remaining blocking physical slot: safe to clear logical ownership.
	if lo := p.logicalOwners[nk]; lo != nil {
		if (attemptToken != 0 && lo.attemptToken == attemptToken) || (ownerSessionID != "" && lo.sessionID == ownerSessionID) || lo.state == "unclosed_leaked" || lo.state == "reclaiming" {
			delete(p.logicalOwners, nk)
		}
	}
}

// reclaimPhysicalSlotOnceLocked runs one serialized bounded session/close attempt on
// leakSlot (caller MUST hold p.mu; this helper unlocks during RPC and re-locks before return).
func (p *Proxy) reclaimPhysicalSlotOnceLocked(ctx context.Context, nk nativeLaneKey, leakSlot *nativeSlot) error {
	if leakSlot.client == nil || leakSlot.client.Generation() != leakSlot.gen {
		delete(p.slots, leakSlot.id)
		p.finishReclaimLocked(leakSlot)
		p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, leakSlot, leakSlot.ownerSessionID, leakSlot.attemptToken)
		return nil
	}
	// R7-P1-4: Never close a native session or clear routing belonging to a DIFFERENT live slot!
	if liveSess, ok := p.byNative[nk]; ok && liveSess != nil && liveSess.slot != nil && liveSess.slot != leakSlot && liveSess.slot.state == "live" {
		delete(p.slots, leakSlot.id)
		p.finishReclaimLocked(leakSlot)
		return nil
	}
	leakSlot.state = "reclaiming"
	leakSlot.reclaimDone = make(chan struct{})
	if lo := p.logicalOwners[nk]; lo != nil && lo.state == "unclosed_leaked" {
		lo.state = "reclaiming"
	}
	client := leakSlot.client
	gen := leakSlot.gen
	ownerID := leakSlot.ownerSessionID
	leakTok := leakSlot.attemptToken
	p.mu.Unlock()

	closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, closeErr := client.CallBounded(closeCtx, "session/close", map[string]any{"sessionId": nk.nativeID})
	cancel()

	p.mu.Lock()
	if p.slots[leakSlot.id] != leakSlot {
		p.finishReclaimLocked(leakSlot)
		return nil
	}
	if closeErr != nil && client.Generation() == gen {
		leakSlot.state = "unclosed_leaked"
		if lo := p.logicalOwners[nk]; lo != nil && lo.state == "reclaiming" {
			lo.state = "unclosed_leaked"
		}
		p.finishReclaimLocked(leakSlot)
		return mapACPErr(closeErr)
	}
	delete(p.slots, leakSlot.id)
	if curSess := p.byNative[nk]; curSess == nil || curSess.slot == nil || curSess.slot == leakSlot {
		delete(p.byNative, nk)
		delete(p.nativeOwners, nk)
	}
	p.finishReclaimLocked(leakSlot)
	p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, leakSlot, ownerID, leakTok)
	return nil
}

// reserveLogicalOwner atomically checks & reserves logical ownership of nk BEFORE
// capacity admission/eviction.
//   - Enforces R4-P1-1 & R4-P1-6 (rejects live/hibernated/attaching owners with CONFLICT).
//   - Enforces R5-P1-2 (transactional reclaim from late_settling without discarding prior slot).
//   - Enforces R5-P1-4, R6-P1-3, R6-P1-4 (single-flight serialized reclamation of unclosed_leaked
//     and waiting on reclaiming/evicting slots before allowing nk to be rebound!).
func (p *Proxy) reserveLogicalOwner(ctx context.Context, nk nativeLaneKey, sessionID string, attemptToken int64) error {
	for {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return proxysdk.ErrRuntimeUnavailable("Antigravity session admission timed out.", true)
			}
			return proxysdk.ErrCancelled("Antigravity session admission cancelled.")
		}
		p.mu.Lock()

		// R6-P1-3 & R6-P1-4: First inspect ANY active-generation physical slot for nk!
		// Never allow re-binding nk while an unclosed_leaked / reclaiming / evicting slot exists.
		if phys := p.findBlockingPhysicalSlotLocked(nk); phys != nil {
			// Check whether an open session DIFFERENT from sessionID owns nk.
			if cur := p.logicalOwners[nk]; cur != nil && cur.sessionID != "" && cur.sessionID != sessionID {
				if s := p.sessions[cur.sessionID]; s != nil && !s.hostClosed && !s.retired &&
					s.laneKey == nk.laneKey && s.nativeSessionID == nk.nativeID {
					owner := cur.sessionID
					p.mu.Unlock()
					return proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned in this lane by %s.", nk.nativeID, owner))
				}
			}
			// R6-P1-4: Single-flight wait if reclamation or eviction is ALREADY in flight!
			if phys.state == "reclaiming" || phys.state == "evicting" {
				waitCh := phys.reclaimDone
				p.mu.Unlock()
				if waitCh == nil {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						return proxysdk.ErrRuntimeUnavailable("Timed out waiting for native session reclamation.", true)
					}
					return proxysdk.ErrCancelled("Cancelled waiting for native session reclamation.")
				}
			}
			// R5-P1-4 & R6-P1-3: Reclaim unclosed_leaked slot directly before binding nk!
			if phys.state == "unclosed_leaked" {
				if err := p.reclaimPhysicalSlotOnceLocked(ctx, nk, phys); err != nil {
					p.mu.Unlock()
					return err
				}
				p.mu.Unlock()
				continue
			}
		}

		cur := p.logicalOwners[nk]
		if cur == nil {
			p.logicalOwners[nk] = &nativeLogicalOwner{
				sessionID:    sessionID,
				attemptToken: attemptToken,
				state:        "attaching",
			}
			p.mu.Unlock()
			return nil
		}

		// Clean up stale logical unclosed_leaked/reclaiming marker ONLY when no physical slot
		// AND no open session exists for nk.
		if cur.state == "unclosed_leaked" || cur.state == "reclaiming" {
			openOwner := false
			if s := p.sessions[cur.sessionID]; s != nil && !s.hostClosed && !s.retired &&
				s.laneKey == nk.laneKey && s.nativeSessionID == nk.nativeID {
				openOwner = true
			}
			if !openOwner {
				delete(p.logicalOwners, nk)
				p.mu.Unlock()
				continue
			}
		}

		if cur.sessionID != sessionID {
			owner := cur.sessionID
			p.mu.Unlock()
			return proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned in this lane by %s.", nk.nativeID, owner))
		}
		// R4-P1-2 & R5-P1-2: Allow same-session retry from late_settling while keeping
		// transactional track of the prior attempt's slot until commit or rollback!
		if cur.state != "late_settling" {
			owner := cur.sessionID
			p.mu.Unlock()
			return proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned in this lane by %s.", nk.nativeID, owner))
		}
		priorSlot := cur.lateSlot
		if priorSlot == nil {
			for _, s := range p.slots {
				if s.attemptToken == cur.attemptToken && s.state == "late_settling" {
					priorSlot = s
					break
				}
			}
		}
		// R8-P1-1: Preserve the COMPLETE predecessor chain across 2nd, 3rd, and Nth
		// retries so no earlier settled or in-flight predecessor is ever discarded!
		priors := cur.activePriorsLocked(p, nil)
		if priorSlot != nil && p.slots[priorSlot.id] == priorSlot && !cur.hasPriorSlot(priorSlot) {
			priors = append(priors, &priorAttempt{
				token:   cur.attemptToken,
				slot:    priorSlot,
				settled: false,
			})
		}
		p.logicalOwners[nk] = &nativeLogicalOwner{
			sessionID:    sessionID,
			attemptToken: attemptToken,
			state:        "attaching",
			priors:       priors,
		}
		p.mu.Unlock()
		return nil
	}
}

// demoteOrCloseLogicalOwnerLocked reconciles the complete predecessor chain when
// the head attempt fails, cancels, or releases ownership (R5-P1-2, R7-P1-2, R8-P1-1).
//   - If any predecessor is still unsettled (in-flight), promote the newest unsettled
//     predecessor to head ("late_settling") while keeping ALL other live predecessors
//     (settled or unsettled) attached on its priors chain.
//   - If NO unsettled predecessors remain and at least one settled predecessor exists,
//     deduplicate extra settled slots and promote the newest settled predecessor to
//     "closing" so the caller closes and reconciles it cleanly.
//   - If no live predecessors remain, fall back to reconcileLogicalOwnerAfterPhysicalReleaseLocked.
func (p *Proxy) demoteOrCloseLogicalOwnerLocked(
	nk nativeLaneKey,
	releasedSlot *nativeSlot,
	sessionID string,
	attemptToken int64,
) (closePrior bool, priorClient *ACPClient, priorGen int64, priorSlot *nativeSlot, priorToken int64) {
	cur := p.logicalOwners[nk]
	if cur == nil || cur.attemptToken != attemptToken {
		return false, nil, 0, nil, 0
	}
	live := cur.activePriorsLocked(p, releasedSlot)
	if len(live) == 0 {
		p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, releasedSlot, sessionID, attemptToken)
		return false, nil, 0, nil, 0
	}

	// Prefer promoting the newest still-unsettled predecessor as head, carrying
	// forward every remaining predecessor (including any settled ones).
	unsettledIdx := -1
	for i := len(live) - 1; i >= 0; i-- {
		if !live[i].settled {
			unsettledIdx = i
			break
		}
	}
	if unsettledIdx >= 0 {
		head := live[unsettledIdx]
		rest := make([]*priorAttempt, 0, len(live)-1)
		for i, pa := range live {
			if i != unsettledIdx {
				rest = append(rest, pa)
			}
		}
		p.logicalOwners[nk] = &nativeLogicalOwner{
			sessionID:    cur.sessionID,
			attemptToken: head.token,
			state:        "late_settling",
			lateSlot:     head.slot,
			priors:       rest,
		}
		return false, nil, 0, nil, 0
	}

	// All remaining predecessors are already settled (prior_settled): promote the
	// newest settled one to close nativeID and free any duplicate settled slots.
	chosen := live[len(live)-1]
	for i := 0; i < len(live)-1; i++ {
		if live[i].slot != chosen.slot {
			delete(p.slots, live[i].slot.id)
			p.finishReclaimLocked(live[i].slot)
		}
	}
	p.logicalOwners[nk] = &nativeLogicalOwner{
		sessionID:    cur.sessionID,
		attemptToken: chosen.token,
		state:        "closing",
	}
	return true, chosen.client, chosen.gen, chosen.slot, chosen.token
}

func (p *Proxy) releaseLogicalOwner(nk nativeLaneKey, attemptToken int64) {
	var (
		closePrior  bool
		priorClient *ACPClient
		priorGen    int64
		priorSlot   *nativeSlot
		priorToken  int64
		sessionID   string
	)
	p.mu.Lock()
	if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
		sessionID = cur.sessionID
		closePrior, priorClient, priorGen, priorSlot, priorToken = p.demoteOrCloseLogicalOwnerLocked(nk, nil, sessionID, attemptToken)
	}
	p.mu.Unlock()
	if closePrior {
		go p.closeLateNativeAndReconcile(priorClient, nk.laneKey, priorGen, nk.nativeID, sessionID, priorSlot, priorToken, nk)
	}
}

// rollbackFailedOpenSession is the single unified rollback path for EVERY post-open
// failure before commit (hydration failure, deadline expiry, config-apply failure,
// Seal failure, hostClosed during wake; R6-P1-2, R8-P1-1). It atomically reconciles
// all settled prior slots while keeping unsettled predecessors tracked before closing slot!
func (p *Proxy) rollbackFailedOpenSession(
	client *ACPClient,
	laneKey string,
	gen int64,
	nativeID string,
	sessionID string,
	slot *nativeSlot,
	attemptToken int64,
	reservedNativeKey nativeLaneKey,
) {
	nk := nativeLaneKey{laneKey: laneKey, nativeID: nativeID}
	p.mu.Lock()
	if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
		cur.consumeSettledPriorsLocked(p, slot)
	}
	p.mu.Unlock()
	go p.closeLateNativeAndReconcile(client, laneKey, gen, nativeID, sessionID, slot, attemptToken, reservedNativeKey)
}

func (p *Proxy) releaseSlot(slot *nativeSlot) {
	if slot == nil {
		return
	}
	p.mu.Lock()
	delete(p.slots, slot.id)
	p.finishReclaimLocked(slot)
	p.mu.Unlock()
}

func (p *Proxy) markSlotUnclosedLeaked(
	slot *nativeSlot,
	laneKey string,
	gen int64,
	nativeID string,
	sessionID string,
	attemptToken int64,
	client *ACPClient,
	reservedNativeKey nativeLaneKey,
) {
	nk := nativeLaneKey{laneKey: laneKey, nativeID: nativeID}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slots[slot.id] != slot {
		return
	}
	var carryPriors []*priorAttempt
	if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
		cur.consumeSettledPriorsLocked(p, slot)
		carryPriors = cur.activePriorsLocked(p, slot)
	}
	slot.laneKey = laneKey
	slot.gen = gen
	slot.nativeID = nativeID
	slot.ownerSessionID = sessionID
	slot.attemptToken = attemptToken
	slot.state = "unclosed_leaked"
	slot.hostCloseRequested = true
	slot.client = client
	if nativeID != "" {
		if cur := p.logicalOwners[nk]; cur == nil || cur.attemptToken == attemptToken {
			p.logicalOwners[nk] = &nativeLogicalOwner{
				sessionID:    sessionID,
				attemptToken: attemptToken,
				state:        "unclosed_leaked",
				priors:       carryPriors,
			}
		}
	}
	if reservedNativeKey.nativeID != "" && reservedNativeKey != nk {
		if cur := p.logicalOwners[reservedNativeKey]; cur != nil && cur.attemptToken == attemptToken {
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(reservedNativeKey, slot, sessionID, attemptToken)
		}
	}
}

// checkReturnedNativeCollision detects IMMEDIATELY after openNative (BEFORE hydration,
// configuration, or slot recycling) whether ACP returned a native ID already owned by
// another logical owner or guarded by another physical slot, retaining slot as
// "collision_held" without closing or touching the existing owner (R7-P1-3).
func (p *Proxy) checkReturnedNativeCollision(
	nk nativeLaneKey,
	sessionID string,
	attemptToken int64,
	slot *nativeSlot,
	gen int64,
	client *ACPClient,
) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.logicalOwners[nk]
	collision := cur != nil && (cur.sessionID != sessionID || (cur.attemptToken != 0 && cur.attemptToken != attemptToken))
	if !collision {
		if phys := p.findBlockingPhysicalSlotLocked(nk); phys != nil && phys != slot && phys.attemptToken != attemptToken {
			// Ignore our own predecessor slots tracked on cur.
			if cur == nil || !cur.hasPriorSlot(phys) {
				collision = true
			}
		}
	}
	if !collision {
		return nil
	}
	owner := ""
	if cur != nil {
		owner = cur.sessionID
	}
	slot.laneKey = nk.laneKey
	slot.gen = gen
	slot.nativeID = nk.nativeID
	slot.ownerSessionID = ""
	slot.attemptToken = attemptToken
	slot.state = "collision_held"
	slot.client = client
	return proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned in this lane by %s.", nk.nativeID, owner))
}

func (p *Proxy) closeNativeSyncChecked(ctx context.Context, c *ACPClient, laneKey, nativeID string, attemptToken int64) error {
	if c == nil || nativeID == "" {
		return nil
	}
	nk := nativeLaneKey{laneKey: laneKey, nativeID: nativeID}
	p.mu.Lock()
	cur := p.logicalOwners[nk]
	ownedByOther := cur != nil && cur.attemptToken != attemptToken
	p.mu.Unlock()
	if ownedByOther {
		// R7-P1-3: NEVER report recyclable success when skipping a foreign owner's close!
		return proxysdk.ErrConflict(fmt.Sprintf("Cannot close native session %s owned by another session.", nativeID))
	}
	_, err := c.CallBounded(ctx, "session/close", map[string]any{"sessionId": nativeID})
	return err
}

// closeLateNativeAndReconcile closes a late-settled or failed-setup native session
// with strict distinction between:
//  1. Explicit predecessor attempt in cur.priors (R4-P1-2, R5-P1-2, R8-P1-1) ->
//     "prior_settled" if head is attaching/late_settling/closing, or safe slot release
//     if head already committed "live" or holds an active physical guard.
//  2. Unrelated collision with NO attempt-token relationship (even if sessionID matches;
//     R6-P1-7, R8-P1-2) -> retain slot as "collision_held" until generation stops without
//     issuing another concurrent session/close or mutating the existing owner!
//  3. Sole/head owner -> close native session, consuming all settled priors and retaining
//     "unclosed_leaked" if close fails in active gen.
func (p *Proxy) closeLateNativeAndReconcile(
	c *ACPClient,
	laneKey string,
	gen int64,
	lateNID string,
	sessionID string,
	slot *nativeSlot,
	attemptToken int64,
	reservedNativeKey nativeLaneKey,
) {
	if c == nil || lateNID == "" {
		var (
			closePrior  bool
			priorClient *ACPClient
			priorGen    int64
			priorSlot   *nativeSlot
			priorToken  int64
		)
		p.mu.Lock()
		delete(p.slots, slot.id)
		p.finishReclaimLocked(slot)
		if reservedNativeKey.nativeID != "" {
			if cur := p.logicalOwners[reservedNativeKey]; cur != nil {
				if cur.removePrior(attemptToken, slot) {
					// Predecessor dropped cleanly.
				} else if cur.attemptToken == attemptToken {
					closePrior, priorClient, priorGen, priorSlot, priorToken = p.demoteOrCloseLogicalOwnerLocked(reservedNativeKey, slot, sessionID, attemptToken)
				}
			}
		}
		p.mu.Unlock()
		if closePrior {
			p.closeLateNativeAndReconcile(priorClient, reservedNativeKey.laneKey, priorGen, reservedNativeKey.nativeID, sessionID, priorSlot, priorToken, reservedNativeKey)
		}
		return
	}
	nk := nativeLaneKey{laneKey: laneKey, nativeID: lateNID}
	p.mu.Lock()
	if p.slots[slot.id] != slot {
		p.finishReclaimLocked(slot)
		p.mu.Unlock()
		return
	}
	cur := p.logicalOwners[nk]
	if cur != nil && cur.attemptToken != attemptToken {
		// R8-P1-2: Require EXPLICIT attempt-token predecessor relationship to identify a retry!
		// Matching sessionID alone is NOT sufficient (e.g., a delayed Side Chat fork reusing
		// the same Host ID MUST NOT mutate a reclaiming owner or issue a concurrent close!).
		_, pa := cur.findPrior(attemptToken, slot)
		if pa != nil {
			// Case A: Legitimate predecessor attempt in cur.priors!
			if cur.state == "attaching" || cur.state == "late_settling" || cur.state == "closing" {
				pa.settled = true
				pa.gen = gen
				pa.client = c
				slot.laneKey = laneKey
				slot.gen = gen
				slot.nativeID = lateNID
				slot.ownerSessionID = sessionID
				slot.attemptToken = attemptToken
				slot.state = "prior_settled"
				slot.client = c
				cur.dedupSettledPriorsLocked(p, pa, laneKey, gen, lateNID)
				p.mu.Unlock()
				return
			}
			if cur.state == "live" || cur.state == "unclosed_leaked" || cur.state == "reclaiming" || cur.state == "evicting" {
				// Newer retry ALREADY committed live or holds the active physical guard for
				// (laneKey, lateNID); release this duplicate slot cleanly with zero extra close!
				cur.removePrior(attemptToken, slot)
				delete(p.slots, slot.id)
				p.finishReclaimLocked(slot)
				p.mu.Unlock()
				return
			}
			// Predecessor arrived after session was hibernated: remove from priors and close lateNID.
			cur.removePrior(attemptToken, slot)
		} else {
			// Case B (R6-P1-7 & R8-P1-2): UNRELATED collision (no attempt-token relationship)!
			// NEVER drop capacity while active generation holds this native session, NEVER
			// issue another concurrent session/close, and NEVER mutate the existing owner!
			if c.Generation() != gen {
				delete(p.slots, slot.id)
				p.finishReclaimLocked(slot)
			} else {
				slot.laneKey = laneKey
				slot.gen = gen
				slot.nativeID = lateNID
				slot.ownerSessionID = ""
				slot.attemptToken = attemptToken
				slot.state = "collision_held"
				slot.client = c
			}
			if reservedNativeKey.nativeID != "" && reservedNativeKey != nk {
				if rlo := p.logicalOwners[reservedNativeKey]; rlo != nil && rlo.attemptToken == attemptToken {
					p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(reservedNativeKey, slot, sessionID, attemptToken)
				}
			}
			p.mu.Unlock()
			return
		}
	}
	// R7-P1-2 & R8-P1-1: Consume ALL settled prior slots on the exact same (laneKey, lateNID)
	// NOW since this attempt is taking sole responsibility to close lateNID!
	if cur != nil && cur.attemptToken == attemptToken {
		cur.consumeSettledPriorsLocked(p, slot)
	}
	if c.Generation() != gen {
		delete(p.slots, slot.id)
		p.finishReclaimLocked(slot)
		if cur != nil && cur.attemptToken == attemptToken {
			_, _, _, _, _ = p.demoteOrCloseLogicalOwnerLocked(nk, slot, sessionID, attemptToken)
		}
		p.mu.Unlock()
		return
	}
	slot.laneKey = laneKey
	slot.gen = gen
	slot.nativeID = lateNID
	slot.ownerSessionID = sessionID
	slot.attemptToken = attemptToken
	slot.state = "evicting"
	slot.hostCloseRequested = true
	slot.reclaimDone = make(chan struct{})
	slot.client = c
	if cur == nil {
		p.logicalOwners[nk] = &nativeLogicalOwner{
			sessionID:    sessionID,
			attemptToken: attemptToken,
			state:        "closing",
		}
	} else {
		cur.state = "closing"
		cur.attemptToken = attemptToken
	}
	p.mu.Unlock()

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, closeErr := c.CallBounded(closeCtx, "session/close", map[string]any{"sessionId": lateNID})
	cancel()

	p.mu.Lock()
	if p.slots[slot.id] != slot {
		p.finishReclaimLocked(slot)
		p.mu.Unlock()
		return
	}
	// R8-P1-1: Consume any predecessor that settled into prior_settled while session/close was in flight!
	if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
		cur.consumeSettledPriorsLocked(p, slot)
	}
	if closeErr == nil || c.Generation() != gen {
		delete(p.slots, slot.id)
		p.finishReclaimLocked(slot)
		if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
			// Since all settled priors were just consumed above, demoteOrCloseLogicalOwnerLocked
			// either promotes any remaining unsettled predecessor (carrying its chain) or calls
			// reconcileLogicalOwnerAfterPhysicalReleaseLocked.
			_, _, _, _, _ = p.demoteOrCloseLogicalOwnerLocked(nk, slot, sessionID, attemptToken)
		} else {
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, sessionID, attemptToken)
		}
		if reservedNativeKey.nativeID != "" && reservedNativeKey != nk {
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(reservedNativeKey, slot, sessionID, attemptToken)
		}
	} else {
		// R4-P1-4 & R5-P1-3 & R6-P1-3: Close refused/failed in active generation — retain capacity slot!
		slot.state = "unclosed_leaked"
		slot.hostCloseRequested = true
		p.finishReclaimLocked(slot)
		if lo := p.logicalOwners[nk]; lo != nil && lo.attemptToken == attemptToken {
			lo.state = "unclosed_leaked"
		}
	}
	p.mu.Unlock()
}

// scopedRelayPolicy implements R2-P0-1 matching TS a6d3a11:v2-adapter.ts:297-306:
// requires exact live session, exact current relay instance, exact non-empty
// native conversation ID, active turn, and explicit user approval for Side Chats.
func (p *Proxy) scopedRelayPolicy(sessionID string, isSidechat bool, getRelay func() *StdioMCPRelay) RelayToolPolicy {
	return func(ctx context.Context, nativeConvID, toolName string, arguments any) bool {
		if nativeConvID == "" || toolName == "" || ctx.Err() != nil {
			return false
		}
		p.mu.Lock()
		s := p.sessions[sessionID]
		curRelay := getRelay()
		var at *agyActiveTurn
		if s != nil {
			at = s.activeTurn
		}
		if s == nil || s.relay == nil || curRelay == nil || s.relay != curRelay ||
			s.hostClosed || s.retired || s.isSidechat != isSidechat ||
			s.nativeSessionID != nativeConvID ||
			at == nil || at.finished || at.terminating {
			p.mu.Unlock()
			return false
		}
		p.mu.Unlock()

		if isSidechat {
			if !p.approveSidechatRelayCall(ctx, s, at, toolName, arguments) {
				return false
			}
		}

		p.mu.Lock()
		defer p.mu.Unlock()
		s2 := p.sessions[sessionID]
		return ctx.Err() == nil && s2 == s && s2.relay == curRelay &&
			!s2.hostClosed && !s2.retired && s2.activeTurn == at &&
			!at.finished && !at.terminating
	}
}

func (p *Proxy) approveSidechatRelayCall(ctx context.Context, sess *agySession, at *agyActiveTurn, toolName string, arguments any) bool {
	p.mu.Lock()
	if sess.hostClosed || sess.retired || sess.activeTurn != at || at.finished || at.terminating {
		p.mu.Unlock()
		return false
	}
	seq := p.permSeq.Add(1)
	interID := fmt.Sprintf("perm:%s:%s:%d", sess.id, at.turnID, seq)
	replyCh := make(chan ACPPermissionResponse, 1)
	at.perms[interID] = &agyPendingPerm{
		interactionID: interID,
		actions:       map[string]bool{"allow": true, "deny": true},
		replyCh:       replyCh,
	}
	sess.state = "waiting_interaction"
	sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	sScope := proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
	updData := p.buildSessionUpdatedDataLocked(sess)
	p.mu.Unlock()

	p.notifier.InteractionRequested(scope, proxysdk.InteractionRequestedData{
		InteractionID: interID,
		Title:         "Run " + toolName,
		Presentation:  proxysdk.InteractionPresentation{Kind: "permission", Tone: "warning"},
		Inputs:        []proxysdk.InteractionInput{},
		Actions: []proxysdk.InteractionAction{
			{ID: "allow", Label: "Allow once", Style: "primary"},
			{ID: "deny", Label: "Deny", Style: "danger"},
		},
		Context: map[string]any{
			"toolCall": map[string]any{
				"title":    "Run " + toolName,
				"kind":     "other",
				"rawInput": proxysdk.RedactSensitiveValue(arguments),
			},
			"permissionOptionKinds": map[string]any{
				"allow": "allow_once",
				"deny":  "reject_once",
			},
		},
	})
	p.notifier.SessionUpdated(sScope, updData)

	select {
	case resp := <-replyCh:
		if resp.Ack != nil {
			if ctx.Err() != nil {
				resp.Ack <- ctx.Err()
			} else {
				resp.Ack <- nil
			}
		}
		if ctx.Err() != nil {
			return false
		}
		return resp.Outcome["outcome"] == "selected" && resp.Outcome["optionId"] == "allow"
	case <-at.terminatingCh:
		return false
	case <-at.done:
		return false
	case <-ctx.Done():
		return false
	}
}

func encodeACPHTTPMCPServer(svc proxysdk.HostServiceDescriptor) (map[string]any, error) {
	u, err := url.Parse(svc.Transport.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("External MCP service %q requires an absolute http(s) URL.", svc.ID))
	}
	keys := make([]string, 0, len(svc.Transport.Headers))
	for k, v := range svc.Transport.Headers {
		if strings.Contains(v, "gian_mcp_v1.") {
			return nil, proxysdk.ErrConfigValueInvalid("External MCP service cannot carry internal Gian MCP credentials.")
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	hdrs := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		hdrs = append(hdrs, map[string]any{"name": k, "value": svc.Transport.Headers[k]})
	}
	return map[string]any{
		"type":    "http",
		"name":    svc.ID,
		"url":     svc.Transport.URL,
		"headers": hdrs,
	}, nil
}

func (p *Proxy) prepareMCPServers(sessionID string, services []proxysdk.HostServiceDescriptor, hostOnly bool) ([]map[string]any, *StdioMCPRelay, error) {
	if len(services) == 0 {
		return []map[string]any{}, nil, nil
	}
	seen := make(map[string]bool)
	for _, svc := range services {
		if svc.ID == "" || svc.Protocol != "mcp" || svc.Transport.Type != "streamable-http" || svc.Transport.URL == "" {
			return nil, nil, proxysdk.ErrConfigValueInvalid("Invalid hostServices MCP descriptor.")
		}
		if seen[svc.ID] {
			return nil, nil, proxysdk.ErrConfigValueInvalid("Duplicate hostServices id.")
		}
		seen[svc.ID] = true
	}

	p.mu.Lock()
	nativeHTTP := p.nativeHttpAllowedLocked()
	canRelay := p.canRelayLocked()
	acpHTTPCapable := p.negotiated != nil && p.negotiated.AgentCapabilities != nil &&
		p.negotiated.AgentCapabilities.MCPCapabilities != nil &&
		p.negotiated.AgentCapabilities.MCPCapabilities.HTTP
	p.mu.Unlock()

	if nativeHTTP {
		servers := make([]map[string]any, 0, len(services))
		for _, svc := range services {
			if hostOnly && svc.ID != "gian" {
				continue
			}
			keys := make([]string, 0, len(svc.Transport.Headers))
			for k := range svc.Transport.Headers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			hdrs := make([]map[string]any, 0, len(keys))
			for _, k := range keys {
				hdrs = append(hdrs, map[string]any{"name": k, "value": svc.Transport.Headers[k]})
			}
			servers = append(servers, map[string]any{
				"type":    "http",
				"name":    svc.ID,
				"url":     svc.Transport.URL,
				"headers": hdrs,
			})
		}
		return servers, nil, nil
	}

	var gianServices []proxysdk.HostServiceDescriptor
	var externalServices []proxysdk.HostServiceDescriptor
	for _, svc := range services {
		if svc.ID == "gian" {
			gianServices = append(gianServices, svc)
		} else if !hostOnly {
			externalServices = append(externalServices, svc)
		}
	}

	servers := make([]map[string]any, 0, len(gianServices)+len(externalServices))
	var relay *StdioMCPRelay

	// P0-1 & R2-P0-1 & AGY-P1-6: Bound agy CLI MUST pass exact SHA-256 + version
	// relay qualification and use the Unix-socket stdio relay for the internal
	// "gian" service (NEVER forwarding Host bearer directly). Only enforce _meta
	// conversation_id scoped policy on isolated 1.5.27+ builds (mcpCapabilities.http: true);
	// older 1.5.20/1.5.24 builds do not send _meta conversation_id.
	if len(gianServices) > 0 {
		if !canRelay {
			return nil, nil, proxysdk.ErrCapabilityNotSupported("This Antigravity runtime build is not qualified for Gian MCP tools.")
		}
		p.mu.Lock()
		scoped := p.usesScopedRelayLocked()
		srvName := "gian"
		if !scoped {
			p.relaySeq++
			if p.relaySeq > 1 {
				srvName = fmt.Sprintf("gian_%d", p.relaySeq)
			}
		}
		p.mu.Unlock()

		var policy RelayToolPolicy
		if scoped {
			policy = p.scopedRelayPolicy(sessionID, false, func() *StdioMCPRelay { return relay })
		}
		var err error
		relay, err = NewStdioMCPRelay(srvName, gianServices, policy)
		if err != nil {
			return nil, nil, err
		}
		servers = append(servers, relay.ACPServerDescriptor(p.opts.SelfExecutable))
	}

	if len(externalServices) > 0 {
		if !acpHTTPCapable {
			if relay != nil {
				_ = relay.Close()
			}
			return nil, nil, proxysdk.ErrCapabilityNotSupported("This Antigravity runtime build does not support external HTTP MCP servers.")
		}
		for _, svc := range externalServices {
			entry, err := encodeACPHTTPMCPServer(svc)
			if err != nil {
				if relay != nil {
					_ = relay.Close()
				}
				return nil, nil, err
			}
			servers = append(servers, entry)
		}
	}

	return servers, relay, nil
}

// interruptActiveTurnForClose cancels any pending interaction cards on sess's
// active turn, sends ACP `session/cancel` (as a notification), and waits
// boundedly for the active prompt to reach a terminal result (AGY-P1-4, AGY-P1-5).
func (p *Proxy) interruptActiveTurnForClose(ctx context.Context, sess *agySession, suppressNotifications bool) error {
	p.mu.Lock()
	at := sess.activeTurn
	if at == nil || at.finished {
		p.mu.Unlock()
		return nil
	}
	at.cancelled = true
	var cancelledPerms []string
	for iid, perm := range at.perms {
		if !perm.resolved && !perm.failed {
			select {
			case perm.replyCh <- ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}:
			default:
			}
			if !perm.resolving {
				perm.resolved = true
				cancelledPerms = append(cancelledPerms, iid)
			}
		}
	}
	if sess.state == "waiting_interaction" && !at.terminating && !at.finished {
		sess.state = "running"
	}
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	nativeID := sess.nativeSessionID
	client := sess.client
	doneCh := at.done
	turnGen := at.gen
	p.mu.Unlock()

	if !suppressNotifications {
		for _, iid := range cancelledPerms {
			p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
				InteractionID: iid,
				Outcome:       "cancelled",
			})
		}
	}

	ctx, cancel := p.cancelContext(ctx)
	defer cancel()
	if client != nil && nativeID != "" {
		if err := cancelPrompt(ctx, client, at, nativeID); err != nil {
			select {
			case <-doneCh:
				return nil
			default:
			}
			if client.RunningGeneration() != turnGen {
				return nil
			}
			return mapACPErr(err)
		}
	}

	select {
	case <-doneCh:
		return nil
	case <-ctx.Done():
		select {
		case <-doneCh:
			return nil
		default:
		}
		if client != nil && client.RunningGeneration() != turnGen {
			return nil
		}
		return proxysdk.ErrRuntimeError("Antigravity session/cancel timed out.", true)
	}
}

// stopLaneIfIdle stops the lane's `agy` child process when no live sessions,
// active creates, or tracked capacity slots remain on that lane (AGY-P1-5).
func (p *Proxy) stopLaneIfIdle(laneKey string) {
	p.mu.Lock()
	if p.activeCreates[laneKey] > 0 {
		p.mu.Unlock()
		return
	}
	for _, s := range p.sessions {
		if !s.hostClosed && !s.retired && s.laneKey == laneKey {
			p.mu.Unlock()
			return
		}
	}
	for _, sl := range p.slots {
		if sl.laneKey == laneKey {
			p.mu.Unlock()
			return
		}
	}
	client := p.lanes[laneKey]
	p.mu.Unlock()

	if client != nil && client.RunningGeneration() > 0 {
		_ = client.Stop()
	}
}

func (p *Proxy) takeOverSession(ctx context.Context, existing *agySession) error {
	for {
		p.mu.Lock()
		if existing.slot != nil && existing.slot.state == "evicting" && existing.slot.reclaimDone != nil {
			waitCh := existing.slot.reclaimDone
			p.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return proxysdk.ErrSessionBusy("Cannot take over session while eviction is still in flight.", true)
			}
		}
		if existing.slot != nil && existing.slot.state == "evicting" {
			p.mu.Unlock()
			return proxysdk.ErrSessionBusy("Cannot take over session while evicting.", true)
		}
		existing.retired = true
		relay := existing.relay
		existing.relay = nil
		hasActive := existing.activeTurn != nil && !existing.activeTurn.finished
		p.mu.Unlock()

		if relay != nil {
			_ = relay.Close()
		}
		if hasActive {
			if err := p.interruptActiveTurnForClose(ctx, existing, true); err != nil {
				return proxysdk.ErrSessionBusy("agy has not confirmed that the previous turn of this session stopped; try again in a moment.", true)
			}
		}
		break
	}

	p.mu.Lock()
	if existing.hostClosed {
		p.mu.Unlock()
		return nil
	}
	nativeID := existing.nativeSessionID
	laneKey := existing.laneKey
	client := existing.client
	slot := existing.slot
	wasHibernated := existing.hibernated
	if slot != nil && !wasHibernated {
		slot.state = "evicting"
		slot.hostCloseRequested = true
		slot.reclaimDone = make(chan struct{})
	}
	p.mu.Unlock()

	// P1-4: Propagate takeover close failure cleanly before mutating live state.
	if client != nil && !wasHibernated {
		if _, err := client.CallBounded(ctx, "session/close", map[string]any{"sessionId": nativeID}); err != nil {
			p.mu.Lock()
			if slot != nil && p.slots[slot.id] == slot {
				slot.state = "live"
				slot.hostCloseRequested = false
				p.finishReclaimLocked(slot)
			}
			p.mu.Unlock()
			return mapACPErr(err)
		}
	}

	nk := nativeLaneKey{laneKey: laneKey, nativeID: nativeID}
	p.mu.Lock()
	existing.retired = true
	existing.hostClosed = true
	existing.slot = nil
	relay := existing.relay
	existing.relay = nil
	if slot != nil {
		delete(p.slots, slot.id)
		p.finishReclaimLocked(slot)
	}
	delete(p.byNative, nk)
	delete(p.nativeOwners, nk)
	p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, existing.id, existing.attemptToken)
	p.seqs.Delete(existing.streamID)
	p.mu.Unlock()

	if relay != nil {
		_ = relay.Close()
	}
	return nil
}

// reserveCapacitySlot atomically reserves 1 nativeSlot out of p.maxNative.
// Enforces R2-P1-3 (single eviction owner), R4-P1-4 (never recycles an unclosed
// native session while still live in its generation), and R4-P1-5 (retries closing
// unclosed_leaked slots so a transient eviction failure racing ordinary close never
// permanently wedges capacity).
func (p *Proxy) reserveCapacitySlot(ctx context.Context) (*nativeSlot, error) {
	triedLeaks := make(map[int64]bool)
	var lastCloseErr error

	for {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, proxysdk.ErrRuntimeUnavailable("Antigravity session capacity admission timed out.", true)
			}
			return nil, proxysdk.ErrCancelled("Antigravity session capacity admission cancelled.")
		}
		p.mu.Lock()
		// Purge any unclosed_leaked or collision_held slots whose runtime generation has already died.
		for id, s := range p.slots {
			if (s.state == "unclosed_leaked" || s.state == "collision_held") && (s.client == nil || s.nativeID == "" || s.client.Generation() != s.gen) {
				if s.nativeID != "" && s.state == "unclosed_leaked" {
					nk := nativeLaneKey{laneKey: s.laneKey, nativeID: s.nativeID}
					p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, s, s.ownerSessionID, s.attemptToken)
				}
				p.finishReclaimLocked(s)
				delete(p.slots, id)
			}
		}

		if len(p.slots) < p.maxNative {
			slot := &nativeSlot{
				id:    p.slotSeq.Add(1),
				state: "reserved",
			}
			p.slots[slot.id] = slot
			p.mu.Unlock()
			return slot, nil
		}

		// R4-P1-5 & R6-P1-4: First try reclaiming any unclosed_leaked slot using explicit
		// "reclaiming" state + single-flight reclaimDone so concurrent same-native operations serialize!
		var leakSlot *nativeSlot
		for _, s := range p.slots {
			if s.state == "unclosed_leaked" && !triedLeaks[s.id] && s.client != nil && s.nativeID != "" {
				leakSlot = s
				break
			}
		}
		if leakSlot != nil {
			nativeID := leakSlot.nativeID
			laneKey := leakSlot.laneKey
			nk := nativeLaneKey{laneKey: laneKey, nativeID: nativeID}
			// R7-P1-4: Never close or clear routing for a different live slot!
			if liveSess, ok := p.byNative[nk]; ok && liveSess != nil && liveSess.slot != nil && liveSess.slot != leakSlot && liveSess.slot.state == "live" {
				p.finishReclaimLocked(leakSlot)
				*leakSlot = nativeSlot{id: leakSlot.id, state: "reserved"}
				p.mu.Unlock()
				return leakSlot, nil
			}
			leakSlot.state = "reclaiming"
			leakSlot.reclaimDone = make(chan struct{})
			if lo := p.logicalOwners[nk]; lo != nil && lo.state == "unclosed_leaked" {
				lo.state = "reclaiming"
			}
			gen := leakSlot.gen
			client := leakSlot.client
			ownerID := leakSlot.ownerSessionID
			attemptToken := leakSlot.attemptToken
			p.mu.Unlock()

			_, closeErr := client.CallBounded(ctx, "session/close", map[string]any{"sessionId": nativeID})
			p.mu.Lock()
			if p.slots[leakSlot.id] != leakSlot {
				p.finishReclaimLocked(leakSlot)
				p.mu.Unlock()
				continue
			}
			if closeErr != nil && client.Generation() == gen {
				// R4-P1-4: Still unclosed in active generation — KEEP in p.slots!
				leakSlot.state = "unclosed_leaked"
				if lo := p.logicalOwners[nk]; lo != nil && lo.state == "reclaiming" {
					lo.state = "unclosed_leaked"
				}
				p.finishReclaimLocked(leakSlot)
				triedLeaks[leakSlot.id] = true
				lastCloseErr = closeErr
				p.mu.Unlock()
				continue
			}
			if curSess := p.byNative[nk]; curSess == nil || curSess.slot == nil || curSess.slot == leakSlot {
				delete(p.byNative, nk)
				delete(p.nativeOwners, nk)
			}
			p.finishReclaimLocked(leakSlot)
			// R5-P1-3 & R6-P1-4: Preserve logical ownership in "hibernated" state if an open session still owns nk!
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, leakSlot, ownerID, attemptToken)
			*leakSlot = nativeSlot{
				id:    leakSlot.id,
				state: "reserved",
			}
			p.mu.Unlock()
			return leakSlot, nil
		}

		canHibernate := p.negotiated != nil && p.negotiated.AgentCapabilities != nil &&
			p.negotiated.AgentCapabilities.SessionCapabilities != nil &&
			p.negotiated.AgentCapabilities.SessionCapabilities.Close != nil &&
			p.negotiated.AgentCapabilities.SessionCapabilities.Resume != nil

		var victim *agySession
		if canHibernate {
			for _, s := range p.sessions {
				if s.hostClosed || s.hibernated || s.isSidechat || s.activeTurn != nil || s.state != "idle" || s.pinCount > 0 {
					continue
				}
				if s.slot == nil || s.slot.state != "live" {
					continue
				}
				if victim == nil || s.lastActiveAt.Before(victim.lastActiveAt) {
					victim = s
				}
			}
		}
		if victim == nil {
			p.mu.Unlock()
			if lastCloseErr != nil {
				return nil, mapACPErr(lastCloseErr)
			}
			return nil, proxysdk.ErrConflict(fmt.Sprintf("Antigravity session capacity (%d) reached.", p.maxNative))
		}

		// R2-P1-3 & R6-P1-4: Mark victim slot evicting with reclaimDone waiter so concurrent
		// operations for the same native ID serialize cleanly while session/close is in flight!
		victimSlot := victim.slot
		victimSlot.state = "evicting"
		victimSlot.reclaimDone = make(chan struct{})
		nativeID := victim.nativeSessionID
		laneKey := victim.laneKey
		gen := victimSlot.gen
		client := victim.client
		p.mu.Unlock()

		_, closeErr := client.CallBounded(ctx, "session/close", map[string]any{"sessionId": nativeID})
		nk := nativeLaneKey{laneKey: laneKey, nativeID: nativeID}
		p.mu.Lock()
		if p.slots[victimSlot.id] != victimSlot {
			p.finishReclaimLocked(victimSlot)
			p.mu.Unlock()
			continue
		}
		if closeErr != nil {
			if victimSlot.hostCloseRequested || victim.hostClosed {
				// R4-P1-5: Ordinary session.close raced this failed eviction! Keep the
				// slot as unclosed_leaked so next reserveCapacitySlot/reserveLogicalOwner retries!
				delete(p.byNative, nk)
				delete(p.nativeOwners, nk)
				victim.slot = nil
				if client.Generation() == gen {
					victimSlot.state = "unclosed_leaked"
					victimSlot.hostCloseRequested = true
					p.finishReclaimLocked(victimSlot)
					if lo := p.logicalOwners[nk]; lo != nil && lo.sessionID == victim.id {
						lo.state = "unclosed_leaked"
					}
				} else {
					delete(p.slots, victimSlot.id)
					p.finishReclaimLocked(victimSlot)
					p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, victimSlot, victim.id, victimSlot.attemptToken)
				}
				p.mu.Unlock()
				return nil, mapACPErr(closeErr)
			}
			// Victim stays live/unhibernated on close failure!
			victimSlot.state = "live"
			p.finishReclaimLocked(victimSlot)
			p.mu.Unlock()
			return nil, mapACPErr(closeErr)
		}

		// Atomic 1-for-1 slot handoff to caller!
		delete(p.byNative, nk)
		delete(p.nativeOwners, nk)
		victim.slot = nil
		p.finishReclaimLocked(victimSlot)
		if victimSlot.hostCloseRequested || victim.hostClosed {
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, victimSlot, victim.id, victimSlot.attemptToken)
		} else {
			victim.hibernated = true
			if lo := p.logicalOwners[nk]; lo != nil && lo.sessionID == victim.id {
				lo.state = "hibernated"
			}
		}
		*victimSlot = nativeSlot{
			id:    victimSlot.id,
			state: "reserved",
		}
		p.mu.Unlock()
		return victimSlot, nil
	}
}

func (p *Proxy) wakeIfHibernated(ctx context.Context, sess *agySession) error {
	_, err := p.ensureAttachedOnRunningGeneration(ctx, sess)
	return err
}

// ensureAttachedOnRunningGeneration guarantees sess is live on the ACTUAL running
// ACP client generation before prompt/fork/sidechat execution (R6-P1-4, R6-P1-5, R6-P1-6):
//  1. Ensures ACP client is running and reads runningGen = client.RunningGeneration().
//  2. If sess already has a live slot matching runningGen, returns runningGen immediately.
//  3. If sess carries a stale-generation slot (e.g. gen1 exited while gen2 already started
//     before gen1's exit callback ran), detaches the stale physical slot and resumes on gen2!
//  4. Preserves late_settling tokens without overwriting (R6-P1-5) and serializes on any
//     in-flight reclamation via single-flight reclaimDone (R6-P1-4).
func (p *Proxy) ensureAttachedOnRunningGeneration(ctx context.Context, sess *agySession) (int64, error) {
	p.mu.Lock()
	if sess.hostClosed || sess.retired {
		p.mu.Unlock()
		return 0, proxysdk.ErrSessionNotFound("")
	}
	client := sess.client
	p.mu.Unlock()

	if client == nil {
		return 0, proxysdk.ErrRuntimeUnavailable("Antigravity ACP client is not initialized.", true)
	}
	if _, err := client.EnsureStarted(ctx); err != nil {
		return 0, mapACPErr(err)
	}

	nk := nativeLaneKey{laneKey: sess.laneKey, nativeID: sess.nativeSessionID}
	var (
		attemptToken int64
		nativeID     string
		laneKey      string
		cwd          string
		mcpServers   []map[string]any
	)
	for {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return 0, proxysdk.ErrRuntimeUnavailable("Antigravity session wake timed out.", true)
			}
			return 0, proxysdk.ErrCancelled("Antigravity session wake cancelled.")
		}
		p.mu.Lock()
		if sess.hostClosed || sess.retired {
			p.mu.Unlock()
			return 0, proxysdk.ErrSessionNotFound("")
		}
		runningGen := client.RunningGeneration()
		if runningGen == 0 {
			p.mu.Unlock()
			if _, err := client.EnsureStarted(ctx); err != nil {
				return 0, mapACPErr(err)
			}
			continue
		}
		if sess.slot != nil && sess.slot.state == "evicting" {
			p.mu.Unlock()
			return 0, proxysdk.ErrSessionBusy("Session is currently being hibernated; retry shortly.", true)
		}
		// Fast path: already live on the exact running generation!
		if !sess.hibernated && sess.slot != nil && sess.slot.state == "live" && sess.slot.gen == runningGen {
			p.mu.Unlock()
			return runningGen, nil
		}
		// R6-P1-6: Detach stale-generation live slot if ACP has already moved to a newer generation!
		if sess.slot != nil && sess.slot.gen != runningGen {
			staleSlot := sess.slot
			sess.slot = nil
			sess.hibernated = true
			delete(p.slots, staleSlot.id)
			p.finishReclaimLocked(staleSlot)
			if cur, ok := p.byNative[nk]; ok && cur == sess {
				delete(p.byNative, nk)
			}
			if owner, ok := p.nativeOwners[nk]; ok && owner == sess.id {
				delete(p.nativeOwners, nk)
			}
			p.logicalOwners[nk] = &nativeLogicalOwner{
				sessionID: sess.id,
				state:     "hibernated",
			}
		}

		lo := p.logicalOwners[nk]
		if lo != nil && lo.sessionID != sess.id {
			owner := lo.sessionID
			p.mu.Unlock()
			return 0, proxysdk.ErrConflict(fmt.Sprintf("Native session %s is owned by %s.", sess.nativeSessionID, owner))
		}
		// R6-P1-5: NEVER overwrite an in-flight attaching / late_settling / closing wake's
		// attemptToken or slot — reject cleanly while preserving the original token & capacity!
		if lo != nil && (lo.state == "attaching" || lo.state == "late_settling" || lo.state == "closing") {
			p.mu.Unlock()
			return 0, proxysdk.ErrSessionBusy("Session wake is already in progress or settling; retry shortly.", true)
		}

		// R6-P1-4: Serialize with any active-generation reclaiming / unclosed_leaked slot on nk!
		if phys := p.findBlockingPhysicalSlotLocked(nk); phys != nil {
			if phys.state == "reclaiming" || phys.state == "evicting" {
				waitCh := phys.reclaimDone
				p.mu.Unlock()
				if waitCh == nil {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					return 0, proxysdk.ErrCancelled("Cancelled waiting for native session reclamation.")
				}
			}
			if phys.state == "unclosed_leaked" {
				if err := p.reclaimPhysicalSlotOnceLocked(ctx, nk, phys); err != nil {
					p.mu.Unlock()
					return 0, err
				}
				p.mu.Unlock()
				continue
			}
			if phys.state == "late_settling" || phys.state == "prior_settled" {
				p.mu.Unlock()
				return 0, proxysdk.ErrSessionBusy("Session wake is still settling; retry shortly.", true)
			}
		}

		attemptToken = p.attemptSeq.Add(1)
		p.logicalOwners[nk] = &nativeLogicalOwner{
			sessionID:    sess.id,
			attemptToken: attemptToken,
			state:        "attaching",
		}
		nativeID = sess.nativeSessionID
		laneKey = sess.laneKey
		cwd = sess.cwd
		mcpServers = sess.mcpServers
		p.mu.Unlock()
		break
	}

	revertHibernated := true
	defer func() {
		if revertHibernated {
			p.mu.Lock()
			if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
				p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, nil, sess.id, attemptToken)
			}
			p.mu.Unlock()
		}
	}()

	slot, err := p.reserveCapacitySlot(ctx)
	if err != nil {
		return 0, err
	}
	reserved := true
	defer func() {
		if reserved {
			p.releaseSlot(slot)
		}
	}()

	wakeCtx, cancel := context.WithTimeout(ctx, p.createTimeout)
	defer cancel()

	resume := map[string]any{"sessionId": nativeID, "cwd": cwd, "mcpServers": mcpServers}
	if sess.toolProfile == proxysdk.HostOnly {
		resume["disableBuiltInTools"] = true
	}
	resRaw, latePending, gen, err := client.CallBoundedWithLateCleanup(wakeCtx, "session/resume", resume, func(lateGen int64, lateRaw json.RawMessage, lateErr error) {
		if lateErr != nil || len(lateRaw) == 0 {
			p.mu.Lock()
			delete(p.slots, slot.id)
			p.finishReclaimLocked(slot)
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, sess.id, attemptToken)
			p.mu.Unlock()
			return
		}
		lateNID, _ := parseACPSessionResponse(lateRaw, nativeID)
		p.closeLateNativeAndReconcile(client, laneKey, lateGen, lateNID, sess.id, slot, attemptToken, nk)
	})
	if err != nil {
		if latePending {
			p.mu.Lock()
			if p.slots[slot.id] == slot && slot.state == "reserved" {
				slot.state = "late_settling"
				slot.gen = gen
				slot.laneKey = laneKey
				slot.nativeID = nativeID
				slot.ownerSessionID = sess.id
				slot.attemptToken = attemptToken
				slot.client = client
			}
			if cur := p.logicalOwners[nk]; cur != nil && cur.attemptToken == attemptToken {
				cur.state = "late_settling"
				cur.lateSlot = slot
			}
			p.mu.Unlock()
			reserved = false
			revertHibernated = false
		}
		return 0, mapACPErr(err)
	}
	_, opts := parseACPSessionResponse(resRaw, nativeID)
	p.mu.Lock()
	if client.RunningGeneration() != gen || p.slots[slot.id] != slot {
		p.mu.Unlock()
		return 0, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended before wake commit.", true)
	}
	if sess.hostClosed || sess.retired {
		p.mu.Unlock()
		reserved = false
		revertHibernated = false
		p.rollbackFailedOpenSession(client, laneKey, gen, nativeID, sess.id, slot, attemptToken, nk)
		return 0, proxysdk.ErrSessionNotFound("")
	}
	slot.laneKey = laneKey
	slot.gen = gen
	slot.nativeID = nativeID
	slot.ownerSessionID = sess.id
	slot.attemptToken = attemptToken
	slot.state = "live"
	slot.hostCloseRequested = false
	slot.client = client
	sess.slot = slot
	sess.attemptToken = attemptToken
	sess.hibernated = false
	if len(opts) > 0 {
		sess.nativeOptions = opts
	}
	sess.lastActiveAt = time.Now()
	p.logicalOwners[nk] = &nativeLogicalOwner{
		sessionID:    sess.id,
		attemptToken: attemptToken,
		state:        "live",
	}
	p.nativeOwners[nk] = sess.id
	p.byNative[nk] = sess
	reserved = false
	revertHibernated = false
	p.mu.Unlock()
	return gen, nil
}

func parseACPSessionResponse(raw json.RawMessage, fallbackID string) (string, []ACPConfigOption) {
	var resp struct {
		SessionID     string            `json:"sessionId"`
		ConfigOptions []ACPConfigOption `json:"configOptions"`
	}
	_ = json.Unmarshal(raw, &resp)
	id := resp.SessionID
	if id == "" {
		id = fallbackID
	}
	return id, resp.ConfigOptions
}

func (p *Proxy) handleSessionGet(raw json.RawMessage) (proxysdk.SessionResult, error) {
	var params proxysdk.SessionGetParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" {
		return proxysdk.SessionResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid session.get params."}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.hostClosed || sess.isSidechat {
		return proxysdk.SessionResult{}, proxysdk.ErrSessionNotFound("")
	}
	return proxysdk.SessionResult{Session: p.snapshotLocked(sess)}, nil
}

func (p *Proxy) handleSessionClose(ctx context.Context, raw json.RawMessage) (proxysdk.OKResult, error) {
	var params proxysdk.SessionCloseParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.OKResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid session.close params."}
	}
	p.mu.Lock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.isSidechat || sess.streamID != params.StreamID {
		p.mu.Unlock()
		return proxysdk.OKResult{}, proxysdk.ErrSessionNotFound("")
	}
	laneKey := sess.laneKey
	if sess.hostClosed {
		p.mu.Unlock()
		p.stopLaneIfIdle(laneKey)
		return proxysdk.OKResult{OK: true}, nil
	}
	relay := sess.relay
	sess.relay = nil
	hasActive := sess.activeTurn != nil && !sess.activeTurn.finished
	p.mu.Unlock()

	if relay != nil {
		_ = relay.Close()
	}

	// AGY-P1-5: Interrupt any active turn and cancel pending interaction cards
	// BEFORE detaching/closing so notifications reach the Host prior to the close response.
	if hasActive {
		if err := p.interruptActiveTurnForClose(ctx, sess, false); err != nil {
			p.mu.Lock()
			stillActive := sess.activeTurn != nil && !sess.activeTurn.finished
			p.mu.Unlock()
			if stillActive {
				return proxysdk.OKResult{}, proxysdk.ErrRuntimeError("Close rejected because the native turn has not reached a terminal result.", true)
			}
		}
	}

	p.mu.Lock()
	if sess.hostClosed {
		p.mu.Unlock()
		p.stopLaneIfIdle(laneKey)
		return proxysdk.OKResult{OK: true}, nil
	}
	sess.hostClosed = true
	sess.state = "closed"
	nativeID := sess.nativeSessionID
	nk := nativeLaneKey{laneKey: sess.laneKey, nativeID: nativeID}
	client := sess.client
	lateRelay := sess.relay
	sess.relay = nil
	slot := sess.slot
	wasEvicting := slot != nil && slot.state == "evicting"
	p.seqs.Delete(sess.streamID)
	if cur, ok := p.byNative[nk]; ok && cur == sess {
		delete(p.byNative, nk)
	}
	if wasEvicting {
		// R2-P1-3 & R4-P1-5: Eviction owns the in-flight session/close transition!
		// Record hostCloseRequested so eviction either hands off cleanly (on close
		// success) or marks the slot unclosed_leaked (on close failure, allowing
		// subsequent reserveCapacitySlot retries to unwedge capacity!).
		slot.hostCloseRequested = true
	} else if slot != nil {
		slot.state = "evicting"
		slot.hostCloseRequested = true
		slot.reclaimDone = make(chan struct{})
		sess.slot = nil
		if owner, ok := p.nativeOwners[nk]; ok && owner == sess.id {
			delete(p.nativeOwners, nk)
		}
	} else {
		// R6-P1-3: Hibernated session closed explicitly. NEVER drop logical guard if
		// an unclosed_leaked / reclaiming / late_settling physical slot still exists for nk!
		if owner, ok := p.nativeOwners[nk]; ok && owner == sess.id {
			delete(p.nativeOwners, nk)
		}
		p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, nil, sess.id, sess.attemptToken)
	}
	p.mu.Unlock()

	if lateRelay != nil {
		_ = lateRelay.Close()
	}
	if !wasEvicting && slot != nil && client != nil {
		closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, closeErr := client.CallBounded(closeCtx, "session/close", map[string]any{"sessionId": nativeID})
		cancel()
		p.mu.Lock()
		if p.slots[slot.id] == slot {
			if closeErr == nil || client.Generation() != slot.gen {
				delete(p.slots, slot.id)
				p.finishReclaimLocked(slot)
				p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, sess.id, slot.attemptToken)
			} else {
				// R4-P1-4 & R4-P1-5: Keep unclosed native session tracked in p.slots until closed or retired!
				slot.state = "unclosed_leaked"
				slot.hostCloseRequested = true
				p.finishReclaimLocked(slot)
				if lo := p.logicalOwners[nk]; lo != nil && lo.sessionID == sess.id {
					lo.state = "unclosed_leaked"
				}
			}
		} else {
			p.finishReclaimLocked(slot)
		}
		p.mu.Unlock()
	}
	p.stopLaneIfIdle(laneKey)
	return proxysdk.OKResult{OK: true}, nil
}

func (p *Proxy) handleSessionNativeList(ctx context.Context, raw json.RawMessage) (proxysdk.SessionNativeListResult, error) {
	var params proxysdk.SessionNativeListParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return proxysdk.SessionNativeListResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid session.native.list params."}
	}
	rpcParams := map[string]any{}
	if params.CWD != "" {
		rpcParams["cwd"] = params.CWD
	}
	if params.Cursor != nil && *params.Cursor != "" {
		rpcParams["cursor"] = *params.Cursor
	}
	resRaw, err := p.plainClient.Call(ctx, "session/list", rpcParams, defaultRequestTimeout)
	if err != nil {
		return proxysdk.SessionNativeListResult{}, mapACPErr(err)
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
	_ = json.Unmarshal(resRaw, &resp)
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

// handleSessionReplay supports immutable cursor paging (`<replayStreamID>:<offset>`).
func (p *Proxy) handleSessionReplay(raw json.RawMessage) (proxysdk.SessionReplayResult, error) {
	var params proxysdk.SessionReplayParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" {
		return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid session.replay params."}
	}
	p.mu.Lock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.hostClosed || sess.isSidechat || sess.streamID != params.StreamID {
		p.mu.Unlock()
		return proxysdk.SessionReplayResult{}, proxysdk.ErrSessionNotFound("")
	}

	limit := params.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	var (
		replayID string
		events   []proxysdk.ReplayEvent
		start    int
	)
	if params.Cursor != nil && *params.Cursor != "" {
		parts := strings.SplitN(*params.Cursor, ":", 2)
		if len(parts) != 2 {
			p.mu.Unlock()
			return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid replay cursor."}
		}
		replayID = parts[0]
		if _, err := fmt.Sscanf(parts[1], "%d", &start); err != nil || start < 0 {
			p.mu.Unlock()
			return proxysdk.SessionReplayResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid replay cursor offset."}
		}
		snap, ok := sess.replayPages[replayID]
		if !ok {
			p.mu.Unlock()
			return proxysdk.SessionReplayResult{}, proxysdk.ErrConflict("Replay cursor expired or unknown.")
		}
		events = snap
	} else {
		replayID = proxysdk.NewUUID()
		events = make([]proxysdk.ReplayEvent, len(sess.replayLog))
		for i, ev := range sess.replayLog {
			ev.ReplayStreamID = replayID
			ev.Sequence = i + 1
			events[i] = ev
		}
		if len(sess.replayPages) >= 16 {
			sess.replayPages = make(map[string][]proxysdk.ReplayEvent)
		}
		sess.replayPages[replayID] = events
	}
	p.mu.Unlock()

	if start > len(events) {
		start = len(events)
	}
	end := start + limit
	var nextCursor *string
	if end < len(events) {
		c := fmt.Sprintf("%s:%d", replayID, end)
		nextCursor = &c
	} else {
		end = len(events)
	}
	slice := events[start:end]
	if slice == nil {
		slice = []proxysdk.ReplayEvent{}
	}
	return proxysdk.SessionReplayResult{
		ReplayStreamID: replayID,
		Events:         slice,
		NextCursor:     nextCursor,
	}, nil
}

func (p *Proxy) handleSessionFork(ctx context.Context, raw json.RawMessage) (proxysdk.SessionForkResult, error) {
	var params proxysdk.SessionForkParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SourceSessionID == "" || params.SessionID == "" {
		return proxysdk.SessionForkResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid session.fork params."}
	}
	if !p.supportsFork() {
		return proxysdk.SessionForkResult{}, proxysdk.ErrCapabilityNotSupported("This Antigravity runtime does not support session.fork.")
	}
	if params.Anchor.Type != "head" {
		return proxysdk.SessionForkResult{}, proxysdk.ErrCapabilityNotSupported("Antigravity supports head-only session.fork.")
	}

	fpBytes, _ := proxysdk.MarshalCompactJSON(params)
	fp := string(fpBytes)

	p.mu.Lock()
	// P1-10: Fork idempotency & target sessionId collision protection.
	if rec, ok := p.forks[params.SessionID]; ok {
		if rec.fingerprint == fp {
			res := rec.result
			p.mu.Unlock()
			return res, nil
		}
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("Fork target sessionId was reused with different parameters.")
	}
	if existing, exists := p.sessions[params.SessionID]; exists && !existing.hostClosed {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("Fork target sessionId is already attached.")
	}

	src := p.sessions[params.SourceSessionID]
	if src == nil || src.hostClosed || src.isSidechat || src.streamID != params.SourceStreamID {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrSessionNotFound("")
	}
	if src.gianTools || src.toolProfile == proxysdk.HostOnly {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrCapabilityNotSupported("Cannot fork an Antigravity session with Gian MCP tools attached.")
	}
	if src.activeTurn != nil {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrSessionBusy("Cannot fork while a turn is running.", true)
	}
	if len(src.finishedTurns) == 0 {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrForkBoundaryUnavailable("No finished turns to fork from.")
	}
	lastTurn := src.finishedTurns[len(src.finishedTurns)-1]
	// R2-P1-9: Deep-rebind copied replay events to child session ID & fresh replay stream!
	childReplayStreamID := proxysdk.NewUUID()
	clonedReplay := make([]proxysdk.ReplayEvent, len(src.replayLog))
	for i, ev := range src.replayLog {
		ev.EventID = proxysdk.NewUUID()
		ev.SessionID = params.SessionID
		ev.ReplayStreamID = childReplayStreamID
		ev.Sequence = i + 1
		clonedReplay[i] = ev
	}
	// R5-P1-7: Pin the fork source throughout admission AND session/fork so
	// reserveCapacitySlot can NEVER evict our own fork source!
	src.pinCount++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		src.pinCount--
		p.mu.Unlock()
	}()

	if err := p.wakeIfHibernated(ctx, src); err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	slot, err := p.reserveCapacitySlot(ctx)
	if err != nil {
		return proxysdk.SessionForkResult{}, err
	}
	reserved := true
	defer func() {
		if reserved {
			p.releaseSlot(slot)
		}
	}()

	attemptToken := p.attemptSeq.Add(1)
	forkCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	resRaw, latePending, gen, err := src.client.CallBoundedWithLateCleanup(forkCtx, "session/fork", map[string]any{
		"sessionId":  src.nativeSessionID,
		"cwd":        src.cwd,
		"mcpServers": []map[string]any{},
	}, func(lateGen int64, lateRaw json.RawMessage, lateErr error) {
		if lateErr != nil || len(lateRaw) == 0 {
			p.releaseSlot(slot)
			return
		}
		lateNID, _ := parseACPSessionResponse(lateRaw, "")
		p.closeLateNativeAndReconcile(src.client, src.laneKey, lateGen, lateNID, params.SessionID, slot, attemptToken, nativeLaneKey{})
	})
	if err != nil {
		if latePending {
			p.mu.Lock()
			if p.slots[slot.id] == slot && slot.state == "reserved" {
				slot.state = "late_settling"
				slot.gen = gen
				slot.laneKey = src.laneKey
				slot.ownerSessionID = params.SessionID
				slot.attemptToken = attemptToken
				slot.client = src.client
			}
			p.mu.Unlock()
			reserved = false
		}
		return proxysdk.SessionForkResult{}, mapACPErr(err)
	}
	newNativeID, opts := parseACPSessionResponse(resRaw, "")
	if newNativeID == "" {
		return proxysdk.SessionForkResult{}, proxysdk.ErrRuntimeError("Antigravity session/fork did not return sessionId.", false)
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	child := &agySession{
		id:                params.SessionID,
		streamID:          proxysdk.NewUUID(),
		nativeSessionID:   newNativeID,
		cwd:               src.cwd,
		state:             "idle",
		sessionConfig:     src.sessionConfig,
		nativeOptions:     opts,
		client:            src.client,
		laneKey:           src.laneKey,
		slot:              slot,
		attemptToken:      attemptToken,
		createdAt:         now,
		updatedAt:         now,
		lastActiveAt:      time.Now(),
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayLog:         clonedReplay,
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
		replayStreamID:    childReplayStreamID,
	}

	childNK := nativeLaneKey{laneKey: child.laneKey, nativeID: child.nativeSessionID}
	p.mu.Lock()
	// R5-P1-5: Revalidate generation & live slot before committing fork ownership.
	if src.client.Generation() != gen || p.slots[slot.id] != slot {
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended before fork commit.", true)
	}
	if existing, exists := p.sessions[child.id]; exists && !existing.hostClosed {
		p.mu.Unlock()
		reserved = false
		p.rollbackFailedOpenSession(src.client, child.laneKey, gen, newNativeID, child.id, slot, attemptToken, nativeLaneKey{})
		return proxysdk.SessionForkResult{}, proxysdk.ErrConflict("Fork target sessionId is already attached.")
	}
	// R5-P1-8 & R7-P1-4: Enforce BOTH logical owner AND physical slot/attemptToken guards!
	// Fork never pre-reserved childNK, so ANY existing logical owner (even with same Host ID
	// from an unresolved unclosed_leaked attachment!) OR blocking physical slot MUST fail
	// closed into "collision_held" rather than creating simultaneous unclosed_leaked + live slots!
	curLO := p.logicalOwners[childNK]
	physBlock := p.findBlockingPhysicalSlotLocked(childNK)
	if curLO != nil || (physBlock != nil && physBlock != slot) {
		owner := ""
		if curLO != nil {
			owner = curLO.sessionID
		} else if physBlock != nil {
			owner = physBlock.ownerSessionID
		}
		slot.laneKey = child.laneKey
		slot.gen = gen
		slot.nativeID = newNativeID
		slot.ownerSessionID = ""
		slot.attemptToken = attemptToken
		slot.state = "collision_held"
		slot.client = src.client
		reserved = false
		p.mu.Unlock()
		return proxysdk.SessionForkResult{}, proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned or unresolved in this lane by %s.", newNativeID, owner))
	}
	slot.laneKey = child.laneKey
	slot.gen = gen
	slot.nativeID = newNativeID
	slot.ownerSessionID = child.id
	slot.attemptToken = attemptToken
	slot.state = "live"
	slot.hostCloseRequested = false
	slot.client = src.client
	reserved = false
	p.logicalOwners[childNK] = &nativeLogicalOwner{
		sessionID:    child.id,
		attemptToken: attemptToken,
		state:        "live",
	}
	p.nativeOwners[childNK] = child.id
	p.sessions[child.id] = child
	p.byNative[childNK] = child
	result := proxysdk.SessionForkResult{
		Session: p.snapshotLocked(child),
		Origin: proxysdk.ForkOrigin{
			Kind:         "fork",
			SessionID:    params.SourceSessionID,
			TurnID:       lastTurn.TurnID,
			SourceTurnID: lastTurn.SourceTurnID,
		},
	}
	p.forks[child.id] = agyRecordedFork{fingerprint: fp, result: result}
	p.mu.Unlock()

	return result, nil
}

func (p *Proxy) handleSidechatCreate(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatCreateParams
	if err := json.Unmarshal(raw, &params); err != nil || params.ParentSessionID == "" || params.SidechatID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid sidechat.create params."}
	}
	if !p.supportsFork() {
		return proxysdk.SidechatResult{}, proxysdk.ErrCapabilityNotSupported("Side Chat requires session/fork.")
	}
	fpBytes, _ := proxysdk.MarshalCompactJSON(params)
	fp := string(fpBytes)

	p.mu.Lock()
	// R2-P1-6: Reject occupied ordinary session IDs; preserve idempotent retry & resumeRef for identical sidechat creates!
	if existing, exists := p.sessions[params.SidechatID]; exists && !existing.hostClosed {
		if !existing.isSidechat {
			p.mu.Unlock()
			return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id collides with an existing ordinary session.")
		}
		if existing.createFingerprint == fp {
			snap := p.sidechatSnapshotLocked(existing)
			p.mu.Unlock()
			return proxysdk.SidechatResult{Sidechat: snap}, nil
		}
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id was reused with different creation parameters.")
	}
	parent := p.sessions[params.ParentSessionID]
	if parent != nil && parent.toolProfile == proxysdk.HostOnly {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	if parent == nil || parent.hostClosed || parent.isSidechat || parent.streamID != params.ParentStreamID {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrSessionNotFound("")
	}
	if parent.activeTurn != nil {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("Parent session must be idle to open Side Chat.")
	}
	anchor := proxysdk.SidechatAnchor{Type: "empty"}
	if len(parent.finishedTurns) > 0 {
		last := parent.finishedTurns[len(parent.finishedTurns)-1]
		anchor = proxysdk.SidechatAnchor{Type: "turn", TurnID: last.TurnID, SourceTurnID: last.SourceTurnID}
	}
	parentRelay := parent.relay
	// R5-P1-7: Pin parent throughout admission AND session/fork so cap-1 sidechat
	// creation can NEVER evict its own parent!
	parent.pinCount++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		parent.pinCount--
		p.mu.Unlock()
	}()

	if err := p.wakeIfHibernated(ctx, parent); err != nil {
		return proxysdk.SidechatResult{}, err
	}
	// P1-4: Route sidechat creation through atomic capacity admission.
	slot, err := p.reserveCapacitySlot(ctx)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	reserved := true
	defer func() {
		if reserved {
			p.releaseSlot(slot)
		}
	}()

	// R2-P0-1 & AGY-P1-6: On isolated 1.5.27+ builds, branch parent's scoped MCP
	// relay with explicit Side Chat approval policy; on older non-isolated builds,
	// agy's fork shares the parent's live MCP connections without a second server.
	var scRelay *StdioMCPRelay
	scMCPServers := []map[string]any{}
	p.mu.Lock()
	scopedRelay := p.usesScopedRelayLocked()
	p.mu.Unlock()
	if parentRelay != nil && scopedRelay {
		scPolicy := p.scopedRelayPolicy(params.SidechatID, true, func() *StdioMCPRelay { return scRelay })
		var berr error
		scRelay, berr = parentRelay.Branch(scPolicy)
		if berr != nil {
			return proxysdk.SidechatResult{}, berr
		}
		scMCPServers = []map[string]any{scRelay.ACPServerDescriptor(p.opts.SelfExecutable)}
	}
	cleanupSCRelay := true
	defer func() {
		if cleanupSCRelay && scRelay != nil {
			_ = scRelay.Close()
		}
	}()

	attemptToken := p.attemptSeq.Add(1)
	forkCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	resRaw, latePending, gen, err := parent.client.CallBoundedWithLateCleanup(forkCtx, "session/fork", map[string]any{
		"sessionId":  parent.nativeSessionID,
		"cwd":        parent.cwd,
		"mcpServers": scMCPServers,
	}, func(lateGen int64, lateRaw json.RawMessage, lateErr error) {
		if lateErr != nil || len(lateRaw) == 0 {
			p.releaseSlot(slot)
			return
		}
		lateNID, _ := parseACPSessionResponse(lateRaw, "")
		p.closeLateNativeAndReconcile(parent.client, parent.laneKey, lateGen, lateNID, params.SidechatID, slot, attemptToken, nativeLaneKey{})
	})
	if err != nil {
		if latePending {
			p.mu.Lock()
			if p.slots[slot.id] == slot && slot.state == "reserved" {
				slot.state = "late_settling"
				slot.gen = gen
				slot.laneKey = parent.laneKey
				slot.ownerSessionID = params.SidechatID
				slot.attemptToken = attemptToken
				slot.client = parent.client
			}
			p.mu.Unlock()
			reserved = false
		}
		return proxysdk.SidechatResult{}, mapACPErr(err)
	}
	scNativeID, opts := parseACPSessionResponse(resRaw, "")
	if scNativeID == "" {
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("Antigravity session/fork did not return a Side Chat session.")
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	token, err := p.sidechat.Seal(proxysdk.SidechatResumeRecord{
		SidechatID:      params.SidechatID,
		ParentSessionID: params.ParentSessionID,
		NativeSessionID: scNativeID,
		Anchor:          anchor,
		SessionConfig:   parent.sessionConfig,
		CreatedAt:       now,
	})
	if err != nil {
		reserved = false
		p.rollbackFailedOpenSession(parent.client, parent.laneKey, gen, scNativeID, params.SidechatID, slot, attemptToken, nativeLaneKey{})
		return proxysdk.SidechatResult{}, proxysdk.ErrInternal(err.Error())
	}

	sc := &agySession{
		id:                params.SidechatID,
		streamID:          proxysdk.NewUUID(),
		nativeSessionID:   scNativeID,
		cwd:               parent.cwd,
		state:             "idle",
		sessionConfig:     parent.sessionConfig,
		nativeOptions:     opts,
		mcpServers:        scMCPServers,
		relay:             scRelay,
		gianTools:         scRelay != nil,
		client:            parent.client,
		laneKey:           parent.laneKey,
		slot:              slot,
		attemptToken:      attemptToken,
		createFingerprint: fp,
		isSidechat:        true,
		parentSessionID:   params.ParentSessionID,
		resumeRef:         token,
		anchor:            anchor,
		createdAt:         now,
		updatedAt:         now,
		lastActiveAt:      time.Now(),
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	scNK := nativeLaneKey{laneKey: sc.laneKey, nativeID: sc.nativeSessionID}
	p.mu.Lock()
	// R5-P1-5: Revalidate generation & live slot before committing sidechat ownership.
	if parent.client.Generation() != gen || p.slots[slot.id] != slot {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended before Side Chat commit.", true)
	}
	if existing, exists := p.sessions[sc.id]; exists && !existing.hostClosed {
		p.mu.Unlock()
		reserved = false
		p.rollbackFailedOpenSession(parent.client, sc.laneKey, gen, scNativeID, sc.id, slot, attemptToken, nativeLaneKey{})
		if existing.isSidechat && existing.createFingerprint == fp {
			p.mu.Lock()
			snap := p.sidechatSnapshotLocked(existing)
			p.mu.Unlock()
			return proxysdk.SidechatResult{Sidechat: snap}, nil
		}
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id is already attached.")
	}
	// R5-P1-8 & R7-P1-4: Enforce BOTH logical owner AND physical slot/attemptToken guards!
	// Side Chat create never pre-reserved scNK, so ANY existing logical owner (including an
	// unresolved unclosed_leaked attachment with the same Host ID!) OR blocking physical slot
	// MUST retain "collision_held" and reject with CONFLICT!
	curLO := p.logicalOwners[scNK]
	physBlock := p.findBlockingPhysicalSlotLocked(scNK)
	if curLO != nil || (physBlock != nil && physBlock != slot) {
		owner := ""
		if curLO != nil {
			owner = curLO.sessionID
		} else if physBlock != nil {
			owner = physBlock.ownerSessionID
		}
		slot.laneKey = sc.laneKey
		slot.gen = gen
		slot.nativeID = scNativeID
		slot.ownerSessionID = ""
		slot.attemptToken = attemptToken
		slot.state = "collision_held"
		slot.client = parent.client
		reserved = false
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned or unresolved in this lane by %s.", scNativeID, owner))
	}
	slot.laneKey = sc.laneKey
	slot.gen = gen
	slot.nativeID = scNativeID
	slot.ownerSessionID = sc.id
	slot.attemptToken = attemptToken
	slot.state = "live"
	slot.hostCloseRequested = false
	slot.client = parent.client
	reserved = false
	cleanupSCRelay = false
	p.logicalOwners[scNK] = &nativeLogicalOwner{
		sessionID:    sc.id,
		attemptToken: attemptToken,
		state:        "live",
	}
	p.nativeOwners[scNK] = sc.id
	p.sessions[sc.id] = sc
	p.byNative[scNK] = sc
	snap := p.sidechatSnapshotLocked(sc)
	p.mu.Unlock()

	return proxysdk.SidechatResult{Sidechat: snap}, nil
}

func (p *Proxy) handleSidechatResume(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatResult, error) {
	var params proxysdk.SidechatResumeParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SidechatID == "" || params.ResumeRef.ID == "" {
		return proxysdk.SidechatResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid sidechat.resume params."}
	}
	rec, _, err := p.sidechat.Unseal(params.ResumeRef.ID)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	// P1-9: Verify sealed sidechatId and parentSessionId identity match!
	if rec.SidechatID != params.SidechatID || rec.ParentSessionID != params.ParentSessionID {
		return proxysdk.SidechatResult{}, proxysdk.ErrSidechatUnavailable("Side Chat resume reference does not match session identity.")
	}
	p.mu.Lock()
	if existing, exists := p.sessions[params.SidechatID]; exists && !existing.hostClosed {
		if !existing.isSidechat {
			p.mu.Unlock()
			return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id collides with an existing ordinary session.")
		}
		// R2-P1-6: Idempotent sidechat.resume returns existing live snapshot (preserving
		// streamId & scoped relay with zero leak) and rejects conflicting resumeRef!
		if existing.resumeRef == params.ResumeRef.ID && existing.parentSessionID == params.ParentSessionID {
			snap := p.sidechatSnapshotLocked(existing)
			p.mu.Unlock()
			return proxysdk.SidechatResult{Sidechat: snap}, nil
		}
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id is already attached with a different resume reference.")
	}
	parent := p.sessions[params.ParentSessionID]
	if parent != nil && parent.toolProfile == proxysdk.HostOnly {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	var (
		client      *ACPClient
		laneKey     string
		cwd         = p.agyCWD
		parentRelay *StdioMCPRelay
	)
	if parent != nil && !parent.hostClosed {
		client = parent.client
		laneKey = parent.laneKey
		cwd = parent.cwd
		parentRelay = parent.relay
	}
	p.mu.Unlock()
	if client == nil {
		profile := BuildLaunchProfile(rec.SessionConfig, false)
		laneKey = profile.Key()
		client = p.getOrCreateLaneClient(profile)
	}

	// R4-P1-6 & R5-P1-4: Enforce identical atomic native-ID ownership reservation BEFORE
	// capacity admission/eviction and BEFORE session/resume so a detached
	// sidechat.resume can NEVER steal an ordinary session's native ID!
	scNK := nativeLaneKey{laneKey: laneKey, nativeID: rec.NativeSessionID}
	attemptToken := p.attemptSeq.Add(1)
	if err := p.reserveLogicalOwner(ctx, scNK, params.SidechatID, attemptToken); err != nil {
		return proxysdk.SidechatResult{}, err
	}
	hasLogicalReservation := true
	defer func() {
		if hasLogicalReservation {
			p.releaseLogicalOwner(scNK, attemptToken)
		}
	}()

	slot, err := p.reserveCapacitySlot(ctx)
	if err != nil {
		return proxysdk.SidechatResult{}, err
	}
	reserved := true
	defer func() {
		if reserved {
			p.releaseSlot(slot)
		}
	}()

	// R2-P1-6 & AGY-P1-6: Rebranch relay when resuming a Side Chat whose parent
	// has Gian MCP tools, attaching scoped policy only on isolated builds.
	var scRelay *StdioMCPRelay
	scMCPServers := []map[string]any{}
	p.mu.Lock()
	scopedRelay := p.usesScopedRelayLocked()
	p.mu.Unlock()
	if parentRelay != nil {
		var scPolicy RelayToolPolicy
		if scopedRelay {
			scPolicy = p.scopedRelayPolicy(params.SidechatID, true, func() *StdioMCPRelay { return scRelay })
		}
		var berr error
		scRelay, berr = parentRelay.Branch(scPolicy)
		if berr != nil {
			return proxysdk.SidechatResult{}, berr
		}
		scMCPServers = []map[string]any{scRelay.ACPServerDescriptor(p.opts.SelfExecutable)}
	}
	cleanupSCRelay := true
	defer func() {
		if cleanupSCRelay && scRelay != nil {
			_ = scRelay.Close()
		}
	}()

	resumeCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	resRaw, latePending, gen, err := client.CallBoundedWithLateCleanup(resumeCtx, "session/resume", map[string]any{
		"sessionId":  rec.NativeSessionID,
		"cwd":        cwd,
		"mcpServers": scMCPServers,
	}, func(lateGen int64, lateRaw json.RawMessage, lateErr error) {
		if lateErr != nil || len(lateRaw) == 0 {
			var (
				closePrior  bool
				priorClient *ACPClient
				priorGen    int64
				priorSlot   *nativeSlot
				priorToken  int64
			)
			p.mu.Lock()
			delete(p.slots, slot.id)
			p.finishReclaimLocked(slot)
			if lo := p.logicalOwners[scNK]; lo != nil {
				if lo.removePrior(attemptToken, slot) {
					// Predecessor attempt errored late; head attempt keeps ownership.
				} else if lo.attemptToken == attemptToken {
					closePrior, priorClient, priorGen, priorSlot, priorToken = p.demoteOrCloseLogicalOwnerLocked(scNK, slot, params.SidechatID, attemptToken)
				}
			}
			p.mu.Unlock()
			if closePrior {
				p.closeLateNativeAndReconcile(priorClient, laneKey, priorGen, scNK.nativeID, params.SidechatID, priorSlot, priorToken, scNK)
			}
			return
		}
		lateNID, _ := parseACPSessionResponse(lateRaw, rec.NativeSessionID)
		p.closeLateNativeAndReconcile(client, laneKey, lateGen, lateNID, params.SidechatID, slot, attemptToken, scNK)
	})
	if err != nil {
		if latePending {
			p.mu.Lock()
			if p.slots[slot.id] == slot && slot.state == "reserved" {
				slot.state = "late_settling"
				slot.gen = gen
				slot.laneKey = laneKey
				slot.nativeID = scNK.nativeID
				slot.ownerSessionID = params.SidechatID
				slot.attemptToken = attemptToken
				slot.client = client
			}
			if lo := p.logicalOwners[scNK]; lo != nil && lo.attemptToken == attemptToken && lo.state == "attaching" {
				lo.state = "late_settling"
				lo.lateSlot = slot
			}
			p.mu.Unlock()
			reserved = false
			hasLogicalReservation = false
		}
		return proxysdk.SidechatResult{}, mapACPErr(err)
	}
	_, opts := parseACPSessionResponse(resRaw, rec.NativeSessionID)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sc := &agySession{
		id:                params.SidechatID,
		streamID:          proxysdk.NewUUID(),
		nativeSessionID:   rec.NativeSessionID,
		cwd:               cwd,
		state:             "idle",
		sessionConfig:     rec.SessionConfig,
		nativeOptions:     opts,
		mcpServers:        scMCPServers,
		relay:             scRelay,
		gianTools:         scRelay != nil,
		client:            client,
		laneKey:           laneKey,
		slot:              slot,
		attemptToken:      attemptToken,
		isSidechat:        true,
		parentSessionID:   params.ParentSessionID,
		resumeRef:         params.ResumeRef.ID,
		anchor:            rec.Anchor,
		createdAt:         rec.CreatedAt,
		updatedAt:         now,
		lastActiveAt:      time.Now(),
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	if client.Generation() != gen || p.slots[slot.id] != slot {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation ended before Side Chat resume commit.", true)
	}
	if existing, exists := p.sessions[sc.id]; exists && !existing.hostClosed {
		if !existing.isSidechat {
			p.mu.Unlock()
			return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id collides with an existing ordinary session.")
		}
		if existing.resumeRef == params.ResumeRef.ID && existing.parentSessionID == params.ParentSessionID {
			snap := p.sidechatSnapshotLocked(existing)
			p.mu.Unlock()
			return proxysdk.SidechatResult{Sidechat: snap}, nil
		}
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict("Side Chat id is already attached with a different resume reference.")
	}
	if cur := p.logicalOwners[scNK]; cur != nil && (cur.sessionID != sc.id || (cur.attemptToken != 0 && cur.attemptToken != attemptToken)) {
		p.mu.Unlock()
		return proxysdk.SidechatResult{}, proxysdk.ErrConflict(fmt.Sprintf("Native session %s is already owned in this lane by %s.", rec.NativeSessionID, cur.sessionID))
	}
	var livePriors []*priorAttempt
	if cur := p.logicalOwners[scNK]; cur != nil {
		cur.consumeSettledPriorsLocked(p, slot)
		livePriors = cur.activePriorsLocked(p, slot)
	}
	slot.laneKey = laneKey
	slot.gen = gen
	slot.nativeID = rec.NativeSessionID
	slot.ownerSessionID = sc.id
	slot.attemptToken = attemptToken
	slot.state = "live"
	slot.hostCloseRequested = false
	slot.client = client
	reserved = false
	hasLogicalReservation = false
	cleanupSCRelay = false
	p.logicalOwners[scNK] = &nativeLogicalOwner{
		sessionID:    sc.id,
		attemptToken: attemptToken,
		state:        "live",
		priors:       livePriors,
	}
	p.nativeOwners[scNK] = sc.id
	p.sessions[sc.id] = sc
	p.byNative[scNK] = sc
	snap := p.sidechatSnapshotLocked(sc)
	p.mu.Unlock()
	return proxysdk.SidechatResult{Sidechat: snap}, nil
}

func (p *Proxy) handleSidechatClose(ctx context.Context, raw json.RawMessage) (proxysdk.SidechatCloseResult, error) {
	var params proxysdk.SidechatCloseParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SidechatID == "" || params.ResumeRef.ID == "" {
		return proxysdk.SidechatCloseResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid sidechat.close params."}
	}
	if alreadyClosed, deleted, closedID := p.sidechat.IsClosed(params.ResumeRef.ID); alreadyClosed {
		if closedID != "" && closedID != params.SidechatID {
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSidechatUnavailable("Side Chat resume reference does not match sidechatId.")
		}
		return proxysdk.SidechatCloseResult{OK: true, SidechatID: params.SidechatID, ProviderDataDeleted: deleted}, nil
	}
	// P1-9 & R2-P1-6: Verify sealed sidechatId, live stream, AND current live resumeRef BEFORE mutating!
	rec, _, err := p.sidechat.Unseal(params.ResumeRef.ID)
	if err != nil {
		return proxysdk.SidechatCloseResult{}, err
	}
	if rec.SidechatID != params.SidechatID {
		return proxysdk.SidechatCloseResult{}, proxysdk.ErrSidechatUnavailable("Side Chat resume reference does not match sidechatId.")
	}

	p.mu.Lock()
	sc := p.sessions[params.SidechatID]
	var preRelay *StdioMCPRelay
	var hasActive bool
	if sc != nil {
		if !sc.isSidechat {
			p.mu.Unlock()
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSessionNotFound("Session id is not a Side Chat.")
		}
		if params.StreamID != "" && sc.streamID != params.StreamID {
			p.mu.Unlock()
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSessionStale("Side Chat streamId does not match active stream.")
		}
		if !sc.hostClosed && sc.resumeRef != "" && sc.resumeRef != params.ResumeRef.ID {
			p.mu.Unlock()
			return proxysdk.SidechatCloseResult{}, proxysdk.ErrSidechatUnavailable("Side Chat resume reference does not match active Side Chat attachment.")
		}
		preRelay = sc.relay
		sc.relay = nil
		hasActive = !sc.hostClosed && sc.activeTurn != nil && !sc.activeTurn.finished
	}
	p.mu.Unlock()

	if preRelay != nil {
		_ = preRelay.Close()
	}
	if hasActive {
		if err := p.interruptActiveTurnForClose(ctx, sc, false); err != nil {
			p.mu.Lock()
			stillActive := sc.activeTurn != nil && !sc.activeTurn.finished
			p.mu.Unlock()
			if stillActive {
				return proxysdk.SidechatCloseResult{}, proxysdk.ErrRuntimeError("Close rejected because the native turn has not reached a terminal result.", true)
			}
		}
	}

	p.mu.Lock()
	var client *ACPClient
	var relay *StdioMCPRelay
	var slot *nativeSlot
	var scNK nativeLaneKey
	if sc = p.sessions[params.SidechatID]; sc != nil {
		sc.hostClosed = true
		sc.state = "closed"
		client = sc.client
		relay = sc.relay
		sc.relay = nil
		slot = sc.slot
		sc.slot = nil
		scNK = nativeLaneKey{laneKey: sc.laneKey, nativeID: sc.nativeSessionID}
		delete(p.byNative, scNK)
		delete(p.nativeOwners, scNK)
		if slot != nil {
			slot.state = "evicting"
			slot.hostCloseRequested = true
			slot.reclaimDone = make(chan struct{})
		} else {
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(scNK, nil, sc.id, sc.attemptToken)
		}
		p.seqs.Delete(sc.streamID)
	}
	p.mu.Unlock()

	if relay != nil {
		_ = relay.Close()
	}
	if client != nil {
		closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, closeErr := client.CallBounded(closeCtx, "session/close", map[string]any{"sessionId": rec.NativeSessionID})
		cancel()
		if slot != nil {
			p.mu.Lock()
			if p.slots[slot.id] == slot {
				if closeErr == nil || client.Generation() != slot.gen {
					delete(p.slots, slot.id)
					p.finishReclaimLocked(slot)
					p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(scNK, slot, params.SidechatID, slot.attemptToken)
				} else {
					slot.state = "unclosed_leaked"
					slot.hostCloseRequested = true
					p.finishReclaimLocked(slot)
					if lo := p.logicalOwners[scNK]; lo != nil && lo.sessionID == params.SidechatID {
						lo.state = "unclosed_leaked"
					}
				}
			} else {
				p.finishReclaimLocked(slot)
			}
			p.mu.Unlock()
		}
	}
	if scNK.laneKey != "" {
		p.stopLaneIfIdle(scNK.laneKey)
	}
	if err := p.sidechat.MarkClosed(params.ResumeRef.ID, params.SidechatID, false); err != nil {
		return proxysdk.SidechatCloseResult{}, proxysdk.ErrInternal(fmt.Sprintf("Failed to persist Side Chat close tombstone: %v", err))
	}
	return proxysdk.SidechatCloseResult{OK: true, SidechatID: params.SidechatID, ProviderDataDeleted: false}, nil
}

func (p *Proxy) handleTurnStart(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnStartParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.StreamID == "" || params.TurnID == "" || len(params.Input) == 0 {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid turn.start params."}
	}
	blocks, err := p.mapInputBlocks(params.Input)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}

	fpBytes, _ := proxysdk.MarshalCompactJSON(params)
	fp := string(fpBytes)

	p.mu.Lock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.hostClosed {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionNotFound("")
	}
	if sess.streamID != params.StreamID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionStale("Stream is no longer active.")
	}
	// P1-10: Turn idempotency & CONFLICT detection per conformance.ts:291-306.
	if prevFP, exists := sess.turnFingerprints[params.TurnID]; exists {
		p.mu.Unlock()
		if prevFP == fp {
			return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
		}
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrConflict(fmt.Sprintf("Turn %s was reused with different input.", params.TurnID))
	}
	if sess.activeTurn != nil {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Session already has an active turn.", true)
	}
	sess.turnFingerprints[params.TurnID] = fp
	p.mu.Unlock()

	attachedGen, err := p.ensureAttachedOnRunningGeneration(ctx, sess)
	if err != nil {
		p.mu.Lock()
		delete(sess.turnFingerprints, params.TurnID)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, err
	}

	p.mu.Lock()
	nativeOpts := append([]ACPConfigOption(nil), sess.nativeOptions...)
	turnClient := sess.client
	turnNativeID := sess.nativeSessionID
	p.mu.Unlock()
	if len(params.Config) > 0 {
		updatedOpts, cfgErr := p.applyNativeConfig(ctx, turnClient, turnNativeID, nativeOpts, params.Config)
		if cfgErr != nil && shouldRefreshConfigOnTurnError(nativeOpts, params.Config, cfgErr) {
			if probed, ok := p.probeConfigOptions(ctx, turnClient, turnNativeID, nativeOpts, p.configRefreshTimeout); ok {
				refreshed := mergeConfigOptionsPreservingModel(nativeOpts, probed)
				p.mu.Lock()
				sess.nativeOptions = refreshed
				p.rememberLiveModeLocked(refreshed)
				p.mu.Unlock()
				updatedOpts, cfgErr = p.applyNativeConfig(ctx, turnClient, turnNativeID, refreshed, params.Config)
			}
		}
		if cfgErr != nil {
			p.mu.Lock()
			delete(sess.turnFingerprints, params.TurnID)
			p.mu.Unlock()
			return proxysdk.AcceptedTurnResult{}, cfgErr
		}
		if len(updatedOpts) > 0 {
			p.mu.Lock()
			sess.nativeOptions = mergeConfigOptionsPreservingModel(sess.nativeOptions, updatedOpts)
			p.rememberLiveModeLocked(sess.nativeOptions)
			p.mu.Unlock()
		}
	}

	sent := make(chan struct{})
	at := &agyActiveTurn{
		promptSent:       sent,
		turnID:           params.TurnID,
		sourceTurnID:     params.TurnID,
		contentOpen:      make(map[string]string),
		contentText:      make(map[string]string),
		activityOpen:     make(map[string]string),
		activities:       make(map[string]*agyToolActivity),
		toolDiffs:        make(map[string][]toolDiffItem),
		toolTitles:       make(map[string]string),
		toolKinds:        make(map[string]string),
		perms:            make(map[string]*agyPendingPerm),
		promptSeq:        1,
		promptOwner:      1,
		supersedeWaiters: make(map[int64]chan struct{}),
		terminatingCh:    make(chan struct{}),
		done:             make(chan struct{}),
	}

	p.mu.Lock()
	// R6-P1-6: Revalidate that the attachment's generation STILL matches the actual
	// running ACP client generation before starting the turn & sending session/prompt!
	if sess.hostClosed || sess.retired || sess.slot == nil || sess.slot.state != "live" ||
		sess.slot.gen != attachedGen || sess.client == nil || sess.client.RunningGeneration() != attachedGen {
		delete(sess.turnFingerprints, params.TurnID)
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeUnavailable("Antigravity ACP generation changed before turn start; retry.", true)
	}
	at.gen = attachedGen
	sess.activeTurn = at
	sess.state = "running"
	sess.turnsRun++
	sess.lastActiveAt = time.Now()
	sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyTurnStarted, map[string]any{})
	p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyInputRecorded, proxysdk.InputRecordedData{Input: params.Input})
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	sScope := proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
	updData := p.buildSessionUpdatedDataLocked(sess)
	nativeID := sess.nativeSessionID
	client := sess.client
	p.mu.Unlock()

	p.notifier.TurnStarted(scope)
	p.notifier.SessionUpdated(sScope, updData)
	go func() {
		raw, err := client.promptOnGeneration(context.Background(), attachedGen, map[string]any{
			"sessionId": nativeID,
			"prompt":    blocks,
		}, sent)
		p.settlePromptResult(sess, at, 1, raw, err)
	}()

	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) appendReplayLocked(sess *agySession, srcTurnID, method string, data any) {
	sess.replayLog = append(sess.replayLog, proxysdk.ReplayEvent{
		Method:         method,
		EventID:        proxysdk.NewUUID(),
		SessionID:      sess.id,
		ReplayStreamID: sess.replayStreamID,
		Sequence:       len(sess.replayLog) + 1,
		SourceTurnID:   srcTurnID,
		EmittedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		Data:           data,
	})
}

func (p *Proxy) settlePromptResult(sess *agySession, at *agyActiveTurn, seq int64, raw json.RawMessage, err error) {
	p.mu.Lock()
	if sess.activeTurn != at || at.finished || at.terminating {
		p.mu.Unlock()
		return
	}
	if at.promptOwner != seq {
		// AGY-P1-3: A steer took the turn over: agy ends the superseded prompt as
		// soon as it accepts the new one. Keep its outcome in case the steer is refused.
		at.superseded = &promptOutcome{seq: seq, raw: raw, err: err, hasErr: err != nil}
		if ch, ok := at.supersedeWaiters[seq]; ok {
			delete(at.supersedeWaiters, seq)
			close(ch)
		}
		p.mu.Unlock()
		return
	}
	cancelled := at.cancelled
	p.mu.Unlock()

	if err != nil {
		p.finishTurnFailed(sess, at, acpErrToRuntimeError(err))
		return
	}
	var resp struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(raw, &resp)
	p.finishTurnCompleted(sess, at, mapACPStopReason(resp.StopReason, cancelled), proxysdk.PromptUsage(raw))
}

// refuseSteer hands the active turn back to the prompt a refused steer would
// have superseded, replaying its outcome if it already ended in the meantime.
func (p *Proxy) refuseSteer(sess *agySession, at *agyActiveTurn, previous, seq int64) {
	p.mu.Lock()
	delete(at.supersedeWaiters, previous)
	if sess.activeTurn != at || at.finished || at.terminating || at.promptOwner != seq {
		p.mu.Unlock()
		return
	}
	at.promptOwner = previous
	ended := at.superseded
	at.superseded = nil
	cancelled := at.cancelled
	p.mu.Unlock()

	if ended == nil || ended.seq != previous {
		return
	}
	if ended.hasErr {
		p.finishTurnFailed(sess, at, acpErrToRuntimeError(ended.err))
		return
	}
	var resp struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(ended.raw, &resp)
	p.finishTurnCompleted(sess, at, mapACPStopReason(resp.StopReason, cancelled), proxysdk.PromptUsage(ended.raw))
}

func (p *Proxy) handleTurnSteer(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnSteerParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.TurnID == "" || len(params.Input) == 0 {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid turn.steer params."}
	}
	blocks, err := p.mapInputBlocks(params.Input)
	if err != nil {
		return proxysdk.AcceptedTurnResult{}, err
	}

	p.mu.Lock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.hostClosed || sess.streamID != params.StreamID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionNotFound("")
	}
	at := sess.activeTurn
	if at == nil || at.turnID != params.TurnID || at.finished || at.terminating {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("")
	}
	if at.cancelled {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Cannot steer while turn is cancelling.", true)
	}
	hasOpenPerm := false
	for _, perm := range at.perms {
		if !perm.resolved && !perm.failed {
			hasOpenPerm = true
			break
		}
	}
	if sess.state == "waiting_interaction" || hasOpenPerm {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionBusy("Cannot steer while waiting for an approval response.", true)
	}
	if at.supersedeWaiters == nil {
		at.supersedeWaiters = make(map[int64]chan struct{})
	}
	if at.promptSeq == 0 {
		at.promptSeq = 1
		at.promptOwner = 1
	}
	previous := at.promptOwner
	at.promptSeq++
	seq := at.promptSeq
	supCh := make(chan struct{})
	at.supersedeWaiters[previous] = supCh
	at.promptOwner = seq
	at.steered = true
	previousSent, sent := at.promptSent, make(chan struct{})
	at.promptSent = sent
	turnGen := at.gen
	nativeID := sess.nativeSessionID
	client := sess.client
	p.mu.Unlock()

	steerResCh := make(chan promptOutcome, 1)
	steerErrClaimed := make(chan bool, 1)
	go func() {
		if previousSent != nil {
			<-previousSent
		}
		respRaw, callErr := client.promptOnGeneration(context.Background(), turnGen, map[string]any{
			"sessionId": nativeID,
			"prompt":    blocks,
		}, sent)
		steerResCh <- promptOutcome{seq: seq, raw: respRaw, err: callErr, hasErr: callErr != nil}
		if callErr != nil {
			if <-steerErrClaimed {
				return
			}
		}
		p.settlePromptResult(sess, at, seq, respRaw, callErr)
	}()

	acceptTimer := time.NewTimer(p.steerAcceptWait)
	defer acceptTimer.Stop()
	var refusedErr error
	select {
	case <-supCh:
		// Previous prompt ended -> steer accepted.
	case out := <-steerResCh:
		if out.hasErr {
			refusedErr = out.err
		}
	case <-acceptTimer.C:
		// Bounded accept wait elapsed -> treat as accepted.
	case <-at.done:
		// Turn already ended.
	}

	p.mu.Lock()
	delete(at.supersedeWaiters, previous)
	stillOwner := sess.activeTurn == at && !at.finished && !at.terminating && at.promptOwner == seq
	p.mu.Unlock()

	if refusedErr != nil && stillOwner {
		steerErrClaimed <- true
		p.refuseSteer(sess, at, previous, seq)
		return proxysdk.AcceptedTurnResult{}, mapACPErr(refusedErr)
	}
	steerErrClaimed <- false
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func (p *Proxy) cancelContext(ctx context.Context) (context.Context, context.CancelFunc) {
	wait := p.cancelTimeout
	if wait <= 0 {
		wait = defaultCancelTimeout
	}
	return context.WithTimeout(ctx, wait)
}

// Once cancelled is set under p.mu, no more steers can replace promptSent.
// ACP ignores a cancel preceding its prompt, even on a serialized writer.
func cancelPrompt(ctx context.Context, client *ACPClient, at *agyActiveTurn, nativeID string) error {
	if at.promptSent != nil {
		select {
		case <-at.promptSent:
		case <-at.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-at.done:
		return nil
	default:
		return client.notifyOnGeneration(ctx, at.gen, "session/cancel", map[string]any{"sessionId": nativeID})
	}
}

// handleTurnInterrupt sends ACP `session/cancel` as a JSON-RPC NOTIFICATION
// (no `id`, no reply awaited) per P1-2 and waits up to 10s for the active prompt to finish.
func (p *Proxy) handleTurnInterrupt(ctx context.Context, raw json.RawMessage) (proxysdk.AcceptedTurnResult, error) {
	var params proxysdk.TurnInterruptParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.TurnID == "" {
		return proxysdk.AcceptedTurnResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid turn.interrupt params."}
	}
	p.mu.Lock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.hostClosed || sess.streamID != params.StreamID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrSessionNotFound("")
	}
	at := sess.activeTurn
	if at == nil || at.turnID != params.TurnID {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrTurnNotFound("")
	}
	at.cancelled = true
	nativeID := sess.nativeSessionID
	client := sess.client
	p.mu.Unlock()

	ctx, cancel := p.cancelContext(ctx)
	defer cancel()
	if err := cancelPrompt(ctx, client, at, nativeID); err != nil {
		return proxysdk.AcceptedTurnResult{}, mapACPErr(err)
	}
	select {
	case <-at.done:
	case <-ctx.Done():
		return proxysdk.AcceptedTurnResult{}, proxysdk.ErrRuntimeError("Antigravity session/cancel was not confirmed in time.", true)
	}
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: params.TurnID}, nil
}

func canonicalAgyInteractionFP(actionID string, values map[string]any) string {
	b, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"actionId": actionID,
		"values":   values,
	})
	return string(b)
}

func (p *Proxy) handleInteractionRespond(ctx context.Context, raw json.RawMessage) (proxysdk.InteractionRespondResult, error) {
	var params proxysdk.InteractionRespondParams
	if err := json.Unmarshal(raw, &params); err != nil || params.SessionID == "" || params.InteractionID == "" || params.ActionID == "" {
		return proxysdk.InteractionRespondResult{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid interaction.respond params."}
	}
	respFP := canonicalAgyInteractionFP(params.ActionID, params.Values)

	p.mu.Lock()
	sess := p.sessions[params.SessionID]
	if sess == nil || sess.hostClosed || sess.streamID != params.StreamID {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrSessionNotFound("")
	}
	// P1-10 & R2-P1-7: Scope response ledger and reject changed decisions with CONFLICT.
	ledgerKey := params.InteractionID + "\x00" + params.ResponseID
	if prevFP, ok := sess.interactionLedger[ledgerKey]; ok {
		p.mu.Unlock()
		if prevFP == respFP {
			return proxysdk.InteractionRespondResult{Accepted: true, InteractionID: params.InteractionID, ResponseID: params.ResponseID}, nil
		}
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrConflict("Interaction responseId was reused with a different decision.")
	}
	at := sess.activeTurn
	if at == nil || at.turnID != params.TurnID || at.finished || at.terminating {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrTurnNotFound("")
	}
	perm := at.perms[params.InteractionID]
	// R4-P1-7: Reject immediately if this permission was already resolved, resolving, or retired after delivery failure!
	if perm == nil || perm.resolved || perm.resolving || perm.failed {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionNotFound("")
	}
	if !perm.actions[params.ActionID] {
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, proxysdk.ErrInteractionActionNotFound("")
	}
	// R2-P1-11 & R4-P1-7: Hold inflightRespond so terminal cleanup waits until
	// interaction.resolved is emitted; terminatingCh unblocks any wait immediately
	// if terminal cleanup begins, preventing AB-BA deadlock!
	perm.resolving = true
	at.inflightRespond++
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	p.mu.Unlock()

	// R2-P1-7 & R4-P1-7: Bound BOTH initial send AND ack wait against ctx.Done(),
	// at.terminatingCh, at.done, and a bounded timer!
	ackCh := make(chan error, 1)
	delivered := false
	var writeErr error
	sendTimer := time.NewTimer(5 * time.Second)
	select {
	case perm.replyCh <- ACPPermissionResponse{
		Outcome: map[string]any{"outcome": "selected", "optionId": params.ActionID},
		Ack:     ackCh,
	}:
		delivered = true
	case <-at.terminatingCh:
		writeErr = proxysdk.ErrTurnNotFound("Turn ended before interaction response could be delivered.")
	case <-at.done:
		writeErr = proxysdk.ErrTurnNotFound("Turn ended before interaction response could be delivered.")
	case <-ctx.Done():
		writeErr = proxysdk.ErrCancelled("Interaction response cancelled before delivery.")
	case <-sendTimer.C:
		writeErr = proxysdk.ErrRuntimeUnavailable("Timed out delivering interaction response to permission handler.", true)
	}
	sendTimer.Stop()

	if delivered {
		ackTimer := time.NewTimer(6 * time.Second)
		select {
		case writeErr = <-ackCh:
		case <-at.terminatingCh:
			select {
			case writeErr = <-ackCh:
			default:
				writeErr = proxysdk.ErrTurnNotFound("Turn ended before permission write was acknowledged.")
			}
		case <-at.done:
			select {
			case writeErr = <-ackCh:
			default:
				writeErr = proxysdk.ErrTurnNotFound("Turn ended before permission write was acknowledged.")
			}
		case <-ctx.Done():
			select {
			case writeErr = <-ackCh:
			default:
				writeErr = proxysdk.ErrCancelled("Interaction response cancelled before acknowledgement.")
			}
		case <-ackTimer.C:
			writeErr = proxysdk.ErrRuntimeUnavailable("Timed out waiting for Antigravity ACP permission write.", true)
		}
		ackTimer.Stop()
	}

	p.mu.Lock()
	perm.resolving = false
	if !delivered {
		at.inflightRespond--
		p.permCond.Broadcast()
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, mapACPErr(writeErr)
	}
	if writeErr != nil {
		// R2-P1-7 & R4-P1-7: Never commit ledger when ACP writer failed, AND
		// retire this failed permission delivery so retries cannot block on the
		// already-consumed one-shot replyCh or deadlock terminal cleanup!
		perm.failed = true
		at.inflightRespond--
		p.permCond.Broadcast()
		p.mu.Unlock()
		return proxysdk.InteractionRespondResult{}, mapACPErr(writeErr)
	}
	perm.resolved = true
	sess.interactionLedger[ledgerKey] = respFP
	var emitStateUpd bool
	var sScope proxysdk.SessionScope
	var updData proxysdk.SessionUpdatedData
	if !at.terminating && !at.finished {
		sess.state = "running"
		sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		sScope = proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
		updData = p.buildSessionUpdatedDataLocked(sess)
		emitStateUpd = true
	}
	p.mu.Unlock()

	p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
		InteractionID: params.InteractionID,
		Outcome:       "submitted",
		ActionID:      params.ActionID,
	})
	if emitStateUpd {
		p.notifier.SessionUpdated(sScope, updData)
	}

	p.mu.Lock()
	at.inflightRespond--
	p.permCond.Broadcast()
	p.mu.Unlock()

	return proxysdk.InteractionRespondResult{
		Accepted:      true,
		InteractionID: params.InteractionID,
		ResponseID:    params.ResponseID,
	}, nil
}

func (p *Proxy) onPermissionRequest(laneKey string, req ACPPermissionRequest) ACPPermissionResponse {
	nk := nativeLaneKey{laneKey: laneKey, nativeID: req.SessionID}
	p.mu.Lock()
	sess := p.byNative[nk]
	if sess == nil || sess.hostClosed || sess.retired || sess.activeTurn == nil || sess.activeTurn.finished || sess.activeTurn.terminating {
		p.mu.Unlock()
		return ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	at := sess.activeTurn

	// Auto-allow policy for Gian MCP stdio relay tools. In a Side Chat whose relay asks
	// the user itself (scopedRelayPolicy), agy's own question would be a second card.
	if sess.gianTools && sess.relay != nil && (!sess.isSidechat || sess.relay.policy != nil) && asksAboutRelayTool(req.ToolCall, sess.relay) {
		for _, opt := range req.Options {
			if opt.Kind == "allow_once" {
				p.mu.Unlock()
				return ACPPermissionResponse{Outcome: map[string]any{"outcome": "selected", "optionId": opt.OptionID}}
			}
		}
	}

	if sess.toolProfile == proxysdk.HostOnly {
		p.mu.Unlock()
		return ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
	seq := p.permSeq.Add(1)
	interID := fmt.Sprintf("perm:%s:%s:%d", sess.id, at.turnID, seq)
	actions := make([]proxysdk.InteractionAction, 0, len(req.Options))
	actionSet := make(map[string]bool, len(req.Options))
	optionKinds := make(map[string]any, len(req.Options))
	for _, opt := range req.Options {
		style := "primary"
		if strings.HasPrefix(opt.Kind, "reject") {
			style = "danger"
		}
		actions = append(actions, proxysdk.InteractionAction{
			ID:    opt.OptionID,
			Label: opt.Name,
			Style: style,
		})
		actionSet[opt.OptionID] = true
		optionKinds[opt.OptionID] = opt.Kind
	}
	if len(actions) == 0 {
		p.mu.Unlock()
		return ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}

	replyCh := make(chan ACPPermissionResponse, 1)
	at.perms[interID] = &agyPendingPerm{
		interactionID: interID,
		actions:       actionSet,
		replyCh:       replyCh,
	}
	sess.state = "waiting_interaction"
	sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	sScope := proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
	updData := p.buildSessionUpdatedDataLocked(sess)
	title, _ := req.ToolCall["title"].(string)
	if title == "" {
		title = "Approve action"
	} else {
		title = workspaceTitle(title, toolPaths(req.ToolCall["locations"], req.ToolCall["content"]), sess.cwd, p.processCWD())
	}
	hostToolCall := map[string]any{}
	for k, v := range req.ToolCall {
		if k == "_meta" {
			continue
		}
		hostToolCall[k] = proxysdk.RedactSensitiveValue(v)
	}
	if _, hasTitle := req.ToolCall["title"]; hasTitle {
		hostToolCall["title"] = proxysdk.RedactSensitiveText(title)
	}
	p.mu.Unlock()

	p.notifier.InteractionRequested(scope, proxysdk.InteractionRequestedData{
		InteractionID: interID,
		Title:         title,
		Presentation:  proxysdk.InteractionPresentation{Kind: "permission", Tone: "warning"},
		Inputs:        []proxysdk.InteractionInput{},
		Actions:       actions,
		Context: map[string]any{
			"toolCall":              hostToolCall,
			"permissionOptionKinds": optionKinds,
		},
	})
	p.notifier.SessionUpdated(sScope, updData)

	select {
	case resp := <-replyCh:
		return resp
	case <-at.terminatingCh:
		return ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	case <-at.done:
		return ACPPermissionResponse{Outcome: map[string]any{"outcome": "cancelled"}}
	}
}

func (p *Proxy) onSessionUpdate(laneKey string, n ACPSessionNotification) {
	var upd map[string]any
	if err := json.Unmarshal(n.Update, &upd); err != nil {
		return
	}
	kind, _ := upd["sessionUpdate"].(string)
	nk := nativeLaneKey{laneKey: laneKey, nativeID: n.SessionID}

	p.mu.Lock()
	// R2-P1-2 & R4-P2-1 & R5-P1-5: Capture & deliver delayed/early config_option_update
	// STRICTLY matching runtime generation!
	if kind == "config_option_update" {
		var cfgUpd struct {
			ConfigOptions []ACPConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(n.Update, &cfgUpd) == nil && len(cfgUpd.ConfigOptions) > 0 {
			genKey := nativeGenKey{laneKey: laneKey, gen: n.Generation, nativeID: n.SessionID}
			if w, waiting := p.pendingOptions[genKey]; waiting && w.gen == n.Generation {
				select {
				case w.ch <- cfgUpd.ConfigOptions:
				default:
				}
			} else if p.activeCreates[laneKey] > 0 && p.byNative[nk] == nil && hasHydratedModelOption(cfgUpd.ConfigOptions) {
				now := time.Now()
				for k, e := range p.earlyOptions {
					if now.Sub(e.receivedAt) > p.createTimeout || (k.laneKey == laneKey && e.gen != n.Generation) {
						delete(p.earlyOptions, k)
					}
				}
				if len(p.earlyOptions) >= 32 {
					p.earlyOptions = make(map[nativeLaneKey]earlyOptionEntry)
				}
				p.earlyOptions[nk] = earlyOptionEntry{
					gen:        n.Generation,
					opts:       cfgUpd.ConfigOptions,
					receivedAt: now,
				}
			}
		}
	}
	// Capture ACP available_commands_update even before session attachment completes
	// so catalog.list / catalog.resolve immediately surface advertised slash commands.
	if kind == "available_commands_update" {
		if rawCmds, ok := upd["availableCommands"].([]any); ok {
			cmds := ParseAvailableCommands(rawCmds)
			p.slashCommands = cmds
			if s := p.byNative[nk]; s != nil && !s.hostClosed && !s.retired && (s.slot == nil || n.Generation <= 0 || s.slot.gen <= 0 || s.slot.gen == n.Generation) {
				s.slashCommands = cmds
			}
		}
		p.mu.Unlock()
		return
	}
	// P1-11 & R2-P1-1: Capture load-time history updates keyed by (laneKey, nativeID)!
	if hc, loading := p.loadingHistory[nk]; loading {
		hc.recordUpdate(upd)
		p.mu.Unlock()
		return
	}
	sess := p.byNative[nk]
	if sess == nil || sess.hostClosed || sess.retired || (sess.slot != nil && n.Generation > 0 && sess.slot.gen > 0 && sess.slot.gen != n.Generation) {
		p.mu.Unlock()
		return
	}
	at := sess.activeTurn
	sScope := proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
	var tScope proxysdk.TurnScope
	if at != nil {
		tScope = proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	}
	p.mu.Unlock()

	switch kind {
	case "agent_message_chunk":
		if at == nil {
			return
		}
		text := extractChunkText(upd)
		msgID, _ := upd["messageId"].(string)
		if msgID == "" {
			msgID = "default"
		}
		cid := fmt.Sprintf("content:%s:%s:text:%s", sess.id, at.turnID, msgID)
		p.mu.Lock()
		at.contentOpen[cid] = "text"
		at.contentText[cid] += text
		p.mu.Unlock()
		p.notifier.ContentDelta(tScope, proxysdk.ContentDeltaData{
			ContentID: cid,
			Kind:      "text",
			Delta:     text,
		})

	case "agent_thought_chunk":
		if at == nil {
			return
		}
		text := extractChunkText(upd)
		msgID, _ := upd["messageId"].(string)
		if msgID == "" {
			msgID = "default"
		}
		cid := fmt.Sprintf("content:%s:%s:reasoning:%s", sess.id, at.turnID, msgID)
		p.mu.Lock()
		at.contentOpen[cid] = "reasoning"
		at.contentText[cid] += text
		p.mu.Unlock()
		p.notifier.ContentDelta(tScope, proxysdk.ContentDeltaData{
			ContentID: cid,
			Kind:      "reasoning",
			Delta:     text,
		})

	case "tool_call", "tool_call_update":
		if at == nil {
			return
		}
		p.mu.Lock()
		if at.activities == nil {
			at.activities = make(map[string]*agyToolActivity)
		}
		if at.activityOpen == nil {
			at.activityOpen = make(map[string]string)
		}
		if at.toolDiffs == nil {
			at.toolDiffs = make(map[string][]toolDiffItem)
		}
		if at.toolTitles == nil {
			at.toolTitles = make(map[string]string)
		}
		if at.toolKinds == nil {
			at.toolKinds = make(map[string]string)
		}
		actData, callID, ok := projectToolActivity(at.activities, upd, kind == "tool_call", sess.cwd, p.processCWD())
		if !ok {
			p.mu.Unlock()
			return
		}
		at.toolTitles[callID] = actData.Title
		if entry := at.activities[callID]; entry != nil {
			at.toolKinds[callID] = entry.toolKind
		}
		status := actData.Status
		if status == "pending" || status == "running" {
			at.activityOpen[callID] = actData.Title
		} else {
			delete(at.activityOpen, callID)
		}
		if contents, ok := upd["content"].([]any); ok {
			for _, rawC := range contents {
				cm, _ := rawC.(map[string]any)
				if cm != nil && cm["type"] == "diff" {
					path, _ := cm["path"].(string)
					newText, _ := cm["newText"].(string)
					var oldPtr *string
					if oldVal, ok := cm["oldText"].(string); ok {
						oldPtr = &oldVal
					}
					if path != "" {
						at.toolDiffs[callID] = append(at.toolDiffs[callID], toolDiffItem{
							Path:    path,
							OldText: oldPtr,
							NewText: newText,
						})
					}
				}
			}
		}
		var pendingDiffs []toolDiffItem
		if status == "succeeded" {
			pendingDiffs = at.toolDiffs[callID]
			delete(at.toolDiffs, callID)
		} else if status == "failed" || status == "cancelled" {
			delete(at.toolDiffs, callID)
		}
		if status == "succeeded" || status == "failed" || status == "cancelled" {
			p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyActivityUpdated, actData)
		}
		p.mu.Unlock()

		p.notifier.ActivityUpdated(tScope, actData)

		if len(pendingDiffs) > 0 {
			var combined strings.Builder
			var files []proxysdk.DiffFileEntry
			anyTrunc := false
			for _, d := range pendingDiffs {
				oldStr := ""
				fileStatus := "added"
				if d.OldText != nil {
					oldStr = *d.OldText
					fileStatus = "modified"
				}
				u, trunc := RenderUnifiedDiff(d.Path, oldStr, d.NewText)
				if trunc {
					anyTrunc = true
				}
				combined.WriteString(u)
				files = append(files, proxysdk.DiffFileEntry{Path: d.Path, Status: fileStatus})
			}
			diffStr := combined.String()
			if len(diffStr) > proxysdk.MaxDiffUTF8Bytes {
				diffStr = proxysdk.TruncateUTF8Bytes(diffStr, proxysdk.MaxDiffUTF8Bytes)
				anyTrunc = true
			}
			diffData := proxysdk.DiffUpdatedData{
				DiffID:    "diff:" + callID,
				Diff:      diffStr,
				Truncated: anyTrunc,
				Files:     files,
			}
			p.mu.Lock()
			p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyDiffUpdated, diffData)
			p.mu.Unlock()
			p.notifier.DiffUpdated(tScope, diffData)
		}

	case "plan":
		if at == nil {
			return
		}
		entries, ok := upd["entries"].([]any)
		if !ok {
			return
		}
		steps := buildPlanSteps(entries)
		if len(entries) > 0 && len(steps) == 0 {
			return
		}
		planData := proxysdk.PlanUpdatedData{
			PlanID: fmt.Sprintf("plan:%s:%s", sess.id, at.turnID),
			Title:  "Plan",
			Steps:  steps,
		}
		p.mu.Lock()
		p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyPlanUpdated, planData)
		p.mu.Unlock()
		p.notifier.PlanUpdated(tScope, planData)

	case "plan_update":
		if at == nil {
			return
		}
		basePlanID := fmt.Sprintf("plan:%s:%s", sess.id, at.turnID)
		if planData, ok := buildPlanUpdateData(basePlanID, upd); ok {
			p.mu.Lock()
			p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyPlanUpdated, planData)
			p.mu.Unlock()
			p.notifier.PlanUpdated(tScope, planData)
		} else if diag, hasDiag := buildPlanUpdateDiagnostic(sess.id, at.turnID, upd); hasDiag {
			p.notifier.ActivityUpdated(tScope, diag)
		}

	case "plan_removed":
		if at == nil {
			return
		}
		if pid, ok := upd["id"].(string); ok && pid != "" {
			planData := proxysdk.PlanUpdatedData{
				PlanID: fmt.Sprintf("plan:%s:%s:%s", sess.id, at.turnID, pid),
				Title:  "",
				Steps:  []proxysdk.PlanStep{},
			}
			p.mu.Lock()
			p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyPlanUpdated, planData)
			p.mu.Unlock()
			p.notifier.PlanUpdated(tScope, planData)
		}

	case "usage_update":
		// Keep the latest turn snapshot only as a fallback for an ACP result
		// without usage. The context "used" gauge is never consumption.
		if at != nil {
			if usage := proxysdk.PromptUsage(n.Update); usage != nil {
				p.mu.Lock()
				at.usage = usage
				p.mu.Unlock()
			}
		}
		usedFloat, hasUsed := upd["used"].(float64)
		if !hasUsed {
			return
		}
		ctxUsage := &proxysdk.ContextUsage{Used: int64(usedFloat)}
		if sizeFloat, ok := upd["size"].(float64); ok && sizeFloat > 0 {
			ctxUsage.Window = proxysdk.Int64Ptr(int64(sizeFloat))
		}
		uData := proxysdk.UsageUpdatedData{HasContext: true, Context: ctxUsage}
		if at != nil {
			p.notifier.TurnUsageUpdated(tScope, uData)
		} else {
			p.notifier.SessionUsageUpdated(sScope, uData)
		}

	case "config_option_update":
		var cfgUpd struct {
			ConfigOptions []ACPConfigOption `json:"configOptions"`
		}
		if err := json.Unmarshal(n.Update, &cfgUpd); err == nil && len(cfgUpd.ConfigOptions) > 0 {
			p.mu.Lock()
			mergedOpts := mergeConfigOptionsPreservingModel(sess.nativeOptions, cfgUpd.ConfigOptions)
			sess.nativeOptions = mergedOpts
			p.rememberLiveModeLocked(mergedOpts)
			sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			updData := p.buildSessionUpdatedDataLocked(sess)
			p.mu.Unlock()
			p.notifier.SessionUpdated(sScope, updData)
		}
	}
}

func (p *Proxy) closeTurnResources(
	scope proxysdk.TurnScope,
	openContent, contentText, openActs map[string]string,
	activities map[string]*agyToolActivity,
	openPerms map[string]*agyPendingPerm,
	actStatus string,
) {
	for cid, kind := range openContent {
		p.notifier.ContentCompleted(scope, proxysdk.ContentCompletedData{
			ContentID: cid,
			Kind:      kind,
			Content:   contentText[cid],
		})
	}
	summary := "Native turn ended before this tool reported a terminal result."
	if actStatus == "cancelled" {
		summary = "Native turn cancelled before this tool reported a terminal result."
	}
	actIDs := make([]string, 0, len(openActs))
	for aid := range openActs {
		actIDs = append(actIDs, aid)
	}
	sort.Strings(actIDs)
	for _, aid := range actIDs {
		title := openActs[aid]
		actKind := "tool"
		pres := proxysdk.ActivityPresentation{Type: "generic"}
		var details any
		if prev := activities[aid]; prev != nil {
			if prev.activityKind != "" {
				actKind = prev.activityKind
			}
			if prev.title != "" {
				title = prev.title
			}
			if prev.presentation.Type != "" {
				pres = prev.presentation
				if actKind == "agent" {
					if dm, ok := pres.Data.(map[string]any); ok {
						cloned := make(map[string]any, len(dm))
						for k, v := range dm {
							cloned[k] = v
						}
						cloned["state"] = mapAgentState(actStatus)
						pres.Data = proxysdk.BoundPresentationData("agent", cloned, proxysdk.MaxActivityJSONBytes)
					}
				}
			}
			if len(prev.details) > 0 {
				details = proxysdk.BoundJSONField(prev.details, proxysdk.MaxActivityJSONBytes)
			}
		}
		p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
			ActivityID:   aid,
			Kind:         actKind,
			Title:        title,
			Status:       actStatus,
			Summary:      summary,
			Presentation: pres,
			Details:      details,
		})
	}
	for iid, perm := range openPerms {
		if !perm.resolved {
			perm.resolved = true
			p.notifier.InteractionResolved(scope, proxysdk.InteractionResolvedData{
				InteractionID: iid,
				Outcome:       "turn_ended",
			})
		}
	}
}

func (p *Proxy) finishTurnCompleted(sess *agySession, at *agyActiveTurn, stopReason string, usage *proxysdk.ConversationUsage) {
	p.mu.Lock()
	if usage == nil {
		usage = at.usage
	}
	if at.finished || at.terminating {
		p.mu.Unlock()
		return
	}
	at.terminating = true
	if at.terminatingCh != nil {
		close(at.terminatingCh)
	}
	for at.inflightRespond > 0 {
		p.permCond.Wait()
	}
	at.finished = true
	close(at.done)
	retired := sess.retired
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	openContent := at.contentOpen
	contentText := at.contentText
	openActs := at.activityOpen
	activities := at.activities
	openPerms := at.perms
	var (
		emitSessionUpd bool
		sScope         proxysdk.SessionScope
		updData        proxysdk.SessionUpdatedData
	)
	if sess.activeTurn == at {
		sess.activeTurn = nil
		sess.state = "idle"
		sess.lastError = nil
		sess.lastActiveAt = time.Now()
		sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		sess.finishedTurns = append(sess.finishedTurns, proxysdk.ForkBoundary{
			TurnID:       at.turnID,
			SourceTurnID: at.sourceTurnID,
		})
		for cid, kind := range openContent {
			p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyContentCompleted, proxysdk.ContentCompletedData{
				ContentID: cid,
				Kind:      kind,
				Content:   contentText[cid],
			})
		}
		p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyTurnCompleted, proxysdk.TurnCompletedData{StopReason: stopReason})
		sScope = proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
		updData = p.buildSessionUpdatedDataLocked(sess)
		emitSessionUpd = true
	}
	p.mu.Unlock()

	if retired {
		return
	}
	actStatus := "failed"
	if stopReason == "cancelled" {
		actStatus = "cancelled"
	}
	p.closeTurnResources(scope, openContent, contentText, openActs, activities, openPerms, actStatus)
	if usage != nil {
		p.notifier.TurnUsageUpdated(scope, proxysdk.UsageUpdatedData{Conversation: usage})
	}
	p.notifier.TurnCompleted(scope, stopReason)
	if emitSessionUpd {
		p.notifier.SessionUpdated(sScope, updData)
	}
}

func (p *Proxy) finishTurnFailed(sess *agySession, at *agyActiveTurn, errData proxysdk.RuntimeErrorData) {
	p.mu.Lock()
	if at.finished || at.terminating {
		p.mu.Unlock()
		return
	}
	at.terminating = true
	if at.terminatingCh != nil {
		close(at.terminatingCh)
	}
	for at.inflightRespond > 0 {
		p.permCond.Wait()
	}
	at.finished = true
	close(at.done)
	retired := sess.retired
	scope := proxysdk.TurnScope{SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID}
	openContent := at.contentOpen
	contentText := at.contentText
	openActs := at.activityOpen
	activities := at.activities
	openPerms := at.perms
	var (
		emitSessionUpd bool
		sScope         proxysdk.SessionScope
		updData        proxysdk.SessionUpdatedData
	)
	if sess.activeTurn == at {
		sess.activeTurn = nil
		// AGY-P1-8: turn.failed sets session state to "error" and records lastError (matching TS service.ts:922-923).
		sess.state = "error"
		if errData.Message != "" {
			msg := proxysdk.RedactSensitiveText(errData.Message)
			sess.lastError = &msg
		}
		sess.updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		p.appendReplayLocked(sess, at.sourceTurnID, proxysdk.NotifyTurnFailed, proxysdk.TurnFailedData{Error: errData})
		sScope = proxysdk.SessionScope{SessionID: sess.id, StreamID: sess.streamID}
		updData = p.buildSessionUpdatedDataLocked(sess)
		emitSessionUpd = true
	}
	p.mu.Unlock()

	if retired {
		return
	}
	// P1-13 & R2-P1-11: Close ALL open content streams, activities, and interactions BEFORE turn.failed!
	p.closeTurnResources(scope, openContent, contentText, openActs, activities, openPerms, "failed")
	p.notifier.TurnFailed(scope, errData)
	if emitSessionUpd {
		p.notifier.SessionUpdated(sScope, updData)
	}
}

// validateQuotaReadParams enforces exact TS official-quota.ts:26-31 strict schema:
// strictObject({ model: text|null, provider: text|null, identityNonce: /^[a-f0-9]{64}$/ })
// where text is max 256 chars with no control chars 0x00..0x1f / 0x7f (R2-P2-2).
func validateQuotaReadParams(raw json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid account.quota.read params."}
	}
	for k := range obj {
		if k != "model" && k != "provider" && k != "identityNonce" {
			return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Unexpected account.quota.read field %q.", k)}
		}
	}
	validateNullableText := func(field string) error {
		val, present := obj[field]
		if !present {
			return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("account.quota.read missing required field %q.", field)}
		}
		if val == nil {
			return nil
		}
		s, ok := val.(string)
		if !ok {
			return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("account.quota.read %s must be a string or null.", field)}
		}
		if len(utf16.Encode([]rune(s))) > 256 {
			return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("account.quota.read %s exceeds 256 characters.", field)}
		}
		for _, r := range s {
			if r < 0x20 || r == 0x7f {
				return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("account.quota.read %s contains control characters.", field)}
			}
		}
		return nil
	}
	if err := validateNullableText("model"); err != nil {
		return err
	}
	if err := validateNullableText("provider"); err != nil {
		return err
	}
	nonceVal, present := obj["identityNonce"]
	if !present {
		return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "account.quota.read missing required field \"identityNonce\"."}
	}
	nonce, ok := nonceVal.(string)
	if !ok || len(nonce) != 64 {
		return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "account.quota.read requires a 64-char lowercase hex identityNonce."}
	}
	for i := 0; i < len(nonce); i++ {
		c := nonce[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "account.quota.read identityNonce must be lowercase hexadecimal."}
		}
	}
	return nil
}

// onGenerationStopped purges any native slots, pendingOptions waiters, and earlyOptions
// belonging to a retired/stopped ACP generation so unclosed_leaked / collision_held slots
// from a dead child process never permanently hold capacity, while ALWAYS preserving
// logical ownership of open hibernated sessions (R4-P1-4, R4-P2-1, R5-P1-3, R5-P1-5).
func (p *Proxy) onGenerationStopped(laneKey string, gen int64) {
	p.mu.Lock()
	for id, slot := range p.slots {
		if slot.laneKey == laneKey && slot.gen == gen {
			p.finishReclaimLocked(slot)
			if slot.nativeID != "" && slot.state != "collision_held" {
				nk := nativeLaneKey{laneKey: laneKey, nativeID: slot.nativeID}
				if cur, ok := p.byNative[nk]; ok && cur.slot == slot {
					cur.slot = nil
					delete(p.byNative, nk)
				}
				if owner, ok := p.nativeOwners[nk]; ok && (owner == slot.ownerSessionID || slot.ownerSessionID == "") {
					delete(p.nativeOwners, nk)
				}
				// R5-P1-3 & R6-P1-4: NEVER erase an open hibernated session's logical ownership
				// and never corrupt a session already live on a newer generation's slot!
				delete(p.slots, id)
				p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, slot.ownerSessionID, slot.attemptToken)
				continue
			}
			delete(p.slots, id)
		}
	}
	// R5-P1-5: Cancel all hydration waiters waiting on this retired generation!
	for gk, w := range p.pendingOptions {
		if gk.laneKey == laneKey && gk.gen == gen {
			if !w.closed {
				w.closed = true
				close(w.cancel)
			}
			delete(p.pendingOptions, gk)
		}
	}
	for nk, e := range p.earlyOptions {
		if nk.laneKey == laneKey && e.gen == gen {
			delete(p.earlyOptions, nk)
		}
	}
	p.mu.Unlock()
}

// onLaneRuntimeStopped fails ONLY active turns running on the exact retired
// runtime generation so delayed old-generation exits NEVER fail newer-generation
// turns (R5-P1-6).
func (p *Proxy) onLaneRuntimeStopped(laneKey string, gen int64, err error) {
	p.mu.Lock()
	var affected []*agySession
	for _, s := range p.sessions {
		if !s.hostClosed && s.laneKey == laneKey && s.activeTurn != nil && s.activeTurn.gen == gen {
			affected = append(affected, s)
		}
	}
	p.mu.Unlock()
	for _, s := range affected {
		p.mu.Lock()
		at := s.activeTurn
		if at != nil && at.gen != gen {
			at = nil
		}
		p.mu.Unlock()
		if at != nil {
			p.finishTurnFailed(s, at, acpErrToRuntimeError(err))
		}
	}
}

func (p *Proxy) mapInputBlocks(items []proxysdk.InputItem) ([]map[string]any, error) {
	blocks := make([]map[string]any, 0, len(items))
	for _, it := range items {
		switch it.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": it.Text})
		case "localFile":
			info, err := os.Stat(it.Path)
			if err != nil || info.IsDir() {
				return nil, proxysdk.ErrConfigValueInvalid("localFile path does not point to a readable regular file.")
			}
			u := &url.URL{Scheme: "file", Path: it.Path}
			name := it.Name
			if name == "" {
				name = filepath.Base(it.Path)
			}
			block := map[string]any{
				"type": "resource_link",
				"uri":  u.String(),
				"name": name,
				"size": info.Size(),
			}
			if it.Mime != "" {
				block["mimeType"] = it.Mime
			}
			blocks = append(blocks, block)
		case "localImage":
			if !p.supportsImage() {
				return nil, proxysdk.ErrCapabilityNotSupported("This Antigravity runtime does not advertise image input.")
			}
			info, err := os.Stat(it.Path)
			if err != nil || info.IsDir() || info.Size() > maxImageBytes {
				return nil, proxysdk.ErrConfigValueInvalid("localImage is unreadable or exceeds 20 MiB.")
			}
			rawBytes, err := os.ReadFile(it.Path)
			if err != nil {
				return nil, proxysdk.ErrConfigValueInvalid("Failed to read localImage.")
			}
			mime := it.Mime
			if mime == "" {
				switch strings.ToLower(filepath.Ext(it.Path)) {
				case ".png":
					mime = "image/png"
				case ".jpg", ".jpeg":
					mime = "image/jpeg"
				case ".gif":
					mime = "image/gif"
				case ".webp":
					mime = "image/webp"
				default:
					mime = "application/octet-stream"
				}
			}
			blocks = append(blocks, map[string]any{
				"type":     "image",
				"data":     base64.StdEncoding.EncodeToString(rawBytes),
				"mimeType": mime,
			})
		default:
			return nil, proxysdk.ErrCapabilityNotSupported(fmt.Sprintf("Unsupported input type %q.", it.Type))
		}
	}
	return blocks, nil
}

func (p *Proxy) availableActionsLocked(s *agySession) map[string]proxysdk.AvailableAction {
	if s == nil || s.isSidechat || !p.supportsForkLocked() {
		return nil
	}
	busy := s.activeTurn != nil || s.state != "idle"
	hasBoundary := len(s.finishedTurns) > 0
	tools := s.gianTools

	forkEnabled := !busy && hasBoundary && !tools
	forkAction := proxysdk.AvailableAction{Enabled: forkEnabled}
	if !forkEnabled {
		switch {
		case tools:
			forkAction.Reason = forkSharesToolsReason
		case busy:
			forkAction.Reason = "Wait for the active turn to finish."
		default:
			forkAction.Reason = "Fork needs a finished turn."
		}
	}

	sidechatEnabled := !busy && (hasBoundary || len(s.replayLog) == 0)
	sidechatAction := proxysdk.AvailableAction{Enabled: sidechatEnabled}
	if !sidechatEnabled {
		if busy {
			sidechatAction.Reason = "Wait for the active turn to finish."
		} else {
			sidechatAction.Reason = "No finished turn to anchor the Side Chat."
		}
	}

	return map[string]proxysdk.AvailableAction{
		"session.fork":    forkAction,
		"sidechat.create": sidechatAction,
	}
}

func (p *Proxy) turnConfigProjectionLocked(s *agySession) ([]proxysdk.ConfigOption, string) {
	if s == nil || len(s.nativeOptions) == 0 {
		return nil, ""
	}
	supportsImg := p.negotiated != nil && p.negotiated.AgentCapabilities != nil &&
		p.negotiated.AgentCapabilities.PromptCapabilities != nil &&
		p.negotiated.AgentCapabilities.PromptCapabilities.Image
	supportsFk := p.supportsForkLocked()
	// P1-5: Hash with identical permissionOptions flag as handleCatalogResolve!
	cat := ProjectCatalog(s.nativeOptions, s.sessionConfig, p.permissionOptionsEnabled(), supportsImg, supportsFk)
	var turnOpts []proxysdk.ConfigOption
	for _, o := range cat.ConfigOptions {
		if o.Binding == "turn" {
			turnOpts = append(turnOpts, o)
		}
	}
	if len(turnOpts) == 0 {
		return nil, ""
	}
	return turnOpts, cat.CatalogRevision
}

func (p *Proxy) buildSessionUpdatedDataLocked(s *agySession) proxysdk.SessionUpdatedData {
	turnOpts, turnRev := p.turnConfigProjectionLocked(s)
	return proxysdk.SessionUpdatedData{
		NativeSession:      &proxysdk.NativeSessionID{ID: s.nativeSessionID},
		State:              s.state,
		LastError:          s.lastError,
		AvailableActions:   p.availableActionsLocked(s),
		TurnConfigOptions:  turnOpts,
		TurnConfigRevision: turnRev,
		UpdatedAt:          s.updatedAt,
	}
}

func (p *Proxy) snapshotLocked(s *agySession) proxysdk.Session {
	cfg := s.sessionConfig
	if cfg == nil {
		cfg = proxysdk.ConfigMap{}
	}
	snap := proxysdk.Session{
		ToolProfile:      s.toolProfile,
		ID:               s.id,
		NativeSession:    &proxysdk.NativeSessionID{ID: s.nativeSessionID},
		StreamID:         s.streamID,
		State:            s.state,
		SessionConfig:    cfg,
		LastError:        s.lastError,
		AvailableActions: p.availableActionsLocked(s),
		CreatedAt:        s.createdAt,
		UpdatedAt:        s.updatedAt,
	}
	if turnOpts, turnRev := p.turnConfigProjectionLocked(s); len(turnOpts) > 0 {
		snap.TurnConfigOptions = turnOpts
		snap.TurnConfigRevision = turnRev
	}
	return snap
}

func (p *Proxy) sidechatSnapshotLocked(s *agySession) proxysdk.SideChatSnapshot {
	cfg := s.sessionConfig
	if cfg == nil {
		cfg = proxysdk.ConfigMap{}
	}
	return proxysdk.SideChatSnapshot{
		ID:              s.id,
		ParentSessionID: s.parentSessionID,
		StreamID:        s.streamID,
		State:           s.state,
		ResumeRef:       proxysdk.ResumeRef{ID: s.resumeRef},
		Anchor:          s.anchor,
		SessionConfig:   cfg,
		LastError:       s.lastError,
		CreatedAt:       s.createdAt,
		UpdatedAt:       s.updatedAt,
	}
}

func (p *Proxy) processCWD() string {
	if p.agyCWD != "" {
		return p.agyCWD
	}
	wd, _ := os.Getwd()
	return wd
}

func extractChunkText(upd map[string]any) string {
	if c, ok := upd["content"].(map[string]any); ok {
		if t, ok := c["text"].(string); ok {
			return t
		}
	}
	if t, ok := upd["text"].(string); ok {
		return t
	}
	return ""
}

func extractUserChunkText(upd map[string]any) string {
	extractBlock := func(raw any) string {
		m, ok := raw.(map[string]any)
		if !ok {
			return ""
		}
		typ, _ := m["type"].(string)
		if typ == "text" {
			t, _ := m["text"].(string)
			return t
		}
		if typ == "resource_link" {
			if name, ok := m["name"].(string); ok && name != "" {
				return "[" + name + "]"
			}
		}
		return ""
	}
	if arr, ok := upd["content"].([]any); ok {
		var sb strings.Builder
		for _, item := range arr {
			sb.WriteString(extractBlock(item))
		}
		return sb.String()
	}
	if s := extractBlock(upd["content"]); s != "" {
		return s
	}
	return extractChunkText(upd)
}

func mapACPToolStatus(raw string) string {
	switch raw {
	case "pending":
		return "pending"
	case "in_progress", "running":
		return "running"
	case "completed", "succeeded":
		return "succeeded"
	case "failed", "error":
		return "failed"
	case "cancelled":
		return "cancelled"
	default:
		return ""
	}
}

// toolPaths returns unique absolute file paths named by ACP tool locations or
// content entries, sorted longest-first so replacements match cleanly (TS paths.ts).
func toolPaths(locations, content any) []string {
	var paths []string
	seen := make(map[string]bool)
	for _, list := range []any{locations, content} {
		arr, ok := list.([]any)
		if !ok {
			continue
		}
		for _, raw := range arr {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			p, _ := m["path"].(string)
			if p != "" && filepath.IsAbs(p) && !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
	return paths
}

// workspaceTitle rewrites `../../../../...` relative-to-processCWD paths inside
// agy tool titles into workspace-relative paths (inside cwd) or clean absolute
// paths (outside cwd), avoiding path traversal leaks (AGY-P1-8 / TS paths.ts).
func workspaceTitle(title string, paths []string, cwd, processCWD string) string {
	if title == "" || len(paths) == 0 || processCWD == "" {
		return title
	}
	procDirs := []string{processCWD}
	if evalProc, err := filepath.EvalSymlinks(processCWD); err == nil && evalProc != "" && evalProc != processCWD {
		procDirs = append(procDirs, evalProc)
	}
	cleanCWD := ""
	evalCWD := ""
	if cwd != "" {
		cleanCWD = filepath.Clean(cwd)
		if e, err := filepath.EvalSymlinks(cleanCWD); err == nil && e != "" {
			evalCWD = e
		}
	}

	next := title
	for _, absPath := range paths {
		if !filepath.IsAbs(absPath) {
			continue
		}
		candidates := []string{absPath}
		if evalPath, err := filepath.EvalSymlinks(absPath); err == nil && evalPath != "" && evalPath != absPath {
			candidates = append(candidates, evalPath)
		}
		shown := absPath
		if cleanCWD != "" {
			if rel, err := filepath.Rel(cleanCWD, absPath); err == nil && rel != "" && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
				shown = rel
			} else if evalCWD != "" {
				for _, cp := range candidates {
					if rel, err := filepath.Rel(evalCWD, cp); err == nil && rel != "" && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
						shown = rel
						break
					}
				}
			}
		}
		for _, pd := range procDirs {
			for _, cp := range candidates {
				fromProc, err := filepath.Rel(pd, cp)
				if err != nil || fromProc == "" || fromProc == cp {
					continue
				}
				if strings.Contains(next, fromProc) {
					next = strings.ReplaceAll(next, fromProc, shown)
				}
				slashProc := filepath.ToSlash(fromProc)
				if slashProc != fromProc && strings.Contains(next, slashProc) {
					next = strings.ReplaceAll(next, slashProc, filepath.ToSlash(shown))
				}
			}
		}
	}
	return next
}

func extractLocationPath(locations any) string {
	arr, ok := locations.([]any)
	if !ok {
		return ""
	}
	for _, raw := range arr {
		if m, ok := raw.(map[string]any); ok {
			if p, ok := m["path"].(string); ok && p != "" {
				return p
			}
		}
	}
	return ""
}

func extractArgMap(rawInput any) map[string]any {
	m, ok := rawInput.(map[string]any)
	if !ok {
		return nil
	}
	if args, ok := m["arguments"].(map[string]any); ok {
		return args
	}
	return m
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func summaryFromToolContent(content any) string {
	arr, ok := content.([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok || m["type"] != "content" {
			continue
		}
		if txt := extractChunkText(m); txt != "" {
			sb.WriteString(txt)
		}
	}
	return sb.String()
}

func buildACPActivityPresentation(toolKind, title string, locations, rawInput any) proxysdk.ActivityPresentation {
	args := extractArgMap(rawInput)
	path := extractLocationPath(locations)
	if path == "" {
		path = firstNonEmptyString(args, "TargetFile", "target_file", "FilePath", "file_path", "AbsolutePath", "absolute_path", "path")
	}
	switch toolKind {
	case "read":
		if path != "" {
			return proxysdk.ActivityPresentation{Type: "file", Data: map[string]any{"path": proxysdk.RedactSensitiveText(path), "operation": "read"}}
		}
	case "edit":
		if path != "" {
			return proxysdk.ActivityPresentation{Type: "file", Data: map[string]any{"path": proxysdk.RedactSensitiveText(path), "operation": "write"}}
		}
	case "delete":
		if path != "" {
			return proxysdk.ActivityPresentation{Type: "file", Data: map[string]any{"path": proxysdk.RedactSensitiveText(path), "operation": "delete"}}
		}
	case "move":
		if path != "" {
			return proxysdk.ActivityPresentation{Type: "file", Data: map[string]any{"path": proxysdk.RedactSensitiveText(path), "operation": "rename"}}
		}
	case "execute":
		if cmd := firstNonEmptyString(args, "CommandLine", "command_line", "command", "cmd"); cmd != "" {
			return proxysdk.ActivityPresentation{Type: "command", Data: map[string]any{"command": proxysdk.RedactSensitiveText(cmd)}}
		}
	case "search":
		if q := firstNonEmptyString(args, "Query", "query", "pattern", "SearchPattern", "search_pattern"); q != "" {
			return proxysdk.ActivityPresentation{Type: "search", Data: map[string]any{"query": proxysdk.RedactSensitiveText(q)}}
		}
	}
	name := toolKind
	if name == "" {
		name = title
	}
	return proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{"name": name}}
}

func normalizeAgentToolName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	lower = strings.TrimPrefix(lower, "default_api:")
	lower = strings.TrimPrefix(lower, "tools:")
	for _, prefix := range []string{"invoke_subagent", "invoke subagent", "swarm"} {
		if lower == prefix {
			if prefix == "swarm" {
				return "swarm"
			}
			return "invoke_subagent"
		}
		if strings.HasPrefix(lower, prefix) {
			next := lower[len(prefix)]
			if next == ' ' || next == ':' || next == '(' || next == '[' || next == '/' || next == '-' {
				if prefix == "swarm" {
					return "swarm"
				}
				return "invoke_subagent"
			}
		}
	}
	return ""
}

func detectAgentToolCall(upd map[string]any, rawTitle string, rawInput any, prev *agyToolActivity) (string, bool) {
	if prev != nil && prev.activityKind == "agent" {
		if prev.agentToolName != "" {
			return prev.agentToolName, true
		}
		return "invoke_subagent", true
	}
	if meta, ok := upd["_meta"].(map[string]any); ok {
		for _, k := range []string{agyToolNameMetaKey, "toolName", "name", "antigravity.google/toolName"} {
			if s, ok := meta[k].(string); ok {
				if name := normalizeAgentToolName(s); name != "" {
					return name, true
				}
			}
		}
	}
	for _, k := range []string{"toolName", "name"} {
		if s, ok := upd[k].(string); ok {
			if name := normalizeAgentToolName(s); name != "" {
				return name, true
			}
		}
	}
	if inMap, ok := rawInput.(map[string]any); ok {
		for _, k := range []string{"toolName", "tool", "name"} {
			if s, ok := inMap[k].(string); ok {
				if name := normalizeAgentToolName(s); name != "" {
					return name, true
				}
			}
		}
	}
	if name := normalizeAgentToolName(rawTitle); name != "" {
		return name, true
	}
	return "", false
}

func mapAgentState(status string) string {
	switch status {
	case "succeeded":
		return "completed"
	case "failed":
		return "failed"
	case "cancelled":
		return "cancelled"
	default:
		return "running"
	}
}

func buildAgentActivityPresentation(
	agentTool, callID, title, status string,
	redactedInput, redactedOutput any,
	summary string,
) proxysdk.ActivityPresentation {
	args := extractArgMap(redactedInput)
	outMap, _ := redactedOutput.(map[string]any)

	agentID := firstNonEmptyString(outMap, "conversationId", "conversation_id", "agentId", "agent_id", "id")
	if agentID == "" {
		agentID = firstNonEmptyString(args, "name", "Role", "role", "TypeName", "typeName")
	}
	if agentID == "" {
		agentID = callID
	}
	displayName := firstNonEmptyString(args, "Role", "role", "name", "TypeName", "typeName", "action", "title")
	if displayName == "" && title != "" {
		displayName = title
	}
	model := firstNonEmptyString(args, "Model", "model")

	data := map[string]any{
		"agentId": proxysdk.TruncateUTF8Bytes(proxysdk.RedactToolText(agentID), 256),
		"state":   mapAgentState(status),
		"tool":    agentTool,
	}
	if displayName != "" {
		data["displayName"] = proxysdk.TruncateUTF8Bytes(proxysdk.RedactToolText(displayName), 256)
	}
	if model != "" {
		data["model"] = proxysdk.TruncateUTF8Bytes(proxysdk.RedactToolText(model), 128)
	}
	if redactedInput != nil {
		data["input"] = proxysdk.BoundJSONField(redactedInput, proxysdk.MaxActivityJSONBytes/2)
	}
	if redactedOutput != nil {
		data["output"] = proxysdk.BoundJSONField(redactedOutput, proxysdk.MaxActivityJSONBytes/2)
	} else if summary != "" {
		data["output"] = proxysdk.TruncateUTF8Bytes(proxysdk.RedactToolText(summary), proxysdk.MaxActivityJSONBytes/2)
	}
	return proxysdk.ActivityPresentation{
		Type: "agent",
		Data: proxysdk.BoundPresentationData("agent", data, proxysdk.MaxActivityJSONBytes),
	}
}

// projectToolActivity projects an ACP tool_call or tool_call_update into a
// canonical Gian `activity.updated` payload (kind="tool" or kind="agent" for
// invoke_subagent/swarm calls, workspaceTitle, preserved summary/locations/details,
// sticky-fail status; AGY-P1-8 / TS events.ts).
func projectToolActivity(
	activities map[string]*agyToolActivity,
	upd map[string]any,
	initial bool,
	cwd, processCWD string,
) (proxysdk.ActivityUpdatedData, string, bool) {
	callID, _ := upd["toolCallId"].(string)
	if callID == "" {
		return proxysdk.ActivityUpdatedData{}, "", false
	}
	rawTitle, _ := upd["title"].(string)
	if initial && rawTitle == "" {
		return proxysdk.ActivityUpdatedData{}, "", false
	}
	prev := activities[callID]

	rawStatus, _ := upd["status"].(string)
	mapped := mapACPToolStatus(rawStatus)
	_, hasRawOutput := upd["rawOutput"]
	hasContentArr := false
	if arr, ok := upd["content"].([]any); ok && len(arr) > 0 {
		hasContentArr = true
	}
	hasTerminalResult := (hasRawOutput && upd["rawOutput"] != nil) || hasContentArr

	status := mapped
	if status == "" {
		if prev != nil && prev.status != "" {
			status = prev.status
		} else {
			status = "pending"
		}
	}
	// Sticky-fail: a failed tool stays failed when a bare `completed` close arrives at end_turn.
	if prev != nil && prev.status == "failed" && mapped == "succeeded" && !hasTerminalResult {
		status = "failed"
	}

	// Merge details preserving prior input, output, locations, content.
	details := make(map[string]any)
	if prev != nil {
		for k, v := range prev.details {
			details[k] = v
		}
	}
	_, hasRawInput := upd["rawInput"]
	if hasRawInput && upd["rawInput"] != nil {
		details["input"] = proxysdk.RedactToolValue(upd["rawInput"])
	}
	if hasRawOutput && upd["rawOutput"] != nil {
		details["output"] = proxysdk.RedactToolValue(upd["rawOutput"])
	}
	_, hasLocations := upd["locations"]
	if hasLocations && upd["locations"] != nil {
		details["locations"] = proxysdk.RedactSensitiveValue(upd["locations"])
	}
	contentVal, hasContentKey := upd["content"]
	if hasContentKey {
		if contentVal == nil {
			delete(details, "content")
		} else {
			details["content"] = proxysdk.RedactToolValue(contentVal)
		}
	}

	effLocations := upd["locations"]
	if !hasLocations || effLocations == nil {
		effLocations = details["locations"]
	}
	effInput := upd["rawInput"]
	if !hasRawInput || effInput == nil {
		effInput = details["input"]
	}

	var title string
	if rawTitle != "" {
		title = workspaceTitle(rawTitle, toolPaths(effLocations, contentVal), cwd, processCWD)
	} else if prev != nil && prev.title != "" {
		title = prev.title
	} else {
		title = callID
	}

	rawKind, _ := upd["kind"].(string)
	toolKind := rawKind
	if toolKind == "" && prev != nil {
		toolKind = prev.toolKind
	}

	summary := ""
	if hasContentKey {
		if contentVal == nil {
			summary = ""
		} else if _, isArr := contentVal.([]any); isArr {
			if rawSum := summaryFromToolContent(contentVal); rawSum != "" {
				summary = proxysdk.RedactToolText(rawSum)
			}
		} else if prev != nil {
			summary = prev.summary
		}
	} else if prev != nil {
		summary = prev.summary
	}

	agentTool, isAgent := detectAgentToolCall(upd, rawTitle, effInput, prev)
	activityKind := "tool"
	var pres proxysdk.ActivityPresentation
	if isAgent {
		activityKind = "agent"
		title = proxysdk.RedactToolText(title)
		pres = buildAgentActivityPresentation(agentTool, callID, title, status, details["input"], details["output"], summary)
	} else if rawKind != "" || hasLocations || hasRawInput || prev == nil || prev.presentation.Type == "" {
		pres = buildACPActivityPresentation(toolKind, title, effLocations, effInput)
	} else {
		pres = prev.presentation
	}

	var boundedDetails any
	if len(details) > 0 {
		boundedDetails = proxysdk.BoundJSONField(details, proxysdk.MaxActivityJSONBytes)
	}

	activities[callID] = &agyToolActivity{
		activityID:    callID,
		activityKind:  activityKind,
		agentToolName: agentTool,
		toolKind:      toolKind,
		title:         title,
		status:        status,
		summary:       summary,
		presentation:  pres,
		details:       details,
	}

	return proxysdk.ActivityUpdatedData{
		ActivityID:   callID,
		Kind:         activityKind,
		Title:        title,
		Status:       status,
		Summary:      summary,
		Presentation: pres,
		Details:      boundedDetails,
	}, callID, true
}

func buildPlanSteps(entries []any) []proxysdk.PlanStep {
	steps := make([]proxysdk.PlanStep, 0, len(entries))
	for i, rawE := range entries {
		em, _ := rawE.(map[string]any)
		if em == nil {
			continue
		}
		txt, _ := em["content"].(string)
		st, _ := em["status"].(string)
		if txt == "" || (st != "pending" && st != "in_progress" && st != "completed" && st != "failed") {
			continue
		}
		steps = append(steps, proxysdk.PlanStep{ID: fmt.Sprintf("step:%d", i), Text: txt, Status: st})
	}
	return steps
}

func buildPlanUpdateData(basePlanID string, upd map[string]any) (proxysdk.PlanUpdatedData, bool) {
	plan, ok := upd["plan"].(map[string]any)
	if !ok {
		return proxysdk.PlanUpdatedData{}, false
	}
	planID, _ := plan["id"].(string)
	planType, _ := plan["type"].(string)
	if planID == "" || planType == "" {
		return proxysdk.PlanUpdatedData{}, false
	}
	fullID := basePlanID + ":" + planID
	switch planType {
	case "items":
		entries, ok := plan["entries"].([]any)
		if !ok {
			return proxysdk.PlanUpdatedData{}, false
		}
		steps := buildPlanSteps(entries)
		if len(entries) > 0 && len(steps) == 0 {
			return proxysdk.PlanUpdatedData{}, false
		}
		return proxysdk.PlanUpdatedData{PlanID: fullID, Title: "Plan", Steps: steps}, true
	case "markdown":
		content, _ := plan["content"].(string)
		if content == "" {
			return proxysdk.PlanUpdatedData{}, false
		}
		return proxysdk.PlanUpdatedData{
			PlanID: fullID,
			Title:  "Plan",
			Steps:  []proxysdk.PlanStep{{ID: "step:markdown", Text: content, Status: "pending"}},
		}, true
	default:
		return proxysdk.PlanUpdatedData{}, false
	}
}

func buildPlanUpdateDiagnostic(sessionID, turnID string, upd map[string]any) (proxysdk.ActivityUpdatedData, bool) {
	plan, ok := upd["plan"].(map[string]any)
	if !ok {
		return proxysdk.ActivityUpdatedData{
			ActivityID: fmt.Sprintf("diagnostic:%s:%s:plan-update", sessionID, turnID),
			Kind:       "notice",
			Title:      "Unsupported update",
			Status:     "succeeded",
			Presentation: proxysdk.ActivityPresentation{
				Type: "notice",
				Tone: "warning",
				Data: map[string]any{"message": "Native plan update was not readable."},
			},
		}, true
	}
	planType, _ := plan["type"].(string)
	if planType == "markdown" {
		if content, _ := plan["content"].(string); content == "" {
			return proxysdk.ActivityUpdatedData{}, false
		}
	}
	if planType == "items" {
		if entries, ok := plan["entries"].([]any); ok && len(entries) > 0 && len(buildPlanSteps(entries)) == 0 {
			return proxysdk.ActivityUpdatedData{}, false
		}
	}
	key := "plan-update"
	msg := "Native plan update was not readable."
	if planType == "file" {
		key = "plan-file"
		msg = "Native plan file updates are not inlined."
	} else if planType != "" {
		safe := proxysdk.TruncateUTF8Bytes(proxysdk.RedactSensitiveText(planType), 40)
		msg = fmt.Sprintf("Unsupported native plan type '%s'.", safe)
	}
	return proxysdk.ActivityUpdatedData{
		ActivityID: fmt.Sprintf("diagnostic:%s:%s:%s", sessionID, turnID, key),
		Kind:       "notice",
		Title:      "Unsupported update",
		Status:     "succeeded",
		Presentation: proxysdk.ActivityPresentation{
			Type: "notice",
			Tone: "warning",
			Data: map[string]any{"message": msg},
		},
	}, true
}

func mapACPStopReason(stopReason string, cancelled bool) string {
	if cancelled || stopReason == "cancelled" {
		return "cancelled"
	}
	switch stopReason {
	case "end_turn", "completed", "":
		return "completed"
	case "max_tokens", "max_turn_requests":
		return "limit_reached"
	case "refusal":
		return "refused"
	default:
		return "other"
	}
}

func mapACPErr(err error) error {
	var domErr *proxysdk.DomainError
	if errors.As(err, &domErr) {
		return domErr
	}
	var acpErr *ACPError
	if errors.As(err, &acpErr) {
		if acpErr.Code == -32000 || authErrRe.MatchString(acpErr.Message) {
			return proxysdk.ErrRuntimeAuthRequired("Antigravity is not signed in. Run `agy` once in a terminal, or run `agy acp --login`, then retry.")
		}
		return proxysdk.ErrRuntimeError(acpErr.Message, false)
	}
	var toErr *ACPTimeoutError
	if errors.As(err, &toErr) {
		return proxysdk.ErrRuntimeUnavailable(toErr.Error(), true)
	}
	return proxysdk.ErrRuntimeError(err.Error(), false)
}

func acpErrToRuntimeError(err error) proxysdk.RuntimeErrorData {
	mapped := mapACPErr(err)
	var domErr *proxysdk.DomainError
	if errors.As(mapped, &domErr) {
		return proxysdk.RuntimeErrorData{
			DomainCode: domErr.Code,
			Message:    domErr.Message,
			Retryable:  domErr.Retryable,
			Details:    domErr.Details,
		}
	}
	return proxysdk.RuntimeErrorData{
		DomainCode: proxysdk.DomainRuntimeError,
		Message:    err.Error(),
		Retryable:  false,
		Details:    map[string]any{},
	}
}
