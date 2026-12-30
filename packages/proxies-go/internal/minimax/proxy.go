package minimax

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	steerMethod = "mcode/session/steer"
	btwMethod   = "mcode/session/btw"
)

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
}
type session struct {
	conn                                        *connection
	id, stream, native, created, updated, state string
	catalog                                     sdk.CatalogResult
	initialPermission                           string
	turn                                        *turn
}

func NewProxy(path string, emit sdk.NotificationSink) *Proxy {
	return &Proxy{path: path, notify: sdk.NewNotifier(emit, sdk.NewStreamSequencer())}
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
	if s := p.session; s != nil && s.turn != nil {
		p.finishLocked(s, acp.CallOutcome{Err: context.Canceled})
	}
	p.session = nil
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
	attached := p.session != nil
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
	caps := map[string]int{sdk.CapInteraction: 1, sdk.CapEventReasoning: 1, sdk.CapEventPlan: 1, sdk.CapEventUsage: 1, sdk.CapCatalogModeSemantics: 1,
		sdk.CapRuntimeDiscover: 1, sdk.CapRuntimeProbe: 1, sdk.CapCatalogResolve: 1}
	if a.SessionCapabilities != nil && a.SessionCapabilities.List != nil {
		caps[sdk.CapSessionNativeList] = 1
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
	case sdk.MethodSessionGet:
		var in sdk.SessionGetParams
		if !decode(&in) {
			break
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.session == nil || p.session.id != in.SessionID {
			return nil, sdk.ErrSessionNotFound("")
		}
		return p.session.result(), nil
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
		p.detach()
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
	s := p.session
	if s == nil || id != s.id {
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
	busy := p.session != nil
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
	raw, err := c.call(ctx, method, params)
	if method == "session/resume" && isRPC(err, -32601) && caps.LoadSession {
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
	stamp := now()
	s := &session{conn: c, id: in.SessionID, stream: sdk.NewUUID(), native: native, created: stamp, updated: stamp, state: "idle", catalog: project(raw, c)}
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
	p.session = s
	return s.result(), nil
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
