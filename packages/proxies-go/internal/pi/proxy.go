package pi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// The SDK serializes Host requests on one lane. Each session's reader and
// prompt waiter additionally synchronize event publication via session.mu.
type Proxy struct {
	bin         string
	legacyEnd   bool
	notify      *sdk.Notifier
	initialized bool
	sessions    map[string]*session
}

func NewProxy(rt Runtime, emit sdk.NotificationSink) *Proxy {
	return &Proxy{bin: rt.Path, legacyEnd: rt.legacyEnd, notify: sdk.NewNotifier(emit, nil), sessions: map[string]*session{}}
}

func (p *Proxy) Close() error {
	var first error
	for id, s := range p.sessions {
		delete(p.sessions, id)
		if err := s.close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (p *Proxy) Dispatch(ctx context.Context, req sdk.WireRequest, respond sdk.RespondFunc) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	respond(p.handle(ctx, req))
	return nil
}

func invalid() error {
	return &sdk.WireRequestError{Code: sdk.CodeInvalidParams, Message: "Invalid Pi request parameters."}
}

type options struct{ ParentSession, StreamingBehavior string }

func (p *Proxy) handle(ctx context.Context, req sdk.WireRequest) (any, error) {
	if req.Method == sdk.MethodInitialize {
		if p.initialized {
			return nil, sdk.ErrAlreadyInitialized("Pi is already initialized.")
		}
		var args sdk.InitializeParams
		if json.Unmarshal(req.Params, &args) != nil {
			return nil, invalid()
		}
		v, ok := sdk.NegotiateVersion(args.Protocol.Versions, []string{sdk.ProtocolV23, sdk.ProtocolV22})
		if !ok || args.Protocol.Name != sdk.ProtocolName {
			return nil, sdk.ErrIncompatibleProtocol("Pi requires gian.proxy 2.2 or 2.3.")
		}
		p.initialized = true
		return sdk.InitializeResult{
			Protocol: sdk.ProtocolNegotiated{Name: sdk.ProtocolName, Version: v},
			Plugin:   sdk.PluginIdentity{ID: PluginID, Name: "Pi", Version: PluginVersion},
			Process:  sdk.ProcessDescriptor{Scope: sdk.ProcessScopeSession},
			Capabilities: map[string]int{
				sdk.CapInputLocalImage: 1, sdk.CapCatalogResolve: 1,
				sdk.CapRuntimeDiscover: 1, sdk.CapRuntimeProbe: 1,
				sdk.CapTurnSteer: 1, sdk.CapInteraction: 1,
				sdk.CapEventReasoning: 1, sdk.CapEventUsage: 1, sdk.CapEventDiff: 1,
				sdk.CapIntegrationMCPStreamable: 1, sdk.CapSessionRename: 1,
				sdk.CapSessionReplay: 1, sdk.CapSessionFork: 1, sdk.CapSessionForkAtTurn: 1,
			},
		}, nil
	}
	if req.Method == sdk.MethodShutdown {
		return sdk.OKResult{OK: true}, nil
	}
	if !p.initialized {
		return nil, sdk.ErrNotInitialized("Initialize Pi first.")
	}
	var opts options
	if len(req.Extensions) > 0 {
		var raw map[string]json.RawMessage
		if json.Unmarshal(req.Extensions, &raw) != nil {
			return nil, invalid()
		}
		if val, ok := raw[PluginID]; ok {
			var ext struct {
				SchemaVersion int
				Payload       options
			}
			if json.Unmarshal(val, &ext) != nil || ext.SchemaVersion != 1 {
				return nil, invalid()
			}
			opts = ext.Payload
		}
	}
	switch req.Method {
	case sdk.MethodRuntimeDiscover:
		return Discover(ctx)
	case sdk.MethodRuntimeProbe:
		var args sdk.RuntimeProbeParams
		if json.Unmarshal(req.Params, &args) != nil {
			return nil, invalid()
		}
		return Probe(ctx, args.Path)
	case sdk.MethodCatalogList, sdk.MethodCatalogResolve:
		var args sdk.CatalogResolveParams
		if json.Unmarshal(req.Params, &args) != nil {
			return nil, invalid()
		}
		return p.catalog(ctx, args, req.Method == sdk.MethodCatalogResolve)
	case sdk.MethodSessionCreate:
		var args sdk.SessionCreateParams
		if err := sdk.DecodeSessionCreate(req.Params, &args); err != nil {
			return nil, err
		}
		if args.SessionID == "" {
			return nil, invalid()
		}
		return p.create(ctx, args, opts.ParentSession)
	case sdk.MethodSessionFork:
		var args sdk.SessionForkParams
		if json.Unmarshal(req.Params, &args) != nil || args.SessionID == "" {
			return nil, invalid()
		}
		return p.fork(ctx, args)
	case sdk.MethodSessionGet, sdk.MethodSessionClose, sdk.MethodSessionRename, sdk.MethodSessionReplay,
		sdk.MethodTurnStart, sdk.MethodTurnSteer, sdk.MethodTurnInterrupt, sdk.MethodInteractionRespond:
		var args sdk.TurnStartParams
		if json.Unmarshal(req.Params, &args) != nil {
			return nil, invalid()
		}
		s := p.sessions[args.SessionID]
		if s == nil {
			return nil, sdk.ErrSessionNotFound("Unknown Pi session.")
		}
		if req.Method == sdk.MethodSessionGet {
			return sdk.SessionResult{Session: s.snapshot()}, nil
		}
		if s.info.StreamID != args.StreamID {
			return nil, sdk.ErrSessionStale("Stale Pi session stream.")
		}
		switch req.Method {
		case sdk.MethodSessionRename:
			var a sdk.SessionRenameParams
			if json.Unmarshal(req.Params, &a) != nil {
				return nil, invalid()
			}
			return s.rename(ctx, a.Name)
		case sdk.MethodSessionReplay:
			var a sdk.SessionReplayParams
			if json.Unmarshal(req.Params, &a) != nil {
				return nil, invalid()
			}
			return s.page(a)
		case sdk.MethodSessionClose:
			delete(p.sessions, args.SessionID)
			return sdk.OKResult{OK: true}, s.close()
		case sdk.MethodInteractionRespond:
			var a sdk.InteractionRespondParams
			if json.Unmarshal(req.Params, &a) != nil {
				return nil, invalid()
			}
			return s.respond(a)
		case sdk.MethodTurnInterrupt:
			return s.interrupt(ctx, args.TurnID)
		default:
			return s.submit(ctx, args, opts.StreamingBehavior, req.Method == sdk.MethodTurnSteer)
		}
	default:
		if _, ok := sdk.OptionalMethodCapabilities[req.Method]; ok {
			return nil, sdk.ErrCapabilityNotSupported("Pi does not support " + req.Method + ".")
		}
		return nil, &sdk.WireRequestError{Code: sdk.CodeMethodNotFound, Message: "Unknown method."}
	}
}

func promptFields(input []sdk.InputItem) (object, error) {
	var texts []string
	var images []object
	budget := 12 << 20
	for _, item := range input {
		switch item.Type {
		case "text":
			texts = append(texts, item.Text)
		case "localImage":
			if !filepath.IsAbs(item.Path) {
				return nil, invalid()
			}
			info, err := os.Stat(item.Path)
			if err != nil || !info.Mode().IsRegular() || info.Size() > int64(budget) {
				return nil, invalid()
			}
			file, err := os.Open(item.Path)
			if err != nil {
				return nil, invalid()
			}
			data, err := io.ReadAll(io.LimitReader(file, int64(budget)+1))
			file.Close()
			mime := http.DetectContentType(data)
			if err != nil || len(data) > budget || !strings.HasPrefix(mime, "image/") {
				return nil, invalid()
			}
			budget -= len(data)
			images = append(images, object{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(data)})
		default:
			return nil, invalid()
		}
	}
	message := strings.Join(texts, "\n")
	if message == "" && len(images) == 0 {
		return nil, invalid()
	}
	fields := object{"message": message}
	if len(images) > 0 {
		fields["images"] = images
	}
	return fields, nil
}

func (s *session) submit(ctx context.Context, args sdk.TurnStartParams, behavior string, steer bool) (any, error) {
	if args.TurnID == "" || behavior != "" && behavior != "steer" && behavior != "followUp" {
		return nil, invalid()
	}
	accepted := sdk.AcceptedTurnResult{Accepted: true, TurnID: args.TurnID}
	fields, err := promptFields(args.Input)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	t := s.active
	s.mu.Unlock()
	if steer {
		if t == nil || t.scope.TurnID != args.TurnID {
			return nil, sdk.ErrTurnNotFound("No matching Pi turn.")
		}
		command := "steer"
		if behavior == "followUp" {
			command = "follow_up"
		}
		return accepted, s.client.call(ctx, command, fields, nil)
	}
	if t != nil {
		return nil, sdk.ErrSessionBusy("Pi is running.", true)
	}
	if behavior != "" {
		fields["streamingBehavior"] = behavior
	}
	if !s.hasConfirmedModel() {
		if err := s.restartForLogin(ctx); err != nil {
			return nil, err
		}
	}
	if modelWindow, err := configure(ctx, s.client, args.Config); err != nil {
		if domain, ok := err.(*sdk.DomainError); ok && domain.Code == sdk.DomainRuntimeError &&
			!s.hasConfirmedModel() && detectPiAuthState(piConfigHome(os.Getenv), os.Getenv) == piAuthSignedOut {
			return nil, sdk.ErrRuntimeAuthRequired(piAuthHint)
		}
		return nil, err
	} else {
		s.mu.Lock()
		if modelWindow > 0 {
			s.contextWindow = modelWindow
		}
		if value := args.Config["model"]; value != nil && value != "" {
			s.hasModel = true
		}
		s.mu.Unlock()
	}
	s.recordBoundary(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.State != "idle" {
		return nil, sdk.ErrSessionClosed("Pi is not available.")
	}
	t = &turn{scope: sdk.TurnScope{SessionID: s.info.ID, StreamID: s.info.StreamID, TurnID: args.TurnID},
		dialogs: map[string]*dialog{}, tools: map[string]toolCall{}}
	wait, err := s.client.send("prompt", fields)
	if err != nil {
		return nil, err
	}
	// The reader cannot publish even an immediate extension dialog before this.
	s.active = t
	s.info.State = "running"
	s.notify.TurnStarted(t.scope)
	promptCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.cancel = cancel
	promptClient := s.client
	go func() {
		var data struct{ Disposition string }
		err := wait(promptCtx, &data)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.active != t {
			return
		}
		if promptCtx.Err() != nil {
			s.finish("", "Pi prompt acknowledgement timed out.")
			s.info.State = "error"
			go promptClient.close()
		} else if err != nil {
			s.finish("", "Pi rejected the prompt or did not respond.")
		} else if data.Disposition == "handled" {
			if t.interrupted {
				s.finish("interrupted", "")
			} else {
				s.finish("completed", "")
			}
		}
	}()
	return accepted, nil
}

func (s *session) interrupt(ctx context.Context, id string) (any, error) {
	s.mu.Lock()
	t := s.active
	if t == nil || t.scope.TurnID != id {
		s.mu.Unlock()
		return nil, sdk.ErrTurnNotFound("No matching Pi turn.")
	}
	t.interrupted = true
	for id := range t.dialogs {
		s.cancelDialog(id, "cancelled")
	}
	s.mu.Unlock()
	clearCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	clearErr := s.client.call(clearCtx, "clear_queue", nil, nil)
	if err := s.client.call(ctx, "abort", nil, nil); err != nil {
		return nil, err
	}
	return sdk.AcceptedTurnResult{Accepted: true, TurnID: id}, clearErr
}
