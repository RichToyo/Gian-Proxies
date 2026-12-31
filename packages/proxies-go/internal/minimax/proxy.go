package minimax

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	steerMethod      = "mcode/session/steer"
	btwMethod        = "mcode/session/btw"
	defaultReplayCap = 200
	maxReplayCap     = 1000
)

type recordedFork struct {
	fingerprint string
	result      sdk.SessionForkResult
}

// The Host gives each session its own process. Serialize control operations
// separately from the ACP reader: a synchronous RPC may itself emit updates.
type Proxy struct {
	path                string
	notify              *sdk.Notifier
	ops                 sync.Mutex
	initialized, closed bool
	conn                *connection
	mu                  sync.Mutex
	session             *session
	sessions            map[string]*session
	byNative            map[string]*session
	loading             map[string]*replayCollector
	forks               map[string]recordedFork
	commands            []sdk.SlashCommand
}
type session struct {
	conn                                             *connection
	id, stream, native, cwd, created, updated, state string
	catalog                                          sdk.CatalogResult
	commands                                         []sdk.SlashCommand
	initialPermission                                string
	turn                                             *turn
	lastTurnID                                       string
	replayStreamID                                   string
	replayLog                                        []sdk.ReplayEvent
}

func NewProxy(path string, emit sdk.NotificationSink) *Proxy {
	return &Proxy{
		path:     path,
		notify:   sdk.NewNotifier(emit, sdk.NewStreamSequencer()),
		sessions: map[string]*session{},
		byNative: map[string]*session{},
		loading:  map[string]*replayCollector{},
		forks:    map[string]recordedFork{},
	}
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *session) configRevision() string {
	// The SDK omits an empty option slice. The wire requires a matched pair.
	if len(s.catalog.ConfigOptions) == 0 {
		return ""
	}
	return s.catalog.CatalogRevision
}

func (s *session) result() sdk.SessionResult {
	return sdk.SessionResult{Session: sdk.Session{ID: s.id, StreamID: s.stream, State: s.state,
		NativeSession: &sdk.NativeSessionID{ID: s.native}, SessionConfig: sdk.ConfigMap{},
		CreatedAt: s.created, UpdatedAt: s.updated, TurnConfigOptions: s.catalog.ConfigOptions, TurnConfigRevision: s.configRevision()}}
}

func (p *Proxy) Dispatch(ctx context.Context, req sdk.WireRequest, respond sdk.RespondFunc) error {
	p.ops.Lock()
	defer p.ops.Unlock()
	value, err := p.handle(ctx, req)
	respond(value, err)
	return nil
}
func (p *Proxy) Close() error {
	p.ops.Lock()
	defer p.ops.Unlock()
	p.closed = true
	p.detach()
	return nil
}

func (p *Proxy) detach() {
	p.mu.Lock()
	for _, s := range p.sessions {
		if s.turn != nil {
			p.finishLocked(s, acp.CallOutcome{Err: context.Canceled})
		}
	}
	p.session = nil
	p.sessions = map[string]*session{}
	p.byNative = map[string]*session{}
	p.loading = map[string]*replayCollector{}
	p.mu.Unlock()
	if p.conn != nil {
		p.conn.client.Stop()
		p.conn = nil
	}
}

func (p *Proxy) connect(ctx context.Context) (*connection, error) {
	if p.conn != nil && p.conn.client.Running() {
		return p.conn, nil
	}
	p.mu.Lock()
	attached := len(p.sessions) > 0
	p.mu.Unlock()
	if attached {
		return nil, sdk.ErrSessionStale("")
	}
	c, err := launch(ctx, p.path, "", os.Getenv, p)
	if err != nil {
		return nil, err
	}
	if err = c.authenticate(ctx, os.Getenv("MCODE_REGION")); err != nil {
		c.client.Stop()
		return nil, err
	}
	p.conn = c
	return c, nil
}

func (p *Proxy) initialize(ctx context.Context, in sdk.InitializeParams) (any, error) {
	if p.initialized {
		return nil, sdk.ErrAlreadyInitialized("")
	}
	ver, ok := sdk.NegotiateVersion(in.Protocol.Versions, []string{sdk.ProtocolV23, sdk.ProtocolV22})
	if !ok || in.Protocol.Name != sdk.ProtocolName {
		return nil, sdk.ErrIncompatibleProtocol("")
	}
	c, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	a := c.info.AgentCapabilities
	caps := map[string]int{sdk.CapInteraction: 1, sdk.CapEventReasoning: 1, sdk.CapEventPlan: 1, sdk.CapEventDiff: 1, sdk.CapEventUsage: 1, sdk.CapCatalogModeSemantics: 1,
		sdk.CapRuntimeDiscover: 1, sdk.CapRuntimeProbe: 1, sdk.CapCatalogResolve: 1}
	if a.SessionCapabilities != nil && a.SessionCapabilities.List != nil {
		caps[sdk.CapSessionNativeList] = 1
	}
	if a.LoadSession {
		caps[sdk.CapSessionReplay] = 1
	}
	if a.SessionCapabilities != nil && a.SessionCapabilities.Fork != nil {
		caps[sdk.CapSessionFork] = 1
	}
	if a.PromptCapabilities != nil && a.PromptCapabilities.Image {
		caps[sdk.CapInputLocalImage] = 1
	}
	if a.MCPCapabilities != nil && a.MCPCapabilities.HTTP {
		caps[sdk.CapIntegrationMCPStreamable] = 1
	}
	if c.extension(steerMethod) {
		caps[sdk.CapTurnSteer] = 1
	}
	p.initialized = true
	return sdk.InitializeResult{Protocol: sdk.ProtocolNegotiated{Name: sdk.ProtocolName, Version: ver},
		Plugin:  sdk.PluginIdentity{ID: PluginID, Name: PluginName, Version: PluginVersion},
		Process: sdk.ProcessDescriptor{Scope: sdk.ProcessScopeSession}, Capabilities: caps}, nil
}

func (p *Proxy) handle(ctx context.Context, req sdk.WireRequest) (any, error) {
	if p.closed {
		return nil, sdk.ErrSessionClosed("")
	}
	if !p.initialized && req.Method != sdk.MethodInitialize {
		return nil, sdk.ErrNotInitialized("")
	}
	decode := func(v any) bool { return json.Unmarshal(req.Params, v) == nil }
	switch req.Method {
	case sdk.MethodInitialize:
		var in sdk.InitializeParams
		if decode(&in) {
			return p.initialize(ctx, in)
		}
	case sdk.MethodRuntimeDiscover:
		return Discover(ctx, os.Getenv)
	case sdk.MethodRuntimeProbe:
		var in sdk.RuntimeProbeParams
		if decode(&in) {
			return Probe(ctx, in.Path, os.Getenv)
		}
	case sdk.MethodCatalogList:
		return p.catalog(ctx)
	case sdk.MethodCatalogResolve:
		var in sdk.CatalogResolveParams
		if decode(&in) {
			return p.resolve(ctx, in)
		}
	case sdk.MethodSessionNativeList:
		var in sdk.SessionNativeListParams
		if decode(&in) {
			return p.list(ctx, in)
		}
	case sdk.MethodSessionCreate:
		var in sdk.SessionCreateParams
		if decode(&in) {
			return p.create(ctx, in)
		}
	case sdk.MethodSessionReplay:
		var in sdk.SessionReplayParams
		if decode(&in) {
			return p.replay(in)
		}
	case sdk.MethodSessionFork:
		var in sdk.SessionForkParams
		if decode(&in) {
			return p.fork(ctx, in)
		}
	case sdk.MethodSessionGet:
		var in sdk.SessionGetParams
		if !decode(&in) {
			break
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		s := p.sessions[in.SessionID]
		if s == nil {
			return nil, sdk.ErrSessionNotFound("")
		}
		return s.result(), nil
	case sdk.MethodSessionClose:
		var in sdk.SessionCloseParams
		if !decode(&in) {
			break
		}
		s, err := p.lookup(in.SessionID, in.StreamID)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		busy := s.turn != nil
		p.mu.Unlock()
		if !busy && s.conn.client.Running() {
			closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, _ = s.conn.call(closeCtx, "session/close", object{"sessionId": s.native})
		}
		p.mu.Lock()
		if s.turn != nil {
			p.finishLocked(s, acp.CallOutcome{Err: context.Canceled})
		}
		delete(p.sessions, s.id)
		delete(p.byNative, s.native)
		if p.session == s {
			p.session = nil
			for _, other := range p.sessions {
				p.session = other
				break
			}
		}
		empty := len(p.sessions) == 0
		p.mu.Unlock()
		if empty {
			p.detach()
		}
		return sdk.OKResult{OK: true}, nil
	case sdk.MethodTurnStart:
		var in sdk.TurnStartParams
		if decode(&in) {
			return p.start(ctx, in)
		}
	case sdk.MethodTurnInterrupt:
		var in sdk.TurnInterruptParams
		if decode(&in) {
			return p.interrupt(in)
		}
	case sdk.MethodTurnSteer:
		var in sdk.TurnSteerParams
		if decode(&in) {
			return p.steer(ctx, in)
		}
	case sdk.MethodInteractionRespond:
		var in sdk.InteractionRespondParams
		if decode(&in) {
			return p.respond(in)
		}
	case sdk.MethodShutdown:
		p.closed = true
		p.detach()
		return sdk.OKResult{OK: true}, nil
	default:
		return nil, &sdk.WireRequestError{Code: sdk.CodeMethodNotFound, Message: "Unknown method."}
	}
	return nil, invalid("Invalid request parameters.")
}

func (p *Proxy) lookup(id, stream string) (*session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[id]
	if s == nil {
		return nil, sdk.ErrSessionNotFound("")
	}
	if stream != s.stream {
		return nil, sdk.ErrSessionStale("")
	}
	return s, nil
}

func (p *Proxy) create(ctx context.Context, in sdk.SessionCreateParams) (any, error) {
	if in.SessionID == "" || !filepath.IsAbs(in.Workspace.CWD) {
		return nil, invalid("An absolute workspace and session ID are required.")
	}
	servers, err := mcpServers(in.HostServices)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	busy := len(p.sessions) > 0
	p.mu.Unlock()
	if busy {
		return nil, sdk.ErrSessionBusy("Close the current session first.", false)
	}
	c, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	caps := c.info.AgentCapabilities
	if len(servers) > 0 && (caps.MCPCapabilities == nil || !caps.MCPCapabilities.HTTP) {
		return nil, sdk.ErrCapabilityNotSupported("Runtime does not support HTTP MCP.")
	}
	params := object{"cwd": in.Workspace.CWD, "mcpServers": servers}
	method := "session/new"
	native := ""
	if ref := in.NativeSession; ref != nil {
		if strings.TrimSpace(ref.ID) == "" {
			return nil, invalid("Missing native session ID.")
		}
		native = ref.ID
		params["sessionId"] = native
		method = "session/resume"
		if ref.History == "replay" || caps.SessionCapabilities == nil || caps.SessionCapabilities.Resume == nil {
			if !caps.LoadSession {
				return nil, sdk.ErrCapabilityNotSupported("MiniMax Code cannot load this session.")
			}
			method = "session/load"
		}
	}

	replayStreamID := sdk.NewUUID()
	var collector *replayCollector
	startCollector := func() {
		if native == "" || collector != nil {
			return
		}
		collector = newReplayCollector(c, in.SessionID, replayStreamID)
		p.mu.Lock()
		p.loading[native] = collector
		p.mu.Unlock()
	}
	defer func() {
		if collector != nil {
			p.mu.Lock()
			if p.loading[native] == collector {
				delete(p.loading, native)
			}
			p.mu.Unlock()
		}
	}()

	if method == "session/load" {
		startCollector()
	}
	raw, err := c.call(ctx, method, params)
	if method == "session/resume" && isRPC(err, -32601) && caps.LoadSession {
		startCollector()
		raw, err = c.call(ctx, "session/load", params)
	}
	// MCode reserves IDs until the first prompt. Only the Host knows whether
	// a missing ID has persisted history and can safely retry session/new.
	if err != nil {
		return nil, runtimeError(err)
	}
	var result struct{ SessionID string }
	if json.Unmarshal(raw, &result) != nil || (native != "" && result.SessionID != "" && result.SessionID != native) {
		return nil, sdk.ErrRuntimeError("Invalid ACP session identity.", false)
	}
	if native == "" {
		native = result.SessionID
	}
	if native == "" {
		return nil, sdk.ErrRuntimeError("Missing ACP session identity.", false)
	}

	var loadedEvents []sdk.ReplayEvent
	if collector != nil {
		p.mu.Lock()
		if p.loading[native] == collector {
			delete(p.loading, native)
		}
		loadedEvents = collector.finish()
		p.mu.Unlock()
		collector = nil
	}

	p.mu.Lock()
	cmds := slices.Clone(p.commands)
	p.mu.Unlock()

	stamp := now()
	s := &session{
		conn:           c,
		id:             in.SessionID,
		stream:         sdk.NewUUID(),
		native:         native,
		cwd:            in.Workspace.CWD,
		created:        stamp,
		updated:        stamp,
		state:          "idle",
		commands:       cmds,
		catalog:        project(raw, c, cmds),
		replayStreamID: replayStreamID,
		replayLog:      loadedEvents,
	}
	if len(loadedEvents) > 0 {
		s.lastTurnID = loadedEvents[len(loadedEvents)-1].SourceTurnID
	}
	if err := p.apply(ctx, s, in.Config); err != nil {
		p.detach()
		return nil, err
	}
	s.initialPermission, _ = current(s.catalog, "permissionMode").(string)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !c.client.Running() {
		return nil, sdk.ErrSessionStale("")
	}
	// Merge any available_commands_update that arrived while applying initial config.
	if len(p.commands) > 0 && len(s.commands) == 0 {
		s.commands = slices.Clone(p.commands)
		s.catalog = revision(project(raw, c, s.commands))
	}
	p.session = s
	p.sessions[s.id] = s
	p.byNative[s.native] = s
	return s.result(), nil
}

func encodeReplayCursor(offset int) string {
	raw, _ := json.Marshal(object{"offset": offset})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeReplayCursor(cursor string) (int, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return -1, false
	}
	var parsed struct {
		Offset *int `json:"offset"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Offset == nil || *parsed.Offset < 0 {
		return -1, false
	}
	return *parsed.Offset, true
}

func (p *Proxy) replay(in sdk.SessionReplayParams) (any, error) {
	s, err := p.lookup(in.SessionID, in.StreamID)
	if err != nil {
		return nil, err
	}
	if !s.conn.supportsLoadSession() {
		return nil, sdk.ErrCapabilityNotSupported("MiniMax Code does not advertise session replay.")
	}
	offset := 0
	if in.Cursor != nil && *in.Cursor != "" {
		o, ok := decodeReplayCursor(*in.Cursor)
		if !ok {
			return nil, invalid("Invalid replay cursor.")
		}
		offset = o
	}
	limit := in.Limit
	if limit < 0 {
		return nil, invalid("Invalid replay limit.")
	}
	if limit == 0 {
		limit = defaultReplayCap
	}
	if limit > maxReplayCap {
		limit = maxReplayCap
	}

	p.mu.Lock()
	total := len(s.replayLog)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	events := make([]sdk.ReplayEvent, end-offset)
	copy(events, s.replayLog[offset:end])
	replayStream := s.replayStreamID
	p.mu.Unlock()

	var next *string
	if end < total {
		c := encodeReplayCursor(end)
		next = &c
	}
	return sdk.SessionReplayResult{
		ReplayStreamID: replayStream,
		Events:         events,
		NextCursor:     next,
	}, nil
}

func (p *Proxy) fork(ctx context.Context, in sdk.SessionForkParams) (any, error) {
	if in.SourceSessionID == "" || in.SourceStreamID == "" || in.SessionID == "" {
		return nil, invalid("Missing session.fork parameters.")
	}
	src, err := p.lookup(in.SourceSessionID, in.SourceStreamID)
	if err != nil {
		return nil, err
	}
	if !src.conn.supportsFork() {
		return nil, sdk.ErrCapabilityNotSupported("MiniMax Code runtime does not advertise session.fork.")
	}
	switch in.Anchor.Type {
	case "head":
	case "turn":
		return nil, sdk.ErrCapabilityNotSupported("MiniMax Code supports head-only session.fork.")
	default:
		return nil, invalid("Invalid fork anchor type.")
	}
	servers, err := mcpServers(in.HostServices)
	if err != nil {
		return nil, err
	}
	caps := src.conn.info.AgentCapabilities
	if len(servers) > 0 && (caps.MCPCapabilities == nil || !caps.MCPCapabilities.HTTP) {
		return nil, sdk.ErrCapabilityNotSupported("Runtime does not support HTTP MCP.")
	}

	fpBytes, _ := sdk.MarshalCompactJSON(in)
	fp := string(fpBytes)

	p.mu.Lock()
	if rec, ok := p.forks[in.SessionID]; ok {
		p.mu.Unlock()
		if rec.fingerprint == fp {
			return rec.result, nil
		}
		return nil, sdk.ErrConflict("Fork target sessionId was reused with different parameters.")
	}
	if p.sessions[in.SessionID] != nil {
		p.mu.Unlock()
		return nil, sdk.ErrConflict("Fork target sessionId is already attached.")
	}
	if src.turn != nil {
		p.mu.Unlock()
		return nil, sdk.ErrSessionBusy("Cannot fork while a turn is running.", true)
	}
	if src.lastTurnID == "" {
		p.mu.Unlock()
		return nil, sdk.ErrForkBoundaryUnavailable("No finished turns to fork from.")
	}
	lastTurnID := src.lastTurnID
	childReplayStreamID := sdk.NewUUID()
	clonedReplay := make([]sdk.ReplayEvent, len(src.replayLog))
	for i, ev := range src.replayLog {
		ev.EventID = sdk.NewUUID()
		ev.SessionID = in.SessionID
		ev.ReplayStreamID = childReplayStreamID
		ev.Sequence = i + 1
		clonedReplay[i] = ev
	}
	srcCWD := src.cwd
	srcCmds := slices.Clone(src.commands)
	p.mu.Unlock()

	raw, err := src.conn.call(ctx, "session/fork", object{
		"sessionId":  src.native,
		"cwd":        srcCWD,
		"mcpServers": servers,
	})
	if err != nil {
		return nil, runtimeError(err)
	}
	var res struct{ SessionID string }
	if json.Unmarshal(raw, &res) != nil || strings.TrimSpace(res.SessionID) == "" {
		return nil, sdk.ErrRuntimeError("MiniMax Code session/fork did not return a sessionId.", false)
	}

	stamp := now()
	childCat := project(raw, src.conn, srcCmds)
	if len(childCat.ConfigOptions) == 0 {
		p.mu.Lock()
		childCat = src.catalog
		p.mu.Unlock()
	}
	child := &session{
		conn:              src.conn,
		id:                in.SessionID,
		stream:            sdk.NewUUID(),
		native:            res.SessionID,
		cwd:               srcCWD,
		created:           stamp,
		updated:           stamp,
		state:             "idle",
		commands:          srcCmds,
		catalog:           childCat,
		initialPermission: src.initialPermission,
		lastTurnID:        lastTurnID,
		replayStreamID:    childReplayStreamID,
		replayLog:         clonedReplay,
	}
	out := sdk.SessionForkResult{
		Session: child.result().Session,
		Origin: sdk.ForkOrigin{
			Kind:         "fork",
			SessionID:    src.id,
			TurnID:       lastTurnID,
			SourceTurnID: lastTurnID,
		},
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if !src.conn.client.Running() {
		return nil, sdk.ErrSessionStale("")
	}
	if p.sessions[child.id] != nil {
		return nil, sdk.ErrConflict("Fork target sessionId is already attached.")
	}
	p.sessions[child.id] = child
	p.byNative[child.native] = child
	p.forks[child.id] = recordedFork{fingerprint: fp, result: out}
	return out, nil
}

func (p *Proxy) list(ctx context.Context, in sdk.SessionNativeListParams) (any, error) {
	c, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	params := object{}
	if in.CWD != "" {
		if !filepath.IsAbs(in.CWD) {
			return nil, invalid("Expected an absolute cwd.")
		}
		params["cwd"] = in.CWD
	}
	if in.Cursor != nil {
		params["cursor"] = *in.Cursor
	}
	if in.Limit > 0 {
		params["limit"] = in.Limit
	}
	raw, err := c.call(ctx, "session/list", params)
	if err != nil {
		return nil, runtimeError(err)
	}
	var page struct {
		Sessions   []struct{ SessionID, Title, CWD, UpdatedAt string }
		NextCursor *string
	}
	if json.Unmarshal(raw, &page) != nil {
		return nil, sdk.ErrRuntimeError("Invalid session list.", false)
	}
	out := sdk.SessionNativeListResult{Sessions: []sdk.NativeSessionSummary{}, NextCursor: page.NextCursor}
	for _, v := range page.Sessions {
		if v.SessionID != "" {
			out.Sessions = append(out.Sessions, sdk.NativeSessionSummary{ID: v.SessionID, DisplayName: v.Title, CWD: v.CWD, UpdatedAt: v.UpdatedAt})
		}
	}
	return out, nil
}
