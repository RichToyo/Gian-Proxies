package dsh

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

var (
	baseCapabilities = map[string]int{
		proxysdk.CapCatalogResolve:           1,
		proxysdk.CapSessionReplay:            1,
		proxysdk.CapSessionCreateHostBinding: 1,
		proxysdk.CapEventReasoning:           1,
		proxysdk.CapEventUsage:               1,
		proxysdk.CapEventStep:                1,
		proxysdk.CapEventRequest:             1,
	}

	bridgeCapabilityMap = map[string][]string{
		"turn.steer":                     {proxysdk.CapTurnSteer},
		"input.attachments":              {proxysdk.CapInputLocalFile, proxysdk.CapInputLocalImage},
		"input.skill":                    {proxysdk.CapInputSkill},
		"session.fork":                   {proxysdk.CapSessionFork, proxysdk.CapSessionForkAtTurn, proxysdk.CapSidechat},
		"session.native.list":            {proxysdk.CapSessionNativeList},
		"integration.mcp.streamableHttp": {proxysdk.CapIntegrationMCPStreamable},
	}

	catalogInputTypes = map[string]bool{
		"text":       true,
		"localFile":  true,
		"localImage": true,
		"skill":      true,
	}

	wireDomainCodes = func() map[string]bool {
		m := make(map[string]bool, len(proxysdk.AllDomainCodes))
		for _, c := range proxysdk.AllDomainCodes {
			m[string(c)] = true
		}
		return m
	}()

	quotaNonceRe      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	quotaCurrencyRe   = regexp.MustCompile(`^[A-Z]{3}$`)
	quotaDecimalRe    = regexp.MustCompile(`^-?\d{1,30}(?:\.\d{1,12})?$`)
	quotaControlRe    = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	strictISO8601Re   = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})[Tt](\d{2}:\d{2}:\d{2})(?:\.(\d+))?([Zz]|([+-])(\d{2}):(\d{2}))$`)
	customItemIDRe    = regexp.MustCompile(`^ci1_[a-f0-9]{32}$`)
	validQuotaStatus  = map[string]bool{"ready": true, "auth_required": true, "unsupported": true, "excluded": true, "error": true}
	validQuotaErrors  = map[string]bool{"unavailable": true, "auth_required": true, "rate_limited": true, "timeout": true, "invalid_response": true}
	validCustListStat = map[string]bool{"ok": true, "provider_unsupported": true, "proxy_unsupported": true, "unavailable": true}
	validCustComplete = map[string]bool{"effective": true, "configured": true, "partial": true, "none": true}
	validCustAct      = map[string]bool{"enabled": true, "disabled": true, "shadowed": true, "pending_trust": true, "invalid": true, "unknown": true}
	validCustScope    = map[string]bool{"user": true, "workspace": true, "directory": true, "system": true, "unknown": true}
	validCustOrigin   = map[string]bool{"builtin": true, "user_file": true, "project_file": true, "plugin": true, "managed": true, "unknown": true}
	validCustDisc     = map[string]bool{"provider_api": true, "provider_cli": true, "config_parse": true, "filesystem_scan": true}
	validSkillFormats = map[string]bool{"agent-skill": true, "legacy-command": true, "provider-builtin": true, "unknown": true}
	validMCPTrans     = map[string]bool{"stdio": true, "http": true, "sse": true, "websocket": true, "other": true, "unknown": true}
	validRuleStatuses = map[string]bool{"effective": true, "imported": true, "subtree": true, "inactive": true, "unreadable": true, "unknown": true, "configured": true}
	validDiagCodes    = map[string]bool{
		"INVENTORY_TRUNCATED":        true,
		"SOURCE_UNREADABLE":          true,
		"SOURCE_MALFORMED":           true,
		"SOURCE_UNTRUSTED":           true,
		"SOURCE_NOT_ENUMERABLE":      true,
		"PROVIDER_INSPECTION_FAILED": true,
		"EFFECTIVE_STATE_UNRESOLVED": true,
		"PROXY_UPGRADE_REQUIRED":     true,
		"FIELD_REDACTED":             true,
	}
)

// ProxyOptions configures DshProxy.
type ProxyOptions struct {
	Bridge         BridgeTransport
	LaunchError    error
	PluginVersion  string
	HostBindingKey string
	DSHHome        string
	DataDir        string
	Getenv         func(string) string
	Emit           proxysdk.NotificationSink
}

type sidechatRecord struct {
	parentSessionID   string
	resumeRefID       string
	anchor            proxysdk.SidechatAnchor
	createFingerprint string
	resumeFingerprint string
	bridgeClosed      bool
	closingMarked     bool
}

type interactionRespEntry struct {
	interactionID string
	actionID      string
	fingerprint   string
}

type forkOriginRecord struct {
	fingerprint     string
	origin          proxysdk.ForkOrigin
	attachmentGen   uint64
	streamID        string
	nativeSessionID string
}

type heldEvent struct {
	sessionID string
	method    string
	params    map[string]any
}

type dshNotificationHold struct {
	depth    int
	flushing bool
	buffer   []heldEvent
}

type catalogState struct {
	catalogRevision string
	configOptions   []proxysdk.ConfigOption
}

// DshProxy implements proxysdk.Handler for ai.deepseek.harness over gian.dsh.bridge/1.0.
type DshProxy struct {
	bridge         BridgeTransport
	launchErr      error
	pluginVersion  string
	hostBindingKey string
	dshHome        string
	getenv         func(string) string
	service        *DshProxyService
	resumeStore    *proxysdk.OpaqueSidechatResumeStore

	mu                       sync.Mutex
	replayToolNames          map[string]map[string]string
	initialized              bool
	protocolVersion          string
	capabilities             map[string]int
	catalogState             catalogState
	catalogInput             []proxysdk.InputDescriptor
	interactionResponses     map[string]interactionRespEntry
	steerFingerprints        map[string]string
	forkOrigins              map[string]forkOriginRecord
	sidechats                map[string]*sidechatRecord
	closingSidechatRefs      map[string]int
	closingSidechatIDs       map[string]int
	beforeMarkSidechatClosed func(sidechatID, resumeRefID string) // optional test hook for deterministic race tests

	holdMu   sync.Mutex
	holdCond *sync.Cond
	holds    map[string]*dshNotificationHold
	emitSink proxysdk.NotificationSink

	unsubNotif func()
	unsubExit  func()
}

func normalizeLaunchError(err error) error {
	if err == nil {
		return nil
	}
	var domErr *proxysdk.DomainError
	if errors.As(err, &domErr) {
		if domErr.Code == proxysdk.DomainRuntimeUnavailable && domErr.Details != nil {
			if reason, ok := domErr.Details["reason"].(string); ok && reason != "" {
				return domErr
			}
		}
		details := map[string]any{"reason": ReasonRuntimeUnhealthy}
		for k, v := range domErr.Details {
			details[k] = v
		}
		if reason, _ := details["reason"].(string); reason == "" {
			details["reason"] = ReasonRuntimeUnhealthy
		}
		return proxysdk.NewDomainError(proxysdk.DomainRuntimeUnavailable, domErr.Message, domErr.Retryable, details)
	}
	return runtimeUnhealthyError(err.Error())
}

// NewProxy constructs a DshProxy bound to opts.Bridge.
func NewProxy(opts ProxyOptions) (*DshProxy, error) {
	ver := opts.PluginVersion
	if ver == "" {
		ver = PluginVersion
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	home := opts.DSHHome
	if home == "" {
		home = DSHHome(getenv)
	}
	store, err := proxysdk.NewOpaqueSidechatResumeStore(opts.DataDir)
	if err != nil {
		return nil, err
	}

	p := &DshProxy{
		bridge:               opts.Bridge,
		launchErr:            normalizeLaunchError(opts.LaunchError),
		pluginVersion:        ver,
		hostBindingKey:       opts.HostBindingKey,
		dshHome:              home,
		getenv:               getenv,
		resumeStore:          store,
		protocolVersion:      proxysdk.ProtocolV21,
		capabilities:         cloneCaps(baseCapabilities),
		catalogInput:         []proxysdk.InputDescriptor{{Type: "text"}},
		interactionResponses: make(map[string]interactionRespEntry),
		steerFingerprints:    make(map[string]string),
		forkOrigins:          make(map[string]forkOriginRecord),
		sidechats:            make(map[string]*sidechatRecord),
		closingSidechatRefs:  make(map[string]int),
		closingSidechatIDs:   make(map[string]int),
		holds:                make(map[string]*dshNotificationHold),
		emitSink:             opts.Emit,
	}
	p.holdCond = sync.NewCond(&p.holdMu)
	p.catalogState = catalogState{
		catalogRevision: fmt.Sprintf("dsh-catalog-%s-bootstrap", ver),
		configOptions:   defaultConfigOptions(),
	}
	p.service = NewDshProxyService(ServiceOptions{
		Emit: func(ev EmittedEvent) {
			p.emit(ev.Method, ev.Params)
		},
		PluginVersion: ver,
		DSHHome:       home,
	})

	if p.bridge != nil {
		p.unsubNotif = p.bridge.OnNotification(func(notification BridgeNotification) {
			if notification.Method == "interaction.requested" && p.handleHostOnlyInteraction(notification.Params) {
				return
			}
			if notification.Method == "catalog.changed" {
				p.mu.Lock()
				initd := p.initialized
				p.mu.Unlock()
				if !initd {
					return
				}
				var rev string
				if nativeRev, ok := notification.Params["catalogRevision"].(string); ok {
					rev = p.catalogRevisionFrom(map[string]any{"catalogRevision": nativeRev})
				}
				data := map[string]any{"reason": "catalog-changed"}
				revForHash := "unavailable"
				if rev != "" {
					data["revision"] = rev
					revForHash = rev
				}
				p.emit(proxysdk.NotifyCatalogChanged, map[string]any{
					"eventId":   HashID([]any{"catalog", revForHash, time.Now().UnixMilli()}),
					"emittedAt": NowISO(),
					"data":      data,
				})
				return
			}
			p.service.HandleBridgeNotification(notification)
		})
		p.unsubExit = p.bridge.OnExit(func(info BridgeExitInfo) {
			p.service.HandleRuntimeExited(info)
		})
	}

	return p, nil
}

// SetEmitSink replaces the notification sink (primarily for tests).
func (p *DshProxy) SetEmitSink(sink proxysdk.NotificationSink) {
	p.holdMu.Lock()
	p.emitSink = sink
	p.holdMu.Unlock()
}

func (p *DshProxy) emit(method string, params map[string]any) {
	sid, _ := params["sessionId"].(string)
	p.holdMu.Lock()
	if sid != "" {
		if h := p.holds[sid]; h != nil && (h.depth > 0 || h.flushing) {
			h.buffer = append(h.buffer, heldEvent{sessionID: sid, method: method, params: params})
			p.holdMu.Unlock()
			return
		}
	}
	sink := p.emitSink
	p.holdMu.Unlock()
	if sink != nil {
		sink(method, params)
	}
}

func (p *DshProxy) releaseSessionHolds(sessions []string) {
	for _, id := range sessions {
		p.releaseSessionHold(id)
	}
}

func (p *DshProxy) releaseSessionHold(id string) {
	p.holdMu.Lock()
	h := p.holds[id]
	if h == nil {
		p.holdMu.Unlock()
		return
	}
	h.depth--
	if h.depth < 0 {
		h.depth = 0
	}
	if h.depth > 0 || h.flushing {
		p.holdCond.Broadcast()
		p.holdMu.Unlock()
		return
	}
	if len(h.buffer) == 0 {
		delete(p.holds, id)
		p.holdCond.Broadcast()
		p.holdMu.Unlock()
		return
	}
	h.flushing = true
	for {
		if h.depth > 0 || len(h.buffer) == 0 {
			h.flushing = false
			if h.depth == 0 && len(h.buffer) == 0 {
				delete(p.holds, id)
			}
			p.holdCond.Broadcast()
			p.holdMu.Unlock()
			return
		}
		batch := h.buffer
		h.buffer = nil
		sink := p.emitSink
		p.holdMu.Unlock()

		if sink != nil {
			for _, ev := range batch {
				sink(ev.method, ev.params)
			}
		}

		p.holdMu.Lock()
	}
}

// acquireCloseHolds waits for all outstanding holds and in-flight flushes on
// sessions (such as delayed overtake turn.interrupt requests) to finish before
// acquiring the close hold, preventing premature close barriers.
func (p *DshProxy) acquireCloseHolds(ctx context.Context, sessions []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	stopWatch := context.AfterFunc(ctx, func() {
		p.holdMu.Lock()
		p.holdCond.Broadcast()
		p.holdMu.Unlock()
	})
	defer stopWatch()

	p.holdMu.Lock()
	for {
		busy := false
		for _, id := range sessions {
			if h := p.holds[id]; h != nil && (h.depth > 0 || h.flushing) {
				busy = true
				break
			}
		}
		if !busy || ctx.Err() != nil {
			break
		}
		p.holdCond.Wait()
	}
	for _, id := range sessions {
		h := p.holds[id]
		if h == nil {
			h = &dshNotificationHold{}
			p.holds[id] = h
		}
		h.depth++
	}
	p.holdMu.Unlock()
}

// releaseAndDrainCloseBarrier releases our close hold, waits for any other
// concurrent hold on the same session to finish, and strictly drains all
// buffered terminal/content notifications BEFORE close responds.
func (p *DshProxy) releaseAndDrainCloseBarrier(ctx context.Context, sessions []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	stopWatch := context.AfterFunc(ctx, func() {
		p.holdMu.Lock()
		p.holdCond.Broadcast()
		p.holdMu.Unlock()
	})
	defer stopWatch()

	for _, id := range sessions {
		p.holdMu.Lock()
		h := p.holds[id]
		if h == nil {
			p.holdMu.Unlock()
			continue
		}
		h.depth--
		if h.depth < 0 {
			h.depth = 0
		}
		p.holdCond.Broadcast()
		for (h.depth > 0 || h.flushing) && ctx.Err() == nil {
			p.holdCond.Wait()
		}
		if len(h.buffer) == 0 {
			if h.depth == 0 && !h.flushing {
				delete(p.holds, id)
			}
			p.holdCond.Broadcast()
			p.holdMu.Unlock()
			continue
		}
		h.flushing = true
		for {
			if len(h.buffer) == 0 {
				h.flushing = false
				if h.depth == 0 {
					delete(p.holds, id)
				}
				p.holdCond.Broadcast()
				p.holdMu.Unlock()
				break
			}
			batch := h.buffer
			h.buffer = nil
			sink := p.emitSink
			p.holdMu.Unlock()

			if sink != nil {
				for _, ev := range batch {
					sink(ev.method, ev.params)
				}
			}

			p.holdMu.Lock()
		}
	}
}

func heldSessionsFor(params map[string]any) []string {
	seen := make(map[string]bool)
	var ids []string
	for _, key := range []string{"sessionId", "sourceSessionId", "parentSessionId", "sidechatId"} {
		if v, ok := params[key].(string); ok && v != "" && !seen[v] {
			seen[v] = true
			ids = append(ids, v)
		}
	}
	return ids
}

// Dispatch implements proxysdk.Handler with per-session Response-before-Notification
// ordering and strict close barriers for session.close and sidechat.close.
func (p *DshProxy) Dispatch(ctx context.Context, req proxysdk.WireRequest, respond proxysdk.RespondFunc) error {
	var params map[string]any
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			respond(nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Invalid params."})
			return nil
		}
	}
	if params == nil {
		params = map[string]any{}
	}

	sessions := heldSessionsFor(params)
	isClose := req.Method == proxysdk.MethodSidechatClose || req.Method == proxysdk.MethodSessionClose
	if isClose {
		p.acquireCloseHolds(ctx, sessions)
	} else {
		p.holdMu.Lock()
		for _, id := range sessions {
			h := p.holds[id]
			if h == nil {
				h = &dshNotificationHold{}
				p.holds[id] = h
			}
			h.depth++
		}
		p.holdMu.Unlock()
	}

	res, err := p.route(ctx, req.Method, params, req.Extensions)

	if isClose && err == nil {
		p.releaseAndDrainCloseBarrier(ctx, sessions)
		respond(res, err)
		return nil
	}
	respond(res, err)
	p.releaseSessionHolds(sessions)
	return nil
}

// Close terminates the underlying DSH bridge process group cleanly.
func (p *DshProxy) Close() error {
	if p.unsubNotif != nil {
		p.unsubNotif()
	}
	if p.unsubExit != nil {
		p.unsubExit()
	}
	if p.bridge != nil {
		return p.bridge.Stop()
	}
	return nil
}

// ErrorMapper maps DSH proxy errors into canonical JSON-RPC error objects,
// matching packages/proxies/dsh-proxy/src/protocol/v2-adapter.ts normalizeError.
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
	var brErr *BridgeClientError
	if errors.As(err, &brErr) {
		known := brErr.DomainCode != "" && wireDomainCodes[brErr.DomainCode]
		domCode := proxysdk.DomainRuntimeError
		details := map[string]any{"bridgeCode": brErr.Code}
		if known {
			domCode = proxysdk.DomainCode(brErr.DomainCode)
		} else if brErr.DomainCode != "" {
			details["nativeCode"] = brErr.DomainCode
		}
		return proxysdk.JSONRPCErrorObject{
			Code:    proxysdk.CodeDomainError,
			Message: proxysdk.RedactSensitiveText(brErr.Message),
			Data: proxysdk.JSONRPCErrorData{
				DomainCode: domCode,
				Retryable:  brErr.Retryable,
				Details:    details,
			},
		}
	}
	return proxysdk.DefaultErrorMapper(err)
}

func (p *DshProxy) route(ctx context.Context, method string, params map[string]any, extensions json.RawMessage) (any, error) {
	p.mu.Lock()
	initd := p.initialized
	protoVer := p.protocolVersion
	caps := cloneCaps(p.capabilities)
	p.mu.Unlock()

	if method != proxysdk.MethodInitialize && method != proxysdk.MethodShutdown && !initd {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainNotInitialized), Message: "initialize must be the first request."}
	}

	switch method {
	case proxysdk.MethodInitialize:
		return p.initialize(ctx, params)
	case proxysdk.MethodCatalogList:
		return p.catalogList(ctx)
	case proxysdk.MethodCatalogResolve:
		return p.catalogResolve(ctx, params)
	case proxysdk.MethodAccountQuotaRead:
		if caps[proxysdk.CapAccountQuotaRead] != 1 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "Official quota is unsupported."}
		}
		return p.accountQuotaRead(ctx, params)
	case proxysdk.MethodSessionCreate:
		return p.sessionCreate(ctx, params, extensions)
	case proxysdk.MethodSessionGet:
		return p.sessionGet(ctx, params)
	case proxysdk.MethodTurnStart:
		return p.turnStart(ctx, params)
	case proxysdk.MethodTurnInterrupt:
		return p.turnInterrupt(ctx, params)
	case proxysdk.MethodTurnSteer:
		if caps[proxysdk.CapTurnSteer] == 0 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "turn.steer is not advertised for DSH."}
		}
		return p.turnSteer(ctx, params)
	case proxysdk.MethodInteractionRespond:
		if caps[proxysdk.CapInteraction] == 0 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "interaction is not advertised for DSH."}
		}
		return p.interactionRespond(ctx, params)
	case proxysdk.MethodSessionClose:
		return p.sessionClose(ctx, params)
	case proxysdk.MethodSessionReplay:
		return p.sessionReplay(ctx, params)
	case proxysdk.MethodSessionNativeList:
		if caps[proxysdk.CapSessionNativeList] == 0 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "session.native.list is not advertised for DSH."}
		}
		req := map[string]any{}
		if cwd, ok := params["cwd"].(string); ok {
			req["cwd"] = cwd
		}
		if cursor, exists := params["cursor"]; exists {
			req["cursor"] = cursor
		}
		if limit, ok := asInt(params["limit"]); ok {
			req["limit"] = limit
		}
		return p.bridge.Request(ctx, "session.native.list", req, 0)
	case proxysdk.MethodSessionNativeDelete:
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "session.native.delete is not advertised for DSH."}
	case proxysdk.MethodSessionRename:
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "session.rename is not advertised for DSH."}
	case proxysdk.MethodSessionFork:
		if caps[proxysdk.CapSessionFork] == 0 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "session.fork is not advertised for DSH."}
		}
		return p.sessionFork(ctx, params, extensions)
	case proxysdk.MethodSidechatCreate:
		if caps[proxysdk.CapSidechat] == 0 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "sidechat is not advertised for DSH."}
		}
		return p.createSidechat(ctx, params)
	case proxysdk.MethodSidechatResume:
		if caps[proxysdk.CapSidechat] == 0 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "sidechat is not advertised for DSH."}
		}
		return p.resumeSidechat(ctx, params)
	case proxysdk.MethodSidechatClose:
		return p.closeSidechat(ctx, params)
	case proxysdk.MethodRuntimeDiscover:
		if protoVer == proxysdk.ProtocolV21 {
			return nil, &ServiceError{DomainCode: "METHOD_NOT_FOUND", Message: "runtime.discover requires gian.proxy/2.2."}
		}
		return Discover(ctx, p.getenv)
	case proxysdk.MethodRuntimeProbe:
		if protoVer == proxysdk.ProtocolV21 {
			return nil, &ServiceError{DomainCode: "METHOD_NOT_FOUND", Message: "runtime.probe requires gian.proxy/2.2."}
		}
		return Probe(ctx, strOf(params["path"]), p.getenv)
	case proxysdk.MethodCustomizationList, proxysdk.MethodCustomizationDetail:
		if protoVer != proxysdk.ProtocolV23 {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: method + " requires gian.proxy/2.3."}
		}
		return p.customization(ctx, method, params)
	case proxysdk.MethodShutdown:
		return p.shutdown(ctx)
	default:
		return nil, &ServiceError{DomainCode: "METHOD_NOT_FOUND", Message: fmt.Sprintf("Unknown method %s.", method)}
	}
}

func defaultConfigOptions() []proxysdk.ConfigOption {
	return []proxysdk.ConfigOption{
		{
			ID:           "provider",
			DisplayName:  "Provider",
			Description:  "DSH model provider route.",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: "deepseek-official",
			Choices:      []proxysdk.ConfigChoice{{Value: "deepseek-official", DisplayName: "DeepSeek"}},
		},
		{
			ID:           "model",
			DisplayName:  "Model",
			Description:  "Provider model for DeepSeek Harness turns.",
			Binding:      "turn",
			Control:      "select",
			Required:     true,
			DefaultValue: "deepseek-flash",
			Choices: []proxysdk.ConfigChoice{
				{Value: "deepseek-flash", DisplayName: "DeepSeek-V4.1-Flash"},
				{Value: "deepseek-v4-pro", DisplayName: "DeepSeek-V4-Pro"},
			},
		},
		{
			ID:           "effort",
			DisplayName:  "Reasoning effort",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: "medium",
			Choices: []proxysdk.ConfigChoice{
				{Value: "low", DisplayName: "Low"},
				{Value: "medium", DisplayName: "Medium"},
				{Value: "high", DisplayName: "High"},
			},
		},
	}
}

func (p *DshProxy) initialize(ctx context.Context, params map[string]any) (any, error) {
	p.mu.Lock()
	if p.initialized {
		p.mu.Unlock()
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainAlreadyInitialized), Message: "initialize can only be sent once."}
	}
	p.mu.Unlock()

	protoMap, _ := params["protocol"].(map[string]any)
	if name, _ := protoMap["name"].(string); name != proxysdk.ProtocolName {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainIncompatibleProtocol), Message: "Expected gian.proxy protocol name."}
	}
	rawVersions, _ := protoMap["versions"].([]any)
	offered := make([]string, 0, len(rawVersions))
	for _, rv := range rawVersions {
		if s, ok := rv.(string); ok {
			offered = append(offered, s)
		}
	}
	selected, ok := proxysdk.NegotiateVersion(offered, []string{proxysdk.ProtocolV23, proxysdk.ProtocolV22, proxysdk.ProtocolV21})
	if !ok {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainIncompatibleProtocol), Message: "gian.proxy/2.1, 2.2, or 2.3 is required."}
	}
	if p.launchErr != nil {
		return nil, p.launchErr
	}

	caps := cloneCaps(baseCapabilities)
	var nextCatState *catalogState
	var nextCatInput []proxysdk.InputDescriptor

	if p.bridge != nil && (selected == proxysdk.ProtocolV21 || p.getenv(proxysdk.RuntimeBinEnv) != "" || p.getenv("GIAN_DSH_HOST_ENTRY") != "") {
		bridgeInit, err := p.bridge.Ready(ctx)
		if err != nil {
			return nil, err
		}
		bridgeCaps, _ := bridgeInit["capabilities"].(map[string]any)
		for bridgeKey, gianNames := range bridgeCapabilityMap {
			if _, exists := bridgeCaps[bridgeKey]; !exists {
				continue
			}
			for _, gName := range gianNames {
				caps[gName] = 1
			}
		}
		if rt, ok := bridgeInit["runtime"].(map[string]any); ok {
			if sfv, ok2 := asInt(rt["sessionFormatVersion"]); ok2 && sfv == 4 {
				caps[proxysdk.CapEventPlan] = 1
				caps[proxysdk.CapEventDiff] = 1
			}
		}
		if selected == proxysdk.ProtocolV23 {
			if qv, ok := asInt(bridgeCaps["account.quota.read"]); ok && qv == 1 {
				caps[proxysdk.CapAccountQuotaRead] = 1
			}
		}
		if _, hasInter := bridgeCaps["interaction"]; hasInter {
			caps[proxysdk.CapInteraction] = 1
		}
		if selected != proxysdk.ProtocolV21 {
			caps[proxysdk.CapRuntimeDiscover] = 1
			caps[proxysdk.CapRuntimeProbe] = 1
		}
		if selected == proxysdk.ProtocolV23 {
			caps[proxysdk.CapCustomizationList] = 1
		}

		// Store caps before parsing catalogOptionsFrom (uses interaction capability).
		p.mu.Lock()
		p.capabilities = cloneCaps(caps)
		p.mu.Unlock()

		catalog, cerr := p.bridge.Request(ctx, "catalog.list", map[string]any{}, 0)
		if cerr != nil {
			mapped := ErrorMapper(cerr)
			if data, ok := mapped.Data.(proxysdk.JSONRPCErrorData); !ok || data.DomainCode != proxysdk.DomainRuntimeAuthRequired {
				return nil, cerr
			}
		} else {
			opts, oerr := p.catalogOptionsFrom(catalog, "", "", caps)
			if oerr != nil {
				mapped := ErrorMapper(oerr)
				if data, ok := mapped.Data.(proxysdk.JSONRPCErrorData); !ok || data.DomainCode != proxysdk.DomainRuntimeAuthRequired {
					return nil, oerr
				}
			} else {
				nextCatState = &catalogState{
					catalogRevision: p.catalogRevisionFrom(catalog),
					configOptions:   opts,
				}
				nextCatInput = catalogInputFrom(catalog)
			}
		}
	} else {
		if selected != proxysdk.ProtocolV21 {
			caps[proxysdk.CapRuntimeDiscover] = 1
			caps[proxysdk.CapRuntimeProbe] = 1
		}
		if selected == proxysdk.ProtocolV23 {
			caps[proxysdk.CapCustomizationList] = 1
		}
	}

	p.mu.Lock()
	p.protocolVersion = selected
	p.capabilities = cloneCaps(caps)
	if nextCatState != nil {
		p.catalogState = *nextCatState
	}
	if nextCatInput != nil {
		p.catalogInput = nextCatInput
	}
	p.initialized = true
	p.mu.Unlock()

	return proxysdk.InitializeResult{
		Protocol: proxysdk.ProtocolNegotiated{Name: proxysdk.ProtocolName, Version: selected},
		Plugin: proxysdk.PluginIdentity{
			ID:      PluginID,
			Name:    PluginName,
			Version: p.pluginVersion,
		},
		Process:      proxysdk.ProcessDescriptor{Scope: proxysdk.ProcessScopeShared},
		Capabilities: proxysdk.WithToolProfile(caps, proxysdk.BestEffort),
	}, nil
}

func (p *DshProxy) catalogRevisionFrom(catalog map[string]any) string {
	nativeRev, _ := catalog["catalogRevision"].(string)
	if nativeRev == "" {
		nativeRev = "unknown"
	}
	sum := sha256.Sum256([]byte(nativeRev))
	return fmt.Sprintf("dsh-catalog-%s-%s", p.pluginVersion, hex.EncodeToString(sum[:])[:16])
}

func catalogInputFrom(catalog map[string]any) []proxysdk.InputDescriptor {
	raw, _ := catalog["input"].([]any)
	seen := make(map[string]bool)
	var out []proxysdk.InputDescriptor
	for _, entry := range raw {
		var t string
		switch v := entry.(type) {
		case string:
			t = v
		case map[string]any:
			t, _ = v["type"].(string)
		}
		if catalogInputTypes[t] && !seen[t] {
			seen[t] = true
			out = append(out, proxysdk.InputDescriptor{Type: t})
		}
	}
	if len(out) == 0 {
		return []proxysdk.InputDescriptor{{Type: "text"}}
	}
	return out
}

func (p *DshProxy) catalogOptionsFrom(
	catalog map[string]any,
	selectedModel string,
	selectedProvider string,
	caps map[string]int,
) ([]proxysdk.ConfigOption, error) {
	rawModels, _ := catalog["models"].([]any)
	models := make([]map[string]any, 0, len(rawModels))
	for _, rm := range rawModels {
		if m, ok := rm.(map[string]any); ok {
			models = append(models, m)
		}
	}
	rawProviders, _ := catalog["providers"].([]any)
	providers := make([]map[string]any, 0, len(rawProviders))
	for _, rp := range rawProviders {
		if m, ok := rp.(map[string]any); ok {
			providers = append(providers, m)
		}
	}
	defaults, _ := catalog["defaultSelection"].(map[string]any)
	base := defaultConfigOptions()

	providerIdx := findOptionIndex(base, "provider")
	if providerIdx >= 0 && len(providers) > 0 {
		choices := make([]proxysdk.ConfigChoice, 0, len(providers))
		for _, prov := range providers {
			pid := strOf(prov["id"])
			hasModel := false
			for _, m := range models {
				if strOf(m["provider"]) == pid {
					hasModel = true
					break
				}
			}
			if !hasModel {
				continue
			}
			label := firstNonEmpty(strOf(prov["label"]), strOf(prov["name"]), pid)
			choices = append(choices, proxysdk.ConfigChoice{Value: pid, DisplayName: label})
		}
		if len(choices) == 0 {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeAuthRequired),
				Message:    noProviderMessage(p.dshHome),
			}
		}
		if selectedProvider != "" && !choicesContain(choices, selectedProvider) {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf("Provider %s was not advertised.", selectedProvider),
			}
		}
		cand := selectedProvider
		if cand == "" {
			if dp, ok := defaults["provider"].(string); ok && dp != "" {
				cand = dp
			}
		}
		if cand == "" || !choicesContain(choices, cand) {
			cand = strOf(choices[0].Value)
		}
		base[providerIdx].Choices = choices
		base[providerIdx].DefaultValue = cand
	}

	effectiveProvider := selectedProvider
	if providerIdx >= 0 {
		if dv := strOf(base[providerIdx].DefaultValue); dv != "" {
			effectiveProvider = dv
		}
	}
	visibleModels := make([]map[string]any, 0, len(models))
	for _, m := range models {
		if strOf(m["provider"]) == effectiveProvider {
			visibleModels = append(visibleModels, m)
		}
	}
	if len(visibleModels) > 0 {
		if modelIdx := findOptionIndex(base, "model"); modelIdx >= 0 {
			var defaultModel string
			if selectedModel != "" {
				for _, m := range visibleModels {
					if strOf(m["id"]) == selectedModel {
						defaultModel = selectedModel
						break
					}
				}
			}
			if defaultModel == "" && strOf(defaults["provider"]) == effectiveProvider {
				if dm, ok := defaults["model"].(string); ok && dm != "" {
					for _, m := range visibleModels {
						if strOf(m["id"]) == dm {
							defaultModel = dm
							break
						}
					}
				}
			}
			if defaultModel == "" {
				defaultModel = strOf(visibleModels[0]["id"])
			}
			choices := make([]proxysdk.ConfigChoice, 0, len(visibleModels))
			for _, m := range visibleModels {
				mid := strOf(m["id"])
				label := firstNonEmpty(strOf(m["label"]), mid)
				choices = append(choices, proxysdk.ConfigChoice{Value: mid, DisplayName: label})
			}
			base[modelIdx].Choices = choices
			base[modelIdx].DefaultValue = defaultModel
		}
	}

	effectiveModel := ""
	if modelIdx := findOptionIndex(base, "model"); modelIdx >= 0 {
		effectiveModel = strOf(base[modelIdx].DefaultValue)
	}
	var currentModel map[string]any
	for _, m := range visibleModels {
		if strOf(m["id"]) == effectiveModel {
			currentModel = m
			break
		}
	}
	if currentModel == nil && len(visibleModels) > 0 {
		currentModel = visibleModels[0]
	}

	reasoning, _ := currentModel["reasoning"].(map[string]any)
	rawEfforts, _ := reasoning["efforts"].([]any)
	if len(rawEfforts) > 0 {
		if effortIdx := findOptionIndex(base, "effort"); effortIdx >= 0 {
			choices := make([]proxysdk.ConfigChoice, 0, len(rawEfforts))
			for _, re := range rawEfforts {
				em, _ := re.(map[string]any)
				if em == nil {
					continue
				}
				eid := strOf(em["id"])
				label := firstNonEmpty(strOf(em["label"]), strOf(em["name"]), eid)
				desc, _ := em["description"].(string)
				choices = append(choices, proxysdk.ConfigChoice{Value: eid, DisplayName: label, Description: desc})
			}
			configuredEffort, _ := reasoning["defaultEffort"].(string)
			defEffort := configuredEffort
			if defEffort == "" || !choicesContain(choices, defEffort) {
				if len(choices) > 0 {
					defEffort = strOf(choices[0].Value)
				}
			}
			base[effortIdx].Choices = choices
			base[effortIdx].DefaultValue = defEffort
		}
	} else {
		if effortIdx := findOptionIndex(base, "effort"); effortIdx >= 0 {
			base = append(base[:effortIdx], base[effortIdx+1:]...)
		}
	}

	rawPerms, _ := catalog["permissionPresets"].([]any)
	permChoices := make([]proxysdk.ConfigChoice, 0, len(rawPerms))
	for _, rp := range rawPerms {
		var id, label, desc string
		if pm, ok := rp.(map[string]any); ok {
			if pm["approvalPolicy"] == "ask" && caps[proxysdk.CapInteraction] == 0 {
				continue
			}
			id = strOf(pm["id"])
			label = firstNonEmpty(strOf(pm["label"]), strOf(pm["name"]), id)
			desc, _ = pm["description"].(string)
		} else {
			id = strOf(rp)
			label = id
		}
		permChoices = append(permChoices, proxysdk.ConfigChoice{Value: id, DisplayName: label, Description: desc})
	}
	if defPerm, ok := catalog["defaultPermissionPreset"].(string); ok && defPerm != "" && choicesContain(permChoices, defPerm) {
		base = append(base, proxysdk.ConfigOption{
			ID:           "permission_preset",
			DisplayName:  "Permission",
			Description:  "DSH sandbox and approval behavior for the next turn.",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: defPerm,
			Choices:      permChoices,
		})
	}

	rawPresets, _ := catalog["agentPresets"].([]any)
	presetChoices := make([]proxysdk.ConfigChoice, 0, len(rawPresets))
	for _, rp := range rawPresets {
		var id, label, desc string
		if pm, ok := rp.(map[string]any); ok {
			if broken, ok2 := pm["broken"].(string); ok2 && broken != "" {
				continue
			}
			id = strOf(pm["id"])
			label = firstNonEmpty(strOf(pm["label"]), strOf(pm["name"]), id)
			desc, _ = pm["description"].(string)
		} else {
			id = strOf(rp)
			label = id
		}
		presetChoices = append(presetChoices, proxysdk.ConfigChoice{Value: id, DisplayName: label, Description: desc})
	}
	if len(presetChoices) > 0 {
		defPreset, _ := catalog["defaultAgentPreset"].(string)
		if defPreset == "" || !choicesContain(presetChoices, defPreset) {
			defPreset = strOf(presetChoices[0].Value)
		}
		presetOpt := proxysdk.ConfigOption{
			ID:           "agent_preset",
			DisplayName:  "Agent preset",
			Description:  "DSH capability composition fixed when the Session is created.",
			Binding:      "session",
			Control:      "select",
			Required:     false,
			DefaultValue: defPreset,
			Choices:      presetChoices,
		}
		base = append([]proxysdk.ConfigOption{presetOpt}, base...)
	}

	return base, nil
}

func (p *DshProxy) catalogList(ctx context.Context) (any, error) {
	native, err := p.bridge.Request(ctx, "catalog.list", map[string]any{}, 0)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	caps := cloneCaps(p.capabilities)
	p.mu.Unlock()
	opts, err := p.catalogOptionsFrom(native, "", "", caps)
	if err != nil {
		return nil, err
	}
	rev := p.catalogRevisionFrom(native)
	input := catalogInputFrom(native)

	p.mu.Lock()
	p.catalogState = catalogState{catalogRevision: rev, configOptions: opts}
	p.catalogInput = input
	p.mu.Unlock()

	return p.buildCatalogResult(opts, rev, input, caps), nil
}

func (p *DshProxy) buildCatalogResult(
	opts []proxysdk.ConfigOption,
	rev string,
	input []proxysdk.InputDescriptor,
	caps map[string]int,
) proxysdk.CatalogResult {
	spec := &proxysdk.SpecialCatalogs{Model: "model"}
	if findOptionIndex(opts, "effort") >= 0 {
		spec.Thinking = "effort"
	}
	if findOptionIndex(opts, "permission_preset") >= 0 {
		spec.ApprovalMode = "permission_preset"
	}
	sidechatSupported := caps[proxysdk.CapSidechat] > 0
	forkSupported := caps[proxysdk.CapSessionFork] > 0
	atTurnSupported := caps[proxysdk.CapSessionForkAtTurn] > 0

	actions := []proxysdk.CatalogActionDescriptor{
		{ID: "sidechat.create", Supported: sidechatSupported},
		{ID: "session.fork", Supported: forkSupported},
		{ID: "session.fork.atTurn", Supported: atTurnSupported},
	}
	if !sidechatSupported {
		actions[0].Reason = "Requires the native fork surface."
	}
	if !atTurnSupported {
		actions[2].Reason = "Requires the native fork boundary."
	}
	return proxysdk.CatalogResult{
		CatalogRevision: rev,
		Input:           input,
		ConfigOptions:   opts,
		SpecialCatalogs: spec,
		Actions:         actions,
		SlashCommands:   []proxysdk.SlashCommand{},
	}
}

func (p *DshProxy) catalogResolve(ctx context.Context, params map[string]any) (any, error) {
	sessionCfg := asConfigMap(params["sessionConfig"])
	turnCfg := asConfigMap(params["turnConfig"])
	bridgeResolved, err := p.bridge.Request(ctx, "catalog.resolve", params, 0)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	caps := cloneCaps(p.capabilities)
	p.mu.Unlock()

	selModel, _ := turnCfg["model"].(string)
	selProvider, _ := turnCfg["provider"].(string)
	opts, err := p.catalogOptionsFrom(bridgeResolved, selModel, selProvider, caps)
	if err != nil {
		return nil, err
	}
	rev := p.catalogRevisionFrom(bridgeResolved)
	resolvedSess, err := resolveConfigValues(opts, "session", sessionCfg, false)
	if err != nil {
		return nil, err
	}
	resolvedTurn, err := resolveConfigValues(opts, "turn", turnCfg, true)
	if err != nil {
		return nil, err
	}
	input := catalogInputFrom(bridgeResolved)
	p.mu.Lock()
	p.catalogInput = input
	p.mu.Unlock()

	base := p.buildCatalogResult(opts, rev, input, caps)
	return proxysdk.CatalogResolveResult{
		CatalogResult: base,
		ResolvedDefaults: proxysdk.ResolvedDefaults{
			SessionConfig: resolvedSess,
			TurnConfig:    resolvedTurn,
		},
	}, nil
}

func resolveConfigValues(
	opts []proxysdk.ConfigOption,
	binding string,
	values proxysdk.ConfigMap,
	allowDependentFallback bool,
) (proxysdk.ConfigMap, error) {
	for k := range values {
		found := false
		for _, opt := range opts {
			if opt.ID == k && opt.Binding == binding {
				found = true
				break
			}
		}
		if !found {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf("Unknown %s-bound config option %s.", binding, k),
			}
		}
	}
	resolved := proxysdk.ConfigMap{}
	for _, opt := range opts {
		if opt.Binding != binding {
			continue
		}
		provided, hasProvided := values[opt.ID]
		valid := hasProvided && optionValueValid(opt, provided)
		if hasProvided && !valid {
			depFallback := allowDependentFallback && (opt.ID == "model" || opt.ID == "effort")
			if !depFallback {
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainConfigValueInvalid),
					Message:    fmt.Sprintf("Option %s value was not advertised.", opt.ID),
				}
			}
		}
		val := opt.DefaultValue
		if valid {
			val = provided
		}
		if val != nil && val != "" {
			resolved[opt.ID] = val
		} else if opt.Required {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigRequired),
				Message:    fmt.Sprintf("Config option %s is required.", opt.ID),
			}
		}
	}
	return resolved, nil
}

func (p *DshProxy) accountQuotaRead(ctx context.Context, params map[string]any) (any, error) {
	nonce, _ := params["identityNonce"].(string)
	if !quotaNonceRe.MatchString(nonce) {
		return nil, &ServiceError{
			DomainCode: "INVALID_PARAMS",
			Message:    "identityNonce must be 64 lowercase hex characters.",
		}
	}
	req := map[string]any{
		"identityNonce": nonce,
		"model":         params["model"],
		"provider":      params["provider"],
	}
	res, err := p.bridge.Request(ctx, "account.quota.read", req, 0)
	if err != nil {
		return nil, err
	}
	if !validateOfficialQuotaResult(res) {
		inv := "invalid_response"
		return proxysdk.QuotaReadResult{
			Status:       "error",
			AuthRevision: nil,
			Error:        &inv,
			Windows:      []proxysdk.QuotaWindow{},
			Balances:     []proxysdk.QuotaBalance{},
		}, nil
	}
	return res, nil
}

const maxJSSafeInt int64 = 9007199254740991 // Number.MAX_SAFE_INTEGER (2^53 - 1)

// isValidQuotaText mirrors @gian/proxy-protocol official-quota.ts:
// `z.string().max(256).regex(/^[^\u0000-\u001f\u007f]*$/u)`.
// Shipping Zod v4 ($ZodCheckMaxLength) measures string max length in Unicode
// code points (util.codePointLength), which equals utf8.RuneCountInString.
func isValidQuotaText(v any) bool {
	s, ok := v.(string)
	return ok && utf8.RuneCountInString(s) <= 256 && !quotaControlRe.MatchString(s)
}

func safeInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		v64 := int64(n)
		return v64, v64 >= -maxJSSafeInt && v64 <= maxJSSafeInt
	case int64:
		return n, n >= -maxJSSafeInt && n <= maxJSSafeInt
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		if n < -float64(maxJSSafeInt) || n > float64(maxJSSafeInt) {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

func isNonNegSafeInt(v any) bool {
	n, ok := safeInt64(v)
	return ok && n >= 0
}

func isPosSafeInt(v any) bool {
	n, ok := safeInt64(v)
	return ok && n > 0
}

func boundUTF8(s string, maxBytes int) string {
	redacted := proxysdk.RedactSensitiveText(s)
	if len(redacted) <= maxBytes {
		return redacted
	}
	if maxBytes <= 0 {
		return ""
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return proxysdk.TruncateUTF8Bytes(redacted, maxBytes)
	}
	return proxysdk.TruncateUTF8Bytes(redacted, maxBytes-len(ellipsis)) + ellipsis
}

func isBoundedString(v any, maxBytes int) bool {
	s, ok := v.(string)
	return ok && len(s) <= maxBytes
}

func validateOfficialQuotaResult(res map[string]any) bool {
	if res == nil {
		return false
	}
	for k := range res {
		switch k {
		case "source", "status", "authRevision", "error", "windows", "balances":
		default:
			return false
		}
	}
	status, _ := res["status"].(string)
	if !validQuotaStatus[status] {
		return false
	}
	var source string
	if rawSrc, exists := res["source"]; exists {
		s, ok := rawSrc.(string)
		if !ok || s != "cli" {
			return false
		}
		source = s
	}
	authRevVal, hasAuthRev := res["authRevision"]
	if !hasAuthRev {
		return false
	}
	var authRevStr string
	if authRevVal != nil {
		s, ok := authRevVal.(string)
		if !ok || !quotaNonceRe.MatchString(s) {
			return false
		}
		authRevStr = s
	}
	errVal, hasErr := res["error"]
	if !hasErr {
		return false
	}
	if errVal != nil {
		s, ok := errVal.(string)
		if !ok || !validQuotaErrors[s] {
			return false
		}
	}
	windows, ok := res["windows"].([]any)
	if !ok || len(windows) > 64 {
		return false
	}
	for _, rw := range windows {
		w, ok := rw.(map[string]any)
		if !ok || w == nil {
			return false
		}
		for k := range w {
			switch k {
			case "id", "label", "usedRatio", "resetAt", "windowDurationMinutes":
			default:
				return false
			}
		}
		if !isValidQuotaText(w["id"]) || !isValidQuotaText(w["label"]) {
			return false
		}
		ur, hasUR := w["usedRatio"]
		if !hasUR {
			return false
		}
		if ur != nil {
			f, ok := ur.(float64)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1 {
				return false
			}
		}
		ra, hasRA := w["resetAt"]
		if !hasRA || (ra != nil && !isNonNegSafeInt(ra)) {
			return false
		}
		wd, hasWD := w["windowDurationMinutes"]
		if !hasWD || (wd != nil && !isNonNegSafeInt(wd)) {
			return false
		}
	}
	balances, ok := res["balances"].([]any)
	if !ok || len(balances) > 16 {
		return false
	}
	for _, rb := range balances {
		b, ok := rb.(map[string]any)
		if !ok || b == nil {
			return false
		}
		for k := range b {
			switch k {
			case "currency", "total", "granted", "toppedUp":
			default:
				return false
			}
		}
		cur, _ := b["currency"].(string)
		tot, _ := b["total"].(string)
		if !quotaCurrencyRe.MatchString(cur) || !quotaDecimalRe.MatchString(tot) {
			return false
		}
		gr, hasGR := b["granted"]
		if !hasGR {
			return false
		}
		if gr != nil {
			gs, ok := gr.(string)
			if !ok || !quotaDecimalRe.MatchString(gs) {
				return false
			}
		}
		tu, hasTU := b["toppedUp"]
		if !hasTU {
			return false
		}
		if tu != nil {
			ts, ok := tu.(string)
			if !ok || !quotaDecimalRe.MatchString(ts) {
				return false
			}
		}
	}
	if source == "cli" && authRevStr != "" {
		return false
	}
	hasData := len(windows)+len(balances) > 0
	if status == "ready" {
		return (authRevStr != "" || source == "cli") && hasData && errVal == nil
	}
	if hasData {
		return false
	}
	if status == "error" {
		return errVal != nil
	}
	return errVal == nil
}

func isValidISO8601(v any) bool {
	s, ok := v.(string)
	if !ok || s == "" {
		return false
	}
	m := strictISO8601Re.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	if m[5] != "" {
		hh, errH := strconv.Atoi(m[6])
		mm, errM := strconv.Atoi(m[7])
		if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
			return false
		}
	}
	// Preserve arbitrary fractional digit counts (matching Zod v4 z.iso.datetime)
	// while validating exact Gregorian calendar date/time via time.RFC3339Nano.
	frac := m[3]
	if len(frac) > 9 {
		frac = frac[:9]
	}
	normalized := m[1] + "T" + m[2]
	if frac != "" {
		normalized += "." + frac
	}
	normalized += strings.ToUpper(m[4])
	_, err := time.Parse(time.RFC3339Nano, normalized)
	return err == nil
}

func validateCustomizationDiagnostics(v any, maxItems int) bool {
	arr, ok := v.([]any)
	if !ok || len(arr) > maxItems {
		return false
	}
	for _, rd := range arr {
		dm, ok := rd.(map[string]any)
		if !ok || dm == nil || len(dm) != 2 {
			return false
		}
		code, _ := dm["code"].(string)
		msg, ok := dm["message"].(string)
		if !validDiagCodes[code] || !ok || len(msg) > 4096 {
			return false
		}
	}
	return true
}

func validateCustomizationListResult(expectedKind string, res map[string]any) bool {
	if res == nil {
		return false
	}
	for k := range res {
		switch k {
		case "kind", "status", "completeness", "observedAt", "items", "truncated", "diagnostics":
		default:
			return false
		}
	}
	if k, _ := res["kind"].(string); k != expectedKind {
		return false
	}
	status, _ := res["status"].(string)
	comp, _ := res["completeness"].(string)
	if !validCustListStat[status] || !validCustComplete[comp] {
		return false
	}
	if !isValidISO8601(res["observedAt"]) {
		return false
	}
	trunc, ok := res["truncated"].(bool)
	if !ok {
		return false
	}
	if !validateCustomizationDiagnostics(res["diagnostics"], 50) {
		return false
	}
	items, ok := res["items"].([]any)
	if !ok || len(items) > 500 {
		return false
	}
	if status != "ok" && (len(items) > 0 || comp != "none") {
		return false
	}
	if status == "ok" && comp == "none" {
		return false
	}
	if trunc && !(status == "ok" && comp == "partial") {
		return false
	}
	seenIDs := make(map[string]bool, len(items))
	for _, ri := range items {
		im, ok := ri.(map[string]any)
		if !ok || im == nil {
			return false
		}
		id, _ := im["id"].(string)
		ik, _ := im["kind"].(string)
		name, ok := im["name"].(string)
		act, _ := im["activation"].(string)
		if !customItemIDRe.MatchString(id) || seenIDs[id] || ik != expectedKind || !ok || len(name) > 256 || !validCustAct[act] {
			return false
		}
		for k := range im {
			switch k {
			case "id", "kind", "name", "description", "nativeType", "nativeStatus", "activation", "scope", "origin", "discovery", "warnings", expectedKind:
			default:
				return false
			}
		}
		if v, exists := im["description"]; exists && !isBoundedString(v, 4096) {
			return false
		}
		if v, exists := im["nativeType"]; exists && !isBoundedString(v, 256) {
			return false
		}
		if v, exists := im["nativeStatus"]; exists && !isBoundedString(v, 256) {
			return false
		}
		seenIDs[id] = true
		scope, _ := im["scope"].(map[string]any)
		origin, _ := im["origin"].(map[string]any)
		disc, _ := im["discovery"].(map[string]any)
		if scope == nil || !validCustScope[strOf(scope["level"])] {
			return false
		}
		for k, v := range scope {
			switch k {
			case "level":
			case "root":
				if !isBoundedString(v, 4096) {
					return false
				}
			case "native":
				if !isBoundedString(v, 256) {
					return false
				}
			default:
				return false
			}
		}
		if origin == nil || !validCustOrigin[strOf(origin["kind"])] {
			return false
		}
		for k, v := range origin {
			switch k {
			case "kind":
			case "path":
				if !isBoundedString(v, 4096) {
					return false
				}
			case "label":
				if !isBoundedString(v, 256) {
					return false
				}
			default:
				return false
			}
		}
		if disc == nil || len(disc) != 1 || !validCustDisc[strOf(disc["method"])] {
			return false
		}
		if w, exists := im["warnings"]; exists && !validateCustomizationDiagnostics(w, 20) {
			return false
		}
		switch expectedKind {
		case "skill":
			sk, ok := im["skill"].(map[string]any)
			if !ok || sk == nil || !validSkillFormats[strOf(sk["format"])] {
				return false
			}
			for k, v := range sk {
				switch k {
				case "format":
				case "entryPath":
					if !isBoundedString(v, 4096) {
						return false
					}
				case "invocation":
					if !isBoundedString(v, 256) {
						return false
					}
				case "userInvocable", "modelInvocable":
					if v != nil && !isBool(v) {
						return false
					}
				default:
					return false
				}
			}
			if _, exists := sk["userInvocable"]; !exists {
				return false
			}
			if _, exists := sk["modelInvocable"]; !exists {
				return false
			}
		case "mcp":
			mc, ok := im["mcp"].(map[string]any)
			if !ok || mc == nil || !validMCPTrans[strOf(mc["transport"])] {
				return false
			}
			for k, v := range mc {
				switch k {
				case "transport":
				case "targetSummary":
					if !isBoundedString(v, 4096) {
						return false
					}
				case "toolCount":
					if !isNonNegSafeInt(v) {
						return false
					}
				default:
					return false
				}
			}
		case "hook":
			hk, ok := im["hook"].(map[string]any)
			if !ok || hk == nil || !isBoundedString(hk["nativeEvent"], 256) || strOf(hk["nativeEvent"]) == "" {
				return false
			}
			for k, v := range hk {
				switch k {
				case "nativeEvent":
				case "matcher":
					if !isBoundedString(v, 256) {
						return false
					}
				case "handler":
				case "timeoutMs":
					if !isPosSafeInt(v) {
						return false
					}
				default:
					return false
				}
			}
			hd, ok := hk["handler"].(map[string]any)
			if !ok || hd == nil || len(hd) != 2 {
				return false
			}
			if !isBoundedString(hd["nativeType"], 256) || !isBoundedString(hd["targetSummary"], 4096) {
				return false
			}
		case "rule":
			rl, ok := im["rule"].(map[string]any)
			if !ok || rl == nil {
				return false
			}
			for k, v := range rl {
				switch k {
				case "appliesTo":
					if !isBoundedString(v, 4096) {
						return false
					}
				case "lineCount":
					if !isNonNegSafeInt(v) {
						return false
					}
				case "truncated":
					if !isBool(v) {
						return false
					}
				case "status":
					if !validRuleStatuses[strOf(v)] {
						return false
					}
				default:
					return false
				}
			}
			if _, exists := rl["truncated"]; !exists {
				return false
			}
			if !validRuleStatuses[strOf(rl["status"])] {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validateCustomizationDetailResult(expectedKind, expectedID string, res map[string]any) bool {
	if res == nil {
		return false
	}
	for k := range res {
		switch k {
		case "kind", "id", "status", "observedAt", "text", "truncated", "diagnostics":
		default:
			return false
		}
	}
	if strOf(res["kind"]) != expectedKind || strOf(res["id"]) != expectedID || !customItemIDRe.MatchString(expectedID) {
		return false
	}
	status := strOf(res["status"])
	if status != "ok" && status != "unavailable" {
		return false
	}
	if !isValidISO8601(res["observedAt"]) {
		return false
	}
	text, ok := res["text"].(string)
	if !ok || len(text) > 1024*1024 {
		return false
	}
	trunc, ok := res["truncated"].(bool)
	if !ok {
		return false
	}
	if status == "unavailable" && (trunc || text != "") {
		return false
	}
	if d, exists := res["diagnostics"]; exists && !validateCustomizationDiagnostics(d, 50) {
		return false
	}
	return true
}

func isBool(v any) bool {
	_, ok := v.(bool)
	return ok
}

func validateHostServices(raw any) ([]proxysdk.HostServiceDescriptor, error) {
	if raw == nil {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "hostServices must be an array."}
	}
	seen := make(map[string]bool, len(arr))
	out := make([]proxysdk.HostServiceDescriptor, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "hostServices contains an invalid or duplicate Streamable HTTP MCP descriptor."}
		}
		id, _ := m["id"].(string)
		proto, _ := m["protocol"].(string)
		tr, _ := m["transport"].(map[string]any)
		trType, _ := tr["type"].(string)
		trURL, _ := tr["url"].(string)
		parsedURL, uerr := url.Parse(trURL)
		if id == "" || seen[id] || proto != "mcp" || trType != "streamable-http" ||
			uerr != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
			return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "hostServices contains an invalid or duplicate Streamable HTTP MCP descriptor."}
		}
		headers := make(map[string]string)
		if rawHdrs, exists := tr["headers"]; exists && rawHdrs != nil {
			hm, ok := rawHdrs.(map[string]any)
			if !ok {
				return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "hostServices contains an invalid or duplicate Streamable HTTP MCP descriptor."}
			}
			for hk, hv := range hm {
				hs, ok := hv.(string)
				if hk == "" || !ok {
					return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "hostServices contains an invalid or duplicate Streamable HTTP MCP descriptor."}
				}
				headers[hk] = hs
			}
		}
		seen[id] = true
		desc := proxysdk.HostServiceDescriptor{
			ID:       id,
			Protocol: proto,
			Transport: proxysdk.HostServiceTransport{
				Type: trType,
				URL:  trURL,
			},
		}
		if len(headers) > 0 {
			desc.Transport.Headers = headers
		}
		out = append(out, desc)
	}
	return out, nil
}

func isTranslationMode(config proxysdk.ConfigMap, extensions json.RawMessage) bool {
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

func (p *DshProxy) sessionCreate(ctx context.Context, params map[string]any, extensions json.RawMessage) (any, error) {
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
	rawRoots, _ := ws["roots"].([]any)
	roots := make([]string, 0, len(rawRoots))
	for _, r := range rawRoots {
		roots = append(roots, strOf(r))
	}
	cfg := asConfigMap(params["config"])
	nativeMap, _ := params["nativeSession"].(map[string]any)
	nativeID, _ := nativeMap["id"].(string)
	history := "none"
	if nativeMap != nil && nativeMap["history"] == "replay" {
		history = "replay"
	}
	proof, _ := nativeMap["hostBindingProof"].(string)

	hostServices, err := validateHostServices(params["hostServices"])
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	caps := cloneCaps(p.capabilities)
	_, isSidechat := p.sidechats[sessionID]
	advertised := append([]proxysdk.ConfigOption(nil), p.catalogState.configOptions...)
	p.mu.Unlock()

	if isTranslationMode(cfg, extensions) {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "DeepSeek Harness proxy does not support gian.translation isolation mode."}
	}
	if len(hostServices) > 0 && caps[proxysdk.CapIntegrationMCPStreamable] == 0 {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "integration.mcp.streamableHttp is not declared."}
	}
	if isSidechat {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionNotFound), Message: fmt.Sprintf("Session %s is not attached.", sessionID)}
	}
	if nativeID != "" {
		binding := proxysdk.NativeSessionHostBinding{
			PluginID:        PluginID,
			SessionID:       sessionID,
			NativeSessionID: nativeID,
			CWD:             cwd,
		}
		if history != "none" || p.hostBindingKey == "" || proof == "" || !proxysdk.VerifyHostBinding(p.hostBindingKey, binding, proof) {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeUnavailable),
				Message:    "DSH native session attach requires a valid Host ownership proof.",
			}
		}
	}
	if err := validateConfigSnapshot(cfg, "session", advertised); err != nil {
		return nil, err
	}

	fpPayload := map[string]any{
		"sessionId":    sessionID,
		"workspace":    map[string]any{"cwd": cwd, "roots": roots},
		"config":       cfg,
		"hostServices": hostServices,
	}
	if profile == proxysdk.HostOnly {
		if _, ok := cfg["agent_preset"]; ok {
			return nil, proxysdk.ErrConfigValueInvalid("host_only cannot use custom agent presets.")
		}
		fpPayload["toolProfile"] = profile
	}
	createFp := sha256Canonical(fpPayload)
	alreadyAttached := p.service.HasOpenSession(sessionID)
	attached, err := p.service.Attach(AttachParams{
		SessionID:         sessionID,
		CWD:               cwd,
		Roots:             roots,
		SessionConfig:     cfg,
		NativeSessionID:   nativeID,
		ToolProfile:       profile,
		HostServices:      hostServices,
		CreateFingerprint: createFp,
	})
	if err != nil {
		return nil, err
	}
	if alreadyAttached {
		snap, serr := p.snapshot(attached.ID)
		if serr != nil {
			return nil, serr
		}
		return map[string]any{"session": snap}, nil
	}

	bridgeParams := map[string]any{
		"sessionId": attached.BridgeSessionID,
		"workspace": map[string]any{"cwd": cwd, "roots": roots},
		"config":    cfg,
	}
	if nativeID != "" {
		bridgeProof := proof
		if attached.BridgeSessionID != sessionID {
			bridgeProof = proxysdk.SignHostBinding(p.hostBindingKey, proxysdk.NativeSessionHostBinding{
				PluginID:        PluginID,
				SessionID:       attached.BridgeSessionID,
				NativeSessionID: nativeID,
				CWD:             cwd,
			})
		}
		bridgeParams["nativeSession"] = map[string]any{
			"id":               nativeID,
			"history":          "none",
			"hostBindingProof": bridgeProof,
		}
	}
	if len(hostServices) > 0 {
		bridgeParams["hostServices"] = hostServices
	}

	if profile == proxysdk.HostOnly {
		bridgeParams["toolProfile"] = profile
	}
	remote, berr := p.bridge.Request(ctx, "session.create", bridgeParams, 0)
	if berr != nil {
		p.service.DiscardAttachment(attached)
		return nil, berr
	}
	p.service.mu.Lock()
	if nid := nativeIDFromBridge(remote); nid != "" {
		attached.NativeSessionID = nid
	} else if attached.NativeSessionID == "" {
		attached.NativeSessionID = attached.ID
	}
	p.service.mu.Unlock()

	// Evict any stale fork metadata from a previous closed attachment that used the same Host sessionId.
	p.mu.Lock()
	delete(p.forkOrigins, sessionID)
	p.mu.Unlock()

	snap, err := p.snapshot(attached.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"session": snap}, nil
}

func (p *DshProxy) requireOrdinarySession(sessionID string) (*AttachedSession, error) {
	p.mu.Lock()
	_, isSide := p.sidechats[sessionID]
	p.mu.Unlock()
	if isSide {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionNotFound), Message: fmt.Sprintf("Session %s is not attached.", sessionID)}
	}
	return p.service.RequireSession(sessionID)
}

func (p *DshProxy) requireOrdinaryStream(sessionID, streamID string) (*AttachedSession, error) {
	sess, err := p.requireOrdinarySession(sessionID)
	if err != nil {
		return nil, err
	}
	p.service.mu.Lock()
	sid := sess.StreamID
	p.service.mu.Unlock()
	if sid != streamID {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionStale), Message: fmt.Sprintf("Stream %s is no longer active.", streamID)}
	}
	return sess, nil
}

func (p *DshProxy) sessionGet(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	sess, err := p.requireOrdinarySession(sessionID)
	if err != nil {
		return nil, err
	}
	_, _ = p.bridge.Request(ctx, "session.get", map[string]any{"sessionId": sess.BridgeSessionID}, 0)
	snap, err := p.snapshot(sess.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"session": snap}, nil
}

func (p *DshProxy) turnStart(ctx context.Context, params map[string]any) (any, error) {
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
	sess, err := p.service.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	input, _ := params["input"].([]any)
	cfg := asConfigMap(params["config"])
	turnFp := sha256Canonical(map[string]any{"input": input, "config": cfg})

	p.service.mu.Lock()
	if prevFp, exists := sess.AcceptedTurns[turnID]; exists {
		p.service.mu.Unlock()
		if prevFp != turnFp {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Turn %s was reused with different params.", turnID)}
		}
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
	}
	busy := sess.ActiveTurn != "" || len(sess.PendingGianTurns) > 0 || sess.State == "running"
	sessCfg := cloneConfigMap(sess.SessionConfig)
	p.service.mu.Unlock()

	if busy {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: fmt.Sprintf("Session %s already has an active turn.", sessionID)}
	}

	p.mu.Lock()
	catRev := p.catalogState.catalogRevision
	caps := cloneCaps(p.capabilities)
	p.mu.Unlock()

	if sess.ToolProfile == proxysdk.HostOnly {
		delete(cfg, "permission_preset")
	}
	resolvedCat, err := p.bridge.Request(ctx, "catalog.resolve", map[string]any{
		"catalogRevision": catRev,
		"sessionConfig":   sessCfg,
		"turnConfig":      cfg,
	}, 0)
	if err != nil {
		return nil, err
	}
	selModel, _ := cfg["model"].(string)
	selProvider, _ := cfg["provider"].(string)
	resolvedOpts, err := p.catalogOptionsFrom(resolvedCat, selModel, selProvider, caps)
	if err != nil {
		return nil, err
	}
	effectiveCfg, retiredModel, fallbackModel, err := retiredTurnConfig(cfg, resolvedOpts)
	if err != nil {
		return nil, err
	}
	if sess.ToolProfile == proxysdk.HostOnly {
		i := findOptionIndex(resolvedOpts, "permission_preset")
		if i < 0 || !choicesContain(resolvedOpts[i].Choices, "read-only") {
			return nil, proxysdk.ErrCapabilityNotSupported("DSH does not offer a read-only permission preset.")
		}
		if effectiveCfg == nil {
			effectiveCfg = proxysdk.ConfigMap{}
		}
		effectiveCfg["permission_preset"] = "read-only"
	}
	if err := validateConfigSnapshot(effectiveCfg, "turn", resolvedOpts); err != nil {
		return nil, err
	}

	p.service.mu.Lock()
	if sess.Closed || sess.Closing {
		p.service.mu.Unlock()
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionNotFound), Message: fmt.Sprintf("Session %s is not attached.", sessionID)}
	}
	sess.AcceptedTurns[turnID] = turnFp
	if retiredModel != "" && fallbackModel != "" {
		sess.PendingModelReselect = &PendingModelReselect{
			TurnID:        turnID,
			RetiredModel:  retiredModel,
			FallbackModel: fallbackModel,
		}
	}
	sess.Sequence++
	seq := sess.Sequence
	now := NowISO()
	sess.State = "running"
	sess.UpdatedAt = now
	sess.PendingGianTurns = append(sess.PendingGianTurns, turnID)
	p.service.mu.Unlock()

	p.emit(proxysdk.NotifySessionUpdated, map[string]any{
		"eventId":   HashID([]any{"session-updated", sess.ID, seq}),
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"sequence":  seq,
		"emittedAt": now,
		"data":      map[string]any{"state": "running", "updatedAt": now},
	})

	_, berr := p.bridge.Request(ctx, "turn.start", map[string]any{
		"sessionId": sess.BridgeSessionID,
		"turnId":    turnID,
		"input":     coerceInput(input),
		"config":    effectiveCfg,
	}, 0)
	if berr != nil {
		p.service.mu.Lock()
		alreadyTerminal := false
		if ts := sess.TurnState[turnID]; ts != nil && ts.Terminal {
			alreadyTerminal = true
		}
		if alreadyTerminal {
			p.service.mu.Unlock()
			return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
		}
		if sess.PendingModelReselect != nil && sess.PendingModelReselect.TurnID == turnID {
			sess.PendingModelReselect = nil
		}
		delete(sess.AcceptedTurns, turnID)
		if sess.PendingInterrupted != nil {
			delete(sess.PendingInterrupted, turnID)
		}
		for i := len(sess.PendingGianTurns) - 1; i >= 0; i-- {
			if sess.PendingGianTurns[i] == turnID {
				sess.PendingGianTurns = append(sess.PendingGianTurns[:i], sess.PendingGianTurns[i+1:]...)
				break
			}
		}
		if sess.Closed || sess.Closing {
			p.service.mu.Unlock()
			return nil, berr
		}
		sess.State = "idle"
		idleNow := NowISO()
		sess.UpdatedAt = idleNow
		sess.Sequence++
		idleSeq := sess.Sequence
		p.service.mu.Unlock()

		p.emit(proxysdk.NotifySessionUpdated, map[string]any{
			"eventId":   HashID([]any{"session-updated", sess.ID, idleSeq}),
			"sessionId": sess.ID,
			"streamId":  sess.StreamID,
			"sequence":  idleSeq,
			"emittedAt": idleNow,
			"data":      map[string]any{"state": "idle", "updatedAt": idleNow},
		})
		return nil, berr
	}

	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
}

func (p *DshProxy) turnInterrupt(ctx context.Context, params map[string]any) (any, error) {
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
	sess, err := p.service.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	intTok, err := p.service.BeginInterruptAttempt(sessionID, turnID)
	if err != nil {
		return nil, err
	}
	if _, err := p.bridge.Request(ctx, "turn.interrupt", map[string]any{
		"sessionId": sess.BridgeSessionID,
		"turnId":    turnID,
	}, 0); err != nil {
		p.service.FailInterruptAttempt(sessionID, turnID, intTok)
		return nil, err
	}
	p.service.ConfirmInterruptAttempt(sessionID, turnID, intTok)
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
}

func (p *DshProxy) turnSteer(ctx context.Context, params map[string]any) (any, error) {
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
	sess, err := p.service.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	p.service.mu.Lock()
	activeTurn := sess.ActiveTurn
	p.service.mu.Unlock()
	if activeTurn != turnID {
		msg := fmt.Sprintf("Turn %s is not the active turn of session %s.", turnID, sessionID)
		if activeTurn == "" {
			msg = fmt.Sprintf("Session %s has no active turn to steer.", sessionID)
		}
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainTurnNotFound), Message: msg}
	}
	input, _ := params["input"].([]any)
	fp := sha256Canonical(map[string]any{"input": input})
	key := sessionID + ":" + turnID

	p.mu.Lock()
	if p.steerFingerprints[key] == fp {
		p.mu.Unlock()
		return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
	}
	p.mu.Unlock()

	if _, err := p.bridge.Request(ctx, "turn.steer", map[string]any{
		"sessionId": sess.BridgeSessionID,
		"turnId":    turnID,
		"input":     coerceInput(input),
	}, 0); err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.steerFingerprints[key] = fp
	p.mu.Unlock()
	return proxysdk.AcceptedTurnResult{Accepted: true, TurnID: turnID}, nil
}

// The bridge reader must remain free to receive the response to our decision.
func (p *DshProxy) handleHostOnlyInteraction(params map[string]any) bool {
	id, _ := params["sessionId"].(string)
	p.service.mu.Lock()
	s := p.service.sessionsByBridgeID[id]
	if s == nil || s.ToolProfile != proxysdk.HostOnly {
		p.service.mu.Unlock()
		return false
	}
	native, ok := asInt(params["turn"])
	turn := p.service.turnForNativeLocked(s, native)
	active := ok && !s.Closed && !s.Closing && turn != nil && !turn.Terminal && s.ActiveTurn == turn.GianTurnID
	p.service.mu.Unlock()
	action := "reject"
	if active && params["kind"] == "approval" && params["toolCall"] == nil {
		for _, svc := range s.HostServices {
			// Cordis constructs this exact title from request.toolName. Do not
			// infer identity from a reason, input, partial match or conflicting toolCall.
			title, _ := params["title"].(string)
			name, formatted := strings.CutPrefix(title, "Approve ")
			if formatted && len(svc.ID) <= 32 && proxysdk.HostMCPName(name, svc.ID) {
				actions, _ := params["actions"].([]any)
				for _, raw := range actions {
					opt, _ := raw.(map[string]any)
					if opt["id"] == "allow-once" {
						action = "allow-once"
					}
				}
			}
		}
	}
	interaction, _ := params["interactionId"].(string)
	if interaction != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = p.bridge.Request(ctx, "interaction.respond", map[string]any{"sessionId": id, "interactionId": interaction, "actionId": action, "values": map[string]any{}}, 0)
		}()
	}
	return true
}

func (p *DshProxy) interactionRespond(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	if _, err := requireStringField(params, "turnId"); err != nil {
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
	responseID, err := requireStringField(params, "responseId")
	if err != nil {
		return nil, err
	}
	values, _ := params["values"].(map[string]any)
	if values == nil {
		values = map[string]any{}
	}
	sess, err := p.service.RequireStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}

	fp := sha256Canonical(map[string]any{"actionId": actionID, "values": values})
	if sess.ToolProfile == proxysdk.HostOnly {
		return nil, proxysdk.ErrCapabilityNotSupported("host_only decisions cannot be overridden.")
	}
	respKey := sessionID + "\x00" + responseID
	p.mu.Lock()
	if prev, exists := p.interactionResponses[respKey]; exists {
		p.mu.Unlock()
		if prev.interactionID != interactionID || prev.actionID != actionID || prev.fingerprint != fp {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Response id %s was already used with a different answer.", responseID),
			}
		}
		return proxysdk.InteractionRespondResult{
			Accepted:      true,
			InteractionID: interactionID,
			ResponseID:    responseID,
		}, nil
	}
	p.mu.Unlock()

	bridgeRes, err := p.bridge.Request(ctx, "interaction.respond", map[string]any{
		"sessionId":     sess.BridgeSessionID,
		"interactionId": interactionID,
		"actionId":      actionID,
		"values":        values,
	}, 0)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.interactionResponses[respKey] = interactionRespEntry{
		interactionID: interactionID,
		actionID:      actionID,
		fingerprint:   fp,
	}
	p.mu.Unlock()

	out := map[string]any{
		"accepted":      true,
		"interactionId": interactionID,
		"responseId":    responseID,
	}
	for k, v := range bridgeRes {
		out[k] = v
	}
	return out, nil
}

func (p *DshProxy) sessionFork(ctx context.Context, params map[string]any, extensions json.RawMessage) (any, error) {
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
	source, err := p.requireOrdinaryStream(sourceSessionID, sourceStreamID)
	if err != nil {
		return nil, err
	}
	if source.ToolProfile == proxysdk.HostOnly {
		return nil, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	hostServices, err := validateHostServices(params["hostServices"])
	if err != nil {
		return nil, err
	}
	if isTranslationMode(nil, extensions) {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: "DeepSeek Harness proxy does not support gian.translation isolation mode."}
	}
	p.mu.Lock()
	caps := cloneCaps(p.capabilities)
	_, targetIsSidechat := p.sidechats[newSessionID]
	existingFork, hasExistingFork := p.forkOrigins[newSessionID]
	p.mu.Unlock()
	if len(hostServices) > 0 && caps[proxysdk.CapIntegrationMCPStreamable] == 0 {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "integration.mcp.streamableHttp is not declared."}
	}
	if targetIsSidechat {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Session %s already exists as a Side Chat.", newSessionID)}
	}
	anchor, _ := params["anchor"].(map[string]any)
	forkReqFp := sha256Canonical(map[string]any{
		"sourceSessionId": sourceSessionID,
		"sourceStreamId":  sourceStreamID,
		"sessionId":       newSessionID,
		"anchor":          anchor,
		"hostServices":    hostServices,
	})
	if openTarget := p.service.GetOpenSession(newSessionID); openTarget != nil {
		p.service.mu.Lock()
		targetGen := openTarget.AttachmentGen
		targetStream := openTarget.StreamID
		targetNative := openTarget.NativeSessionID
		p.service.mu.Unlock()
		if hasExistingFork &&
			existingFork.fingerprint == forkReqFp &&
			existingFork.attachmentGen == targetGen &&
			existingFork.streamID == targetStream &&
			existingFork.nativeSessionID == targetNative {
			snap, serr := p.snapshot(newSessionID)
			if serr != nil {
				return nil, serr
			}
			return map[string]any{
				"session": snap,
				"origin":  existingFork.origin,
			}, nil
		}
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Session %s already exists.", newSessionID)}
	}
	p.service.mu.Lock()
	sourceNativeID := source.NativeSessionID
	if sourceNativeID == "" {
		sourceNativeID = sourceSessionID
	}
	latestTurn := latestCompletedTurnLocked(source)
	sourceCWD := source.CWD
	sourceRoots := append([]string(nil), source.Roots...)
	sourceCfg := cloneConfigMap(source.SessionConfig)
	p.service.mu.Unlock()

	var bridgeAnchor map[string]any
	var anchorTurnID, anchorSourceTurnID string
	switch anchor["type"] {
	case "head":
		if latestTurn == nil {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainForkBoundaryUnavailable),
				Message:    "A head fork requires at least one completed native turn to anchor on.",
			}
		}
		bridgeAnchor = map[string]any{"kind": "head"}
		anchorTurnID = latestTurn.turnID
		anchorSourceTurnID = latestTurn.sourceTurnID
	case "turn":
		tid, _ := anchor["turnId"].(string)
		stid, _ := anchor["sourceTurnId"].(string)
		nt, ok := nativeTurnFromSourceID(stid, sourceNativeID)
		if tid == "" || !ok {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainForkBoundaryUnavailable),
				Message:    fmt.Sprintf("Anchor sourceTurnId %s does not resolve to a native turn of session %s.", stid, sourceSessionID),
			}
		}
		bridgeAnchor = map[string]any{"kind": "turn", "nativeTurn": nt}
		anchorTurnID = tid
		anchorSourceTurnID = stid
	default:
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: `params.anchor.type must be "head" or "turn".`}
	}

	hostResTok, err := p.service.ReserveHostSessionID(newSessionID)
	if err != nil {
		return nil, err
	}
	childBridgeID := p.service.ReserveBridgeSessionID()
	bridgeParams := map[string]any{
		"sessionId":    source.BridgeSessionID,
		"newSessionId": childBridgeID,
		"anchor":       bridgeAnchor,
	}
	if len(hostServices) > 0 {
		bridgeParams["hostServices"] = hostServices
	}
	forked, err := p.bridge.Request(ctx, "session.fork", bridgeParams, 0)
	if err != nil {
		p.service.ReleaseBridgeSessionID(childBridgeID)
		p.service.ReleaseHostSessionID(newSessionID, hostResTok)
		return nil, err
	}
	remoteSess, _ := forked["session"].(map[string]any)
	nativeID, _ := remoteSess["nativeId"].(string)
	cwd := firstNonEmpty(strOf(remoteSess["cwd"]), sourceCWD)
	roots := sourceRoots
	if rawRoots, ok := remoteSess["roots"].([]any); ok {
		roots = make([]string, 0, len(rawRoots))
		for _, r := range rawRoots {
			roots = append(roots, strOf(r))
		}
	}
	createdAt := firstNonEmpty(strOf(remoteSess["createdAt"]), NowISO())

	attached, err := p.service.Attach(AttachParams{
		SessionID:        newSessionID,
		BridgeSessionID:  childBridgeID,
		ReservationToken: hostResTok,
		CWD:              cwd,
		Roots:            roots,
		SessionConfig:    sourceCfg,
		NativeSessionID:  nativeID,
		CreateFingerprint: sha256Canonical(map[string]any{
			"forkOf":       sourceSessionID,
			"newSessionId": newSessionID,
			"anchor":       bridgeAnchor,
		}),
	})
	if err != nil {
		p.closeOrphanBridgeSession(ctx, childBridgeID)
		p.service.ReleaseBridgeSessionID(childBridgeID)
		p.service.ReleaseHostSessionID(newSessionID, hostResTok)
		return nil, err
	}
	p.service.mu.Lock()
	if nativeID != "" {
		attached.NativeSessionID = nativeID
	}
	attached.CreatedAt = createdAt
	attached.UpdatedAt = createdAt
	forkGen := attached.AttachmentGen
	forkStream := attached.StreamID
	forkNative := attached.NativeSessionID
	p.service.mu.Unlock()

	origin := proxysdk.ForkOrigin{
		Kind:         "fork",
		SessionID:    sourceSessionID,
		TurnID:       anchorTurnID,
		SourceTurnID: anchorSourceTurnID,
	}
	p.mu.Lock()
	p.forkOrigins[newSessionID] = forkOriginRecord{
		fingerprint:     forkReqFp,
		origin:          origin,
		attachmentGen:   forkGen,
		streamID:        forkStream,
		nativeSessionID: forkNative,
	}
	p.mu.Unlock()

	snap, err := p.snapshot(newSessionID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"session": snap,
		"origin":  origin,
	}, nil
}

func (p *DshProxy) createSidechat(ctx context.Context, params map[string]any) (any, error) {
	parentSessionID, err := requireStringField(params, "parentSessionId")
	if err != nil {
		return nil, err
	}
	parentStreamID, err := requireStringField(params, "parentStreamId")
	if err != nil {
		return nil, err
	}
	sidechatID, err := requireStringField(params, "sidechatId")
	if err != nil {
		return nil, err
	}
	parent, err := p.requireOrdinaryStream(parentSessionID, parentStreamID)
	if err != nil {
		return nil, err
	}
	if parent.ToolProfile == proxysdk.HostOnly {
		return nil, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	fp := fmt.Sprintf(`{"parentSessionId":%q,"parentStreamId":%q}`, parentSessionID, parentStreamID)

	p.mu.Lock()
	if existing, ok := p.sidechats[sidechatID]; ok {
		p.mu.Unlock()
		if existing.createFingerprint != fp {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Side Chat %s was reused with a different parent.", sidechatID)}
		}
		sess, serr := p.service.RequireSession(sidechatID)
		if serr != nil {
			return nil, serr
		}
		return map[string]any{"sidechat": p.serializeSidechat(sess, existing, "")}, nil
	}
	p.mu.Unlock()

	if p.service.HasSession(sidechatID) {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Side Chat %s already belongs to an ordinary Session.", sidechatID)}
	}

	p.service.mu.Lock()
	if parent.ActiveTurn != "" || len(parent.PendingGianTurns) > 0 || parent.State == "running" {
		p.service.mu.Unlock()
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionBusy), Message: "Side Chat requires an idle parent Session."}
	}
	latest := latestCompletedTurnLocked(parent)
	parentNativeID := parent.NativeSessionID
	if parentNativeID == "" {
		parentNativeID = parent.ID
	}
	parentCWD := parent.CWD
	parentRoots := append([]string(nil), parent.Roots...)
	parentCfg := cloneConfigMap(parent.SessionConfig)
	p.service.mu.Unlock()

	var anchor proxysdk.SidechatAnchor
	var bridgeAnchor map[string]any
	if latest != nil {
		nt, ok := nativeTurnFromSourceID(latest.sourceTurnID, parentNativeID)
		if !ok {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainForkBoundaryUnavailable),
				Message:    fmt.Sprintf("Side Chat anchor %s does not resolve to a native turn.", latest.sourceTurnID),
			}
		}
		anchor = proxysdk.SidechatAnchor{Type: "turn", TurnID: latest.turnID, SourceTurnID: latest.sourceTurnID}
		bridgeAnchor = map[string]any{"kind": "turn", "nativeTurn": nt}
	} else {
		anchor = proxysdk.SidechatAnchor{Type: "empty"}
		bridgeAnchor = map[string]any{"kind": "head"}
	}

	scHostResTok, err := p.service.ReserveHostSessionID(sidechatID)
	if err != nil {
		return nil, err
	}
	scBridgeID := p.service.ReserveBridgeSessionID()
	forked, err := p.bridge.Request(ctx, "session.fork", map[string]any{
		"sessionId":    parent.BridgeSessionID,
		"newSessionId": scBridgeID,
		"anchor":       bridgeAnchor,
	}, 0)
	if err != nil {
		p.service.ReleaseBridgeSessionID(scBridgeID)
		p.service.ReleaseHostSessionID(sidechatID, scHostResTok)
		return nil, err
	}
	remoteSess, _ := forked["session"].(map[string]any)
	nativeID, _ := remoteSess["nativeId"].(string)
	cwd := firstNonEmpty(strOf(remoteSess["cwd"]), parentCWD)
	roots := parentRoots
	if rawRoots, ok := remoteSess["roots"].([]any); ok {
		roots = make([]string, 0, len(rawRoots))
		for _, r := range rawRoots {
			roots = append(roots, strOf(r))
		}
	}

	attached, err := p.service.Attach(AttachParams{
		SessionID:         sidechatID,
		BridgeSessionID:   scBridgeID,
		ReservationToken:  scHostResTok,
		CWD:               cwd,
		Roots:             roots,
		SessionConfig:     parentCfg,
		NativeSessionID:   nativeID,
		CreateFingerprint: sha256Canonical(map[string]any{"sidechat": sidechatID, "parent": fp}),
	})
	if err != nil {
		p.closeOrphanBridgeSession(ctx, scBridgeID)
		p.service.ReleaseBridgeSessionID(scBridgeID)
		p.service.ReleaseHostSessionID(sidechatID, scHostResTok)
		return nil, err
	}
	p.service.mu.Lock()
	if nativeID != "" {
		attached.NativeSessionID = nativeID
	}
	resolvedNative := attached.NativeSessionID
	if resolvedNative == "" {
		resolvedNative = sidechatID
	}
	createdAt := attached.CreatedAt
	p.service.mu.Unlock()

	token, err := p.resumeStore.Seal(proxysdk.SidechatResumeRecord{
		SidechatID:      sidechatID,
		ParentSessionID: parentSessionID,
		NativeSessionID: resolvedNative,
		Anchor:          anchor,
		SessionConfig:   parentCfg,
		CreatedAt:       createdAt,
	})
	if err != nil {
		p.service.DiscardAttachment(attached)
		p.closeOrphanBridgeSession(ctx, scBridgeID)
		return nil, err
	}
	rec := &sidechatRecord{
		parentSessionID:   parentSessionID,
		resumeRefID:       token,
		anchor:            anchor,
		createFingerprint: fp,
	}
	p.mu.Lock()
	p.sidechats[sidechatID] = rec
	p.mu.Unlock()
	return map[string]any{"sidechat": p.serializeSidechat(attached, rec, "")}, nil
}

func (p *DshProxy) resumeSidechat(ctx context.Context, params map[string]any) (any, error) {
	sidechatID, err := requireStringField(params, "sidechatId")
	if err != nil {
		return nil, err
	}
	parentSessionID, err := requireStringField(params, "parentSessionId")
	if err != nil {
		return nil, err
	}
	resumeRefMap, _ := params["resumeRef"].(map[string]any)
	resumeRefID, _ := resumeRefMap["id"].(string)
	if resumeRefID == "" {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "params.resumeRef.id must be a non-empty string."}
	}
	if closed, _, _ := p.resumeStore.IsClosed(resumeRefID); closed {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSidechatUnavailable), Message: "Side Chat was already closed."}
	}
	p.mu.Lock()
	if p.closingSidechatRefs[resumeRefID] > 0 || p.closingSidechatIDs[sidechatID] > 0 {
		p.mu.Unlock()
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSidechatUnavailable), Message: "Side Chat is closing or already closed."}
	}
	p.mu.Unlock()
	payload, isClosed, uerr := p.resumeStore.Unseal(resumeRefID)
	if isClosed {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSidechatUnavailable), Message: "Side Chat was already closed."}
	}
	if uerr != nil {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSidechatUnavailable), Message: "Side Chat resume reference is unavailable."}
	}
	if payload.SidechatID != sidechatID || payload.ParentSessionID != parentSessionID {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "Side Chat resume identity does not match."}
	}
	parent, err := p.requireOrdinarySession(parentSessionID)
	if err != nil {
		return nil, err
	}
	if parent.ToolProfile == proxysdk.HostOnly {
		return nil, proxysdk.ErrCapabilityNotSupported("Cannot branch host_only sessions.")
	}
	fp := fmt.Sprintf(`{"parentSessionId":%q,"resumeRefId":%q}`, parentSessionID, resumeRefID)

	p.mu.Lock()
	if existing, ok := p.sidechats[sidechatID]; ok {
		p.mu.Unlock()
		if existing.resumeFingerprint != fp {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Side Chat %s is attached with another resume reference.", sidechatID)}
		}
		sess, serr := p.service.RequireSession(sidechatID)
		if serr != nil {
			return nil, serr
		}
		return map[string]any{"sidechat": p.serializeSidechat(sess, existing, payload.CreatedAt)}, nil
	}
	p.mu.Unlock()

	if p.service.HasSession(sidechatID) {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: fmt.Sprintf("Side Chat %s already belongs to an ordinary Session.", sidechatID)}
	}

	scHostResTok, err := p.service.ReserveHostSessionID(sidechatID)
	if err != nil {
		return nil, err
	}
	scBridgeID := p.service.ReserveBridgeSessionID()
	resumed, err := p.bridge.Request(ctx, "session.resume", map[string]any{
		"sessionId":       scBridgeID,
		"nativeSessionId": payload.NativeSessionID,
	}, 0)
	if err != nil {
		p.service.ReleaseBridgeSessionID(scBridgeID)
		p.service.ReleaseHostSessionID(sidechatID, scHostResTok)
		return nil, err
	}
	remoteSess, _ := resumed["session"].(map[string]any)
	nativeID, _ := remoteSess["nativeId"].(string)
	p.service.mu.Lock()
	parentCWD := parent.CWD
	parentRoots := append([]string(nil), parent.Roots...)
	p.service.mu.Unlock()
	cwd := firstNonEmpty(strOf(remoteSess["cwd"]), parentCWD)
	roots := parentRoots
	if rawRoots, ok := remoteSess["roots"].([]any); ok {
		roots = make([]string, 0, len(rawRoots))
		for _, r := range rawRoots {
			roots = append(roots, strOf(r))
		}
	}
	attachedNative := nativeID
	if attachedNative == "" {
		attachedNative = payload.NativeSessionID
	}
	attached, err := p.service.Attach(AttachParams{
		SessionID:         sidechatID,
		BridgeSessionID:   scBridgeID,
		ReservationToken:  scHostResTok,
		CWD:               cwd,
		Roots:             roots,
		SessionConfig:     payload.SessionConfig,
		NativeSessionID:   attachedNative,
		CreateFingerprint: sha256Canonical(map[string]any{"sidechatResume": sidechatID, "resumeRefId": resumeRefID}),
	})
	if err != nil {
		p.closeOrphanBridgeSession(ctx, scBridgeID)
		p.service.ReleaseBridgeSessionID(scBridgeID)
		p.service.ReleaseHostSessionID(sidechatID, scHostResTok)
		return nil, err
	}
	rec := &sidechatRecord{
		parentSessionID:   parentSessionID,
		resumeRefID:       resumeRefID,
		anchor:            payload.Anchor,
		createFingerprint: fp,
		resumeFingerprint: fp,
	}
	p.mu.Lock()
	if p.closingSidechatRefs[resumeRefID] > 0 || p.closingSidechatIDs[sidechatID] > 0 {
		p.mu.Unlock()
		p.service.DiscardAttachment(attached)
		p.closeOrphanBridgeSession(ctx, scBridgeID)
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSidechatUnavailable), Message: "Side Chat is closing or already closed."}
	}
	if closed, _, _ := p.resumeStore.IsClosed(resumeRefID); closed {
		p.mu.Unlock()
		p.service.DiscardAttachment(attached)
		p.closeOrphanBridgeSession(ctx, scBridgeID)
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainSidechatUnavailable), Message: "Side Chat was already closed."}
	}
	p.sidechats[sidechatID] = rec
	p.mu.Unlock()
	return map[string]any{"sidechat": p.serializeSidechat(attached, rec, payload.CreatedAt)}, nil
}

func (p *DshProxy) closeSidechat(ctx context.Context, params map[string]any) (any, error) {
	sidechatID, err := requireStringField(params, "sidechatId")
	if err != nil {
		return nil, err
	}
	resumeRefMap, _ := params["resumeRef"].(map[string]any)
	resumeRefID, _ := resumeRefMap["id"].(string)
	if resumeRefID == "" {
		return nil, &ServiceError{DomainCode: "INVALID_PARAMS", Message: "params.resumeRef.id must be a non-empty string."}
	}
	streamID, _ := params["streamId"].(string)

	if closed, deleted, closedSidechatID := p.resumeStore.IsClosed(resumeRefID); closed {
		if closedSidechatID != "" && closedSidechatID != sidechatID {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "resumeRef belongs to another closed Side Chat."}
		}
		return proxysdk.SidechatCloseResult{
			OK:                  true,
			SidechatID:          sidechatID,
			ProviderDataDeleted: deleted,
		}, nil
	}
	if payload, _, uerr := p.resumeStore.Unseal(resumeRefID); uerr == nil && payload.SidechatID != sidechatID {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "resumeRef belongs to another live Side Chat."}
	}

	p.mu.Lock()
	live := p.sidechats[sidechatID]
	if live != nil {
		if live.resumeRefID != resumeRefID {
			p.mu.Unlock()
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainConflict), Message: "resumeRef belongs to another Side Chat attachment."}
		}
		p.mu.Unlock()

		sess, serr := p.service.RequireSession(sidechatID)
		if serr != nil {
			return nil, serr
		}
		p.service.mu.Lock()
		curStream := sess.StreamID
		scBridgeID := sess.BridgeSessionID
		p.service.mu.Unlock()
		if streamID != "" && curStream != streamID {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainSessionStale), Message: fmt.Sprintf("Stream %s is no longer active.", streamID)}
		}
		// Mark irrevocably closing ONLY after stream & resumeRef validation pass,
		// and BEFORE touching route/bridge so a concurrent parent-lane sidechat.resume
		// can never slip into the window before MarkClosed.
		p.mu.Lock()
		if !live.closingMarked {
			live.closingMarked = true
			p.incSidechatClosingLocked(sidechatID, resumeRefID)
		}
		alreadyBridgeClosed := live.bridgeClosed
		p.mu.Unlock()

		p.service.BeginCloseSidechatRoute(sidechatID)
		if !alreadyBridgeClosed {
			if _, err := p.bridge.Request(ctx, "session.close", map[string]any{"sessionId": scBridgeID}, 0); err != nil {
				return nil, err
			}
			p.mu.Lock()
			live.bridgeClosed = true
			p.mu.Unlock()
		}
		if hook := p.beforeMarkSidechatClosed; hook != nil {
			hook(sidechatID, resumeRefID)
		}
		// Persist the durable tombstone BEFORE removing live route/sidechat state so
		// no parent-lane sidechat.resume can resurrect a Side Chat undergoing closure.
		if err := p.resumeStore.MarkClosed(resumeRefID, sidechatID, false); err != nil {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: fmt.Sprintf("Failed to persist Side Chat closure: %v", err)}
		}
		p.service.FinishCloseSidechatRoute(sidechatID)
		p.mu.Lock()
		delete(p.sidechats, sidechatID)
		if live.closingMarked {
			live.closingMarked = false
			p.decSidechatClosingLocked(sidechatID, resumeRefID)
		}
		p.mu.Unlock()
		return proxysdk.SidechatCloseResult{
			OK:                  true,
			SidechatID:          sidechatID,
			ProviderDataDeleted: false,
		}, nil
	}
	p.incSidechatClosingLocked(sidechatID, resumeRefID)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.decSidechatClosingLocked(sidechatID, resumeRefID)
		p.mu.Unlock()
	}()

	if hook := p.beforeMarkSidechatClosed; hook != nil {
		hook(sidechatID, resumeRefID)
	}
	if err := p.resumeStore.MarkClosed(resumeRefID, sidechatID, false); err != nil {
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeError), Message: fmt.Sprintf("Failed to persist Side Chat closure: %v", err)}
	}
	return proxysdk.SidechatCloseResult{
		OK:                  true,
		SidechatID:          sidechatID,
		ProviderDataDeleted: false,
	}, nil
}

func (p *DshProxy) incSidechatClosingLocked(sidechatID, resumeRefID string) {
	p.closingSidechatRefs[resumeRefID]++
	p.closingSidechatIDs[sidechatID]++
}

func (p *DshProxy) decSidechatClosingLocked(sidechatID, resumeRefID string) {
	if n := p.closingSidechatRefs[resumeRefID]; n <= 1 {
		delete(p.closingSidechatRefs, resumeRefID)
	} else {
		p.closingSidechatRefs[resumeRefID] = n - 1
	}
	if n := p.closingSidechatIDs[sidechatID]; n <= 1 {
		delete(p.closingSidechatIDs, sidechatID)
	} else {
		p.closingSidechatIDs[sidechatID] = n - 1
	}
}

// closeOrphanBridgeSession best-effort closes a newly created remote bridge
// handle if local attachment/commit fails, preventing orphaned remote sessions.
func (p *DshProxy) closeOrphanBridgeSession(ctx context.Context, bridgeSessionID string) {
	if p.bridge == nil || bridgeSessionID == "" {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = p.bridge.Request(closeCtx, "session.close", map[string]any{"sessionId": bridgeSessionID}, 5*time.Second)
}

func (p *DshProxy) serializeSidechat(sess *AttachedSession, rec *sidechatRecord, overrideCreatedAt string) proxysdk.SideChatSnapshot {
	p.service.mu.Lock()
	defer p.service.mu.Unlock()
	createdAt := sess.CreatedAt
	if overrideCreatedAt != "" {
		createdAt = overrideCreatedAt
	}
	state := sess.State
	if sess.Closing || state == "" {
		state = "closed"
	}
	return proxysdk.SideChatSnapshot{
		ID:              sess.ID,
		ParentSessionID: rec.parentSessionID,
		StreamID:        sess.StreamID,
		State:           state,
		ResumeRef:       proxysdk.ResumeRef{ID: rec.resumeRefID},
		Anchor:          rec.anchor,
		SessionConfig:   cloneConfigMap(sess.SessionConfig),
		CreatedAt:       createdAt,
		UpdatedAt:       sess.UpdatedAt,
	}
}

func (p *DshProxy) customization(ctx context.Context, method string, params map[string]any) (any, error) {
	kind := strOf(params["kind"])
	if kind != "skill" && kind != "mcp" && kind != "hook" && kind != "rule" {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    fmt.Sprintf("params.kind must be one of skill, mcp, hook, rule; got %s.", kind),
		}
	}
	if method == proxysdk.MethodCustomizationList {
		req := map[string]any{"kind": kind}
		if cwd, ok := params["cwd"].(string); ok {
			req["cwd"] = cwd
		}
		res, err := p.bridge.Request(ctx, "customization.list", req, 0)
		if err != nil {
			return proxysdk.CustomizationListResult{
				Kind:         kind,
				Status:       "unavailable",
				Completeness: "none",
				ObservedAt:   NowISO(),
				Items:        []proxysdk.CustomizationItem{},
				Truncated:    false,
				Diagnostics:  []proxysdk.CustomizationDiagnostic{},
			}, nil
		}
		if !validateCustomizationListResult(kind, res) {
			return proxysdk.CustomizationListResult{
				Kind:         kind,
				Status:       "unavailable",
				Completeness: "none",
				ObservedAt:   NowISO(),
				Items:        []proxysdk.CustomizationItem{},
				Truncated:    false,
				Diagnostics: []proxysdk.CustomizationDiagnostic{
					{Code: "PROVIDER_INSPECTION_FAILED", Message: "Bridge returned an invalid customization.list payload."},
				},
			}, nil
		}
		return res, nil
	}
	id, err := requireStringField(params, "id")
	if err != nil {
		return nil, err
	}
	req := map[string]any{"kind": kind, "id": id}
	if cwd, ok := params["cwd"].(string); ok {
		req["cwd"] = cwd
	}
	res, berr := p.bridge.Request(ctx, "customization.detail", req, 0)
	if berr != nil {
		return proxysdk.CustomizationDetailResult{
			Kind:       kind,
			ID:         id,
			Status:     "unavailable",
			ObservedAt: NowISO(),
			Text:       "",
			Truncated:  false,
			Diagnostics: []proxysdk.CustomizationDiagnostic{
				{Code: "PROVIDER_INSPECTION_FAILED", Message: boundUTF8(berr.Error(), 4096)},
			},
		}, nil
	}
	if !validateCustomizationDetailResult(kind, id, res) {
		return proxysdk.CustomizationDetailResult{
			Kind:       kind,
			ID:         id,
			Status:     "unavailable",
			ObservedAt: NowISO(),
			Text:       "",
			Truncated:  false,
			Diagnostics: []proxysdk.CustomizationDiagnostic{
				{Code: "PROVIDER_INSPECTION_FAILED", Message: "Bridge returned an invalid customization.detail payload."},
			},
		}, nil
	}
	return res, nil
}

func (p *DshProxy) sessionClose(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	sess, err := p.requireOrdinaryStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	p.service.mu.Lock()
	closed := sess.Closed
	bridgeSessionID := sess.BridgeSessionID
	p.service.mu.Unlock()
	if closed {
		return proxysdk.OKResult{OK: true}, nil
	}
	if _, err := p.bridge.Request(ctx, "session.close", map[string]any{"sessionId": bridgeSessionID}, 0); err != nil {
		return nil, err
	}
	if err := p.service.CloseSession(sessionID, streamID); err != nil {
		return nil, err
	}
	p.mu.Lock()
	delete(p.forkOrigins, sessionID)
	p.mu.Unlock()
	return proxysdk.OKResult{OK: true}, nil
}

const dshReplayCursorPrefix = "dshcur1:"

type dshReplayCursor struct {
	BridgeCursor any `json:"c"`
	SeqOffset    int `json:"s"`
}

func encodeDSHReplayCursor(bridgeCursor any, seqOffset int) string {
	raw, _ := proxysdk.MarshalCompactJSON(dshReplayCursor{
		BridgeCursor: bridgeCursor,
		SeqOffset:    seqOffset,
	})
	return dshReplayCursorPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func decodeDSHReplayCursor(raw string) (bridgeCursor any, seqOffset int) {
	if !strings.HasPrefix(raw, dshReplayCursorPrefix) {
		return raw, 0
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, dshReplayCursorPrefix))
	if err != nil {
		return raw, 0
	}
	var cur dshReplayCursor
	if err := json.Unmarshal(decoded, &cur); err != nil || cur.SeqOffset < 0 {
		return raw, 0
	}
	return cur.BridgeCursor, cur.SeqOffset
}

func (p *DshProxy) sessionReplay(ctx context.Context, params map[string]any) (any, error) {
	sessionID, err := requireStringField(params, "sessionId")
	if err != nil {
		return nil, err
	}
	streamID, err := requireStringField(params, "streamId")
	if err != nil {
		return nil, err
	}
	sess, err := p.requireOrdinaryStream(sessionID, streamID)
	if err != nil {
		return nil, err
	}
	var bridgeCursor any
	projectedSeq := 0
	if rawCursor, ok := params["cursor"]; ok && rawCursor != nil {
		if cs, ok := rawCursor.(string); ok && cs != "" {
			bridgeCursor, projectedSeq = decodeDSHReplayCursor(cs)
		} else {
			bridgeCursor = rawCursor
		}
	}
	limit := 500
	if n, ok := asInt(params["limit"]); ok && n > 0 {
		limit = n
	}

	page, err := p.bridge.Request(ctx, "session.events.read", map[string]any{
		"sessionId": sess.BridgeSessionID,
		"cursor":    bridgeCursor,
		"limit":     limit,
	}, 0)
	if err != nil {
		return nil, err
	}
	rawEvents, _ := page["events"].([]any)
	fmtVer := 0
	if n, ok := asInt(page["formatVersion"]); ok {
		fmtVer = n
	}
	replayStreamID := fmt.Sprintf("replay-%s-%d", sess.ID, fmtVer)

	p.service.mu.Lock()
	nativeID := sess.NativeSessionID
	if nativeID == "" {
		nativeID = sess.ID
	}
	identRev := sess.TurnConfigOptionsRevision
	if identRev == "" {
		identRev = "dsh-catalog-" + p.pluginVersion
	}
	p.service.mu.Unlock()

	var replayCtxWindow *int64
	outEvents := make([]map[string]any, 0, len(rawEvents))
	for _, re := range rawEvents {
		em, _ := re.(map[string]any)
		if em == nil {
			continue
		}
		evType, _ := em["type"].(string)
		evData, _ := em["data"].(map[string]any)
		if evData == nil {
			evData = map[string]any{}
		}
		evSeq, _ := asInt(em["seq"])
		projected := p.replayEventsFor(sess.ID, nativeID, identRev, replayStreamID, evType, evData, evSeq, &projectedSeq, &replayCtxWindow)
		outEvents = append(outEvents, projected...)
	}

	var nextCursor any
	if nc, exists := page["cursor"]; exists && nc != nil {
		if s, isStr := nc.(string); !isStr || s != "" {
			nextCursor = encodeDSHReplayCursor(nc, projectedSeq)
		}
	}
	return map[string]any{
		"replayStreamId": replayStreamID,
		"events":         outEvents,
		"nextCursor":     nextCursor,
	}, nil
}

func (p *DshProxy) recordReplayToolName(replayStreamID, callID, name string) {
	if replayStreamID == "" || callID == "" || name == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.replayToolNames == nil {
		p.replayToolNames = make(map[string]map[string]string)
	}
	byCall := p.replayToolNames[replayStreamID]
	if byCall == nil {
		if len(p.replayToolNames) >= 64 {
			p.replayToolNames = make(map[string]map[string]string)
		}
		byCall = make(map[string]string)
		p.replayToolNames[replayStreamID] = byCall
	}
	byCall[callID] = name
}

func (p *DshProxy) lookupReplayToolName(replayStreamID, callID string) string {
	if replayStreamID == "" || callID == "" {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.replayToolNames == nil {
		return ""
	}
	return p.replayToolNames[replayStreamID][callID]
}

func (p *DshProxy) replayEventsFor(
	sessionID, nativeSessionID, identityRevision, replayStreamID, evType string,
	data map[string]any,
	evSeq int,
	projectedSeq *int,
	ctxWindow **int64,
) []map[string]any {
	nativeTurn, _ := asInt(data["turn"])
	step, _ := asInt(data["step"])
	sourceID := SourceTurnID(nativeSessionID, nativeTurn)
	replayEventID := func(kind string, identity ...any) string {
		parts := make([]any, 0, 5+len(identity))
		parts = append(parts, PluginID, nativeSessionID, kind, evSeq)
		parts = append(parts, identity...)
		parts = append(parts, identityRevision)
		return HashID(parts)
	}
	mkEnv := func(method, eventID string, payload any) map[string]any {
		*projectedSeq++
		return map[string]any{
			"sessionId":      sessionID,
			"replayStreamId": replayStreamID,
			"sequence":       *projectedSeq,
			"sourceTurnId":   sourceID,
			"emittedAt":      NowISO(),
			"method":         method,
			"eventId":        eventID,
			"data":           payload,
		}
	}

	switch evType {
	case "turn/start":
		return []map[string]any{mkEnv(proxysdk.NotifyTurnStarted, replayEventID("turn-started"), map[string]any{})}
	case "turn/end":
		reason, _ := data["reason"].(map[string]any)
		kind, _ := reason["kind"].(string)
		if kind == "" {
			kind = "completed"
		}
		abortReason, _ := reason["reason"].(map[string]any)
		abortKind, _ := abortReason["kind"].(string)
		switch kind {
		case "completed":
			return []map[string]any{mkEnv(proxysdk.NotifyTurnCompleted, replayEventID("turn.completed"), map[string]any{"stopReason": "completed"})}
		case "max-tokens":
			return []map[string]any{mkEnv(proxysdk.NotifyTurnCompleted, replayEventID("turn.completed"), map[string]any{"stopReason": "limit_reached"})}
		case "blocked":
			return []map[string]any{mkEnv(proxysdk.NotifyTurnCompleted, replayEventID("turn.completed"), map[string]any{"stopReason": "refused"})}
		case "aborted":
			sr := "cancelled"
			if abortKind == "user" {
				sr = "interrupted"
			}
			return []map[string]any{mkEnv(proxysdk.NotifyTurnCompleted, replayEventID("turn.completed"), map[string]any{"stopReason": sr})}
		case "interrupted":
			return []map[string]any{mkEnv(proxysdk.NotifyTurnFailed, replayEventID("turn.failed"), map[string]any{
				"error": map[string]any{
					"domainCode": string(proxysdk.DomainRuntimeError),
					"message":    "Native turn was interrupted by persistence crash repair.",
					"retryable":  false,
					"details":    map[string]any{"crashRepaired": true},
				},
			})}
		case "error":
			return []map[string]any{mkEnv(proxysdk.NotifyTurnFailed, replayEventID("turn.failed"), map[string]any{
				"error": NativeTurnError(reason["error"], p.dshHome),
			})}
		default:
			return []map[string]any{mkEnv(proxysdk.NotifyTurnCompleted, replayEventID("turn.completed"), map[string]any{"stopReason": "other"})}
		}
	case "step/start", "step/end":
		st := "completed"
		if evType == "step/start" {
			st = "running"
		}
		return []map[string]any{mkEnv(proxysdk.NotifyStepUpdated, replayEventID("step-updated"), map[string]any{
			"stepId": StepIDFor(sourceID, step),
			"index":  step,
			"status": st,
		})}
	case "assistant/message":
		msg, _ := data["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		var out []map[string]any
		for idx, rb := range blocks {
			bm, _ := rb.(map[string]any)
			if bm == nil {
				continue
			}
			var kind string
			switch bm["type"] {
			case "reasoning":
				kind = "reasoning"
			case "text":
				kind = "text"
			default:
				continue
			}
			stepID := StepIDFor(sourceID, step)
			contentID := ContentIDFor(sourceID, step, kind, idx)
			payload := map[string]any{
				"contentId": contentID,
				"kind":      kind,
				"stepId":    stepID,
				"content":   strOf(bm["text"]),
			}
			if kind == "text" {
				payload["format"] = "markdown"
			}
			out = append(out, mkEnv(proxysdk.NotifyContentCompleted, replayEventID("content-completed", contentID), payload))
		}
		if usage, ok := data["usage"].(map[string]any); ok && usage != nil && len(blocks) > 0 {
			out = append(out, mkEnv(proxysdk.NotifyUsageUpdated, replayEventID("usage-updated"), UsageFromNative(usage, StepIDFor(sourceID, step), *ctxWindow)))
		}
		return out
	case "tool/call":
		callID, _ := data["callId"].(string)
		name, _ := data["name"].(string)
		if callID == "" || name == "" {
			return nil
		}
		p.recordReplayToolName(replayStreamID, callID, name)
		argsStr, _ := data["arguments"].(string)
		safeArgs := proxysdk.RedactToolText(argsStr)
		presData := proxysdk.BoundPresentationData("tool", map[string]any{
			"name":  name,
			"input": boundActivityString(safeArgs),
		}, proxysdk.MaxActivityJSONBytes)
		return []map[string]any{mkEnv(proxysdk.NotifyActivityUpdated, replayEventID("activity-updated"), map[string]any{
			"activityId": callID,
			"kind":       name,
			"title":      name,
			"status":     "running",
			"stepId":     StepIDFor(sourceID, step),
			"presentation": map[string]any{
				"type": "tool",
				"data": presData,
			},
		})}
	case "tool/result":
		msg, _ := data["message"].(map[string]any)
		callID, _ := msg["callId"].(string)
		if callID == "" {
			callID = fmt.Sprintf("tool-%d", evSeq)
		}
		toolName := p.lookupReplayToolName(replayStreamID, callID)
		if toolName == "" {
			toolName, _ = msg["name"].(string)
		}
		if toolName == "" {
			toolName, _ = data["name"].(string)
		}
		if toolName == "" {
			toolName = callID
		}
		st := "succeeded"
		if data["error"] != nil {
			st = "failed"
		}
		safeContent := proxysdk.RedactToolValue(msg["content"])
		contentVal, _ := boundActivityPayload(safeContent)
		outBytes, _ := proxysdk.MarshalCompactJSON(contentVal)
		if contentVal == nil {
			outBytes = []byte(`""`)
		}
		outStr := boundActivityString(string(outBytes))
		presData := proxysdk.BoundPresentationData("tool", map[string]any{
			"name":   toolName,
			"output": outStr,
		}, proxysdk.MaxActivityJSONBytes)
		detailsVal := proxysdk.BoundJSONField(map[string]any{"native": contentVal}, proxysdk.MaxActivityJSONBytes)
		out := []map[string]any{mkEnv(proxysdk.NotifyActivityUpdated, replayEventID("activity-updated"), map[string]any{
			"activityId": callID,
			"kind":       toolName,
			"title":      toolName,
			"status":     st,
			"presentation": map[string]any{
				"type": "tool",
				"data": presData,
			},
			"details": detailsVal,
		})}
		if diffs := DiffsFromMeta(data["meta"]); len(diffs) > 0 {
			for idx, file := range diffs {
				diffID := HashID([]any{nativeSessionID, "diff", callID, file.Path, idx})
				out = append(out, mkEnv(proxysdk.NotifyDiffUpdated, replayEventID("diff-updated", diffID), map[string]any{
					"diffId":    diffID,
					"diff":      proxysdk.RedactToolText(UnifiedDiff(file)),
					"truncated": false,
					"files":     []map[string]any{{"path": file.Path, "status": DiffStatusFor(file)}},
				}))
			}
		}
		return out
	case "user/message":
		source, _ := data["source"].(string)
		if source == "" || source == "gian" {
			return nil
		}
		msg, _ := data["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		var input []map[string]any
		for _, rb := range blocks {
			bm, _ := rb.(map[string]any)
			if bm != nil && bm["type"] == "text" {
				if txt, ok := bm["text"].(string); ok {
					input = append(input, map[string]any{"type": "text", "text": txt})
				}
			}
		}
		if len(input) == 0 {
			return nil
		}
		return []map[string]any{mkEnv(proxysdk.NotifyInputRecorded, replayEventID("input-recorded"), map[string]any{"input": input})}
	case "request/header":
		reason := "initial"
		switch data["reason"] {
		case "resume":
			reason = "resume"
		case "change", "series":
			reason = "change"
		}
		header, _ := data["header"].(map[string]any)
		cfg, _ := header["config"].(map[string]any)
		stepID := StepIDFor(sourceID, step)
		payload := map[string]any{
			"requestId": "request-" + stepID,
			"reason":    reason,
			"stepId":    stepID,
		}
		if model, ok := cfg["model"].(string); ok && model != "" {
			m := map[string]any{"id": model}
			if prov, ok2 := cfg["provider"].(string); ok2 && prov != "" {
				m["provider"] = prov
			}
			payload["model"] = m
		}
		if sys, ok := header["system"].(string); ok {
			payload["systemPrompt"] = map[string]any{"text": sys, "truncated": false}
		}
		if rawTools, ok := header["tools"].([]any); ok {
			tools := make([]map[string]any, 0, len(rawTools))
			for _, rt := range rawTools {
				tm, _ := rt.(map[string]any)
				tools = append(tools, map[string]any{"name": strOf(tm["name"])})
			}
			payload["tools"] = tools
		}
		return []map[string]any{mkEnv(proxysdk.NotifyRequestUpdated, replayEventID("request-updated"), payload)}
	case "request/context":
		cw := ContextWindowOf(data["contextWindow"])
		*ctxWindow = cw
		payload := map[string]any{
			"requestId": "request-" + sourceID,
			"reason":    "change",
		}
		if cw != nil {
			payload["context"] = map[string]any{"window": *cw}
		}
		return []map[string]any{mkEnv(proxysdk.NotifyRequestUpdated, replayEventID("request-context"), payload)}
	case "todo/write":
		rawTodos, _ := data["todos"].([]any)
		steps := make([]map[string]any, 0, len(rawTodos))
		for i, rt := range rawTodos {
			tm, _ := rt.(map[string]any)
			content := strOf(tm["content"])
			steps = append(steps, map[string]any{
				"id":     HashID([]any{nativeSessionID, "todo", i, content}),
				"text":   content,
				"status": TodoStatusFor(tm["status"]),
			})
		}
		return []map[string]any{mkEnv(proxysdk.NotifyPlanUpdated, replayEventID("plan-updated"), map[string]any{
			"planId": "plan-" + nativeSessionID,
			"title":  "Todo list",
			"steps":  steps,
		})}
	case "assistant/chunk":
		return nil
	case "approval/asked":
		askedID, _ := data["id"].(string)
		if askedID == "" {
			askedID = fmt.Sprintf("asked-%d", evSeq)
		}
		interactionID := "dsh-approval-asked-" + askedID
		toolName, _ := data["toolName"].(string)
		if toolName == "" {
			toolName = "tool"
		}
		payload := map[string]any{
			"interactionId": interactionID,
			"title":         "Approve " + toolName,
			"presentation":  map[string]any{"kind": "permission"},
			"inputs":        []any{},
			"actions": []map[string]any{
				{"id": "allow-once", "label": "Allow once", "style": "primary"},
				{"id": "reject", "label": "Reject", "style": "danger"},
			},
		}
		if reason, ok := data["reason"].(string); ok {
			payload["description"] = proxysdk.RedactToolText(reason)
		}
		return []map[string]any{mkEnv(proxysdk.NotifyInteractionRequested, replayEventID("interaction-requested", interactionID), payload)}
	case "approval/decided":
		askedID, _ := data["id"].(string)
		if askedID == "" {
			askedID = fmt.Sprintf("asked-%d", evSeq)
		}
		interactionID := "dsh-approval-asked-" + askedID
		outcome := "cancelled"
		if data["outcome"] == "allowed-once" || data["outcome"] == "rejected" {
			outcome = "submitted"
		}
		payload := map[string]any{
			"interactionId": interactionID,
			"outcome":       outcome,
		}
		if outcome == "submitted" {
			if data["outcome"] == "allowed-once" {
				payload["actionId"] = "allow-once"
			} else {
				payload["actionId"] = "reject"
			}
		}
		return []map[string]any{mkEnv(proxysdk.NotifyInteractionResolved, replayEventID("interaction-resolved", interactionID), payload)}
	default:
		if strings.HasPrefix(evType, "agent/inbox/") || evType == "session/end-seed" {
			return nil
		}
		activityID := fmt.Sprintf("generic-%s-%d", sourceID, evSeq)
		boundedData, _ := boundActivityPayload(data)
		detailsVal := proxysdk.BoundJSONField(boundedData, proxysdk.MaxActivityJSONBytes)
		ev := mkEnv(proxysdk.NotifyActivityUpdated, replayEventID("activity-generic", activityID), map[string]any{
			"activityId":   activityID,
			"kind":         evType,
			"title":        evType,
			"status":       "succeeded",
			"presentation": map[string]any{"type": "generic"},
			"details":      detailsVal,
		})
		return []map[string]any{ev}
	}
}

func (p *DshProxy) shutdown(ctx context.Context) (any, error) {
	if p.bridge != nil {
		_, _ = p.bridge.Request(ctx, "shutdown", map[string]any{}, 5*time.Second)
	}
	return proxysdk.OKResult{OK: true}, nil
}

func (p *DshProxy) snapshot(sessionID string) (proxysdk.Session, error) {
	sess, err := p.service.RequireSession(sessionID)
	if err != nil {
		return proxysdk.Session{}, err
	}
	p.mu.Lock()
	caps := cloneCaps(p.capabilities)
	p.mu.Unlock()

	p.service.mu.Lock()
	defer p.service.mu.Unlock()

	busy := sess.ActiveTurn != "" || len(sess.PendingGianTurns) > 0 || sess.State == "running"
	boundary := latestCompletedTurnLocked(sess) != nil
	everAccepted := len(sess.AcceptedTurns) > 0
	idleAnchor := !busy && (boundary || !everAccepted)
	idleBoundary := !busy && boundary

	const (
		busyReason     = "Wait for the active turn to finish."
		boundaryReason = "No stable terminal turn is available in this attach generation."
	)
	actions := map[string]proxysdk.AvailableAction{}
	if caps[proxysdk.CapSidechat] > 0 {
		act := proxysdk.AvailableAction{Enabled: idleAnchor}
		if !idleAnchor {
			if busy {
				act.Reason = busyReason
			} else {
				act.Reason = boundaryReason
			}
		}
		actions["sidechat.create"] = act
	}
	if caps[proxysdk.CapSessionFork] > 0 {
		act := proxysdk.AvailableAction{Enabled: idleBoundary}
		if !idleBoundary {
			if busy {
				act.Reason = busyReason
			} else {
				act.Reason = boundaryReason
			}
		}
		actions["session.fork"] = act
	}
	if caps[proxysdk.CapSessionForkAtTurn] > 0 {
		act := proxysdk.AvailableAction{Enabled: idleBoundary}
		if !idleBoundary {
			if busy {
				act.Reason = busyReason
			} else {
				act.Reason = boundaryReason
			}
		}
		actions["session.fork.atTurn"] = act
	}

	var nativeRef *proxysdk.NativeSessionID
	if sess.NativeSessionID != "" {
		nativeRef = &proxysdk.NativeSessionID{ID: sess.NativeSessionID}
	}
	return proxysdk.Session{
		ToolProfile:      sess.ToolProfile,
		ID:               sess.ID,
		NativeSession:    nativeRef,
		StreamID:         sess.StreamID,
		State:            sess.State,
		SessionConfig:    cloneConfigMap(sess.SessionConfig),
		AvailableActions: actions,
		CreatedAt:        sess.CreatedAt,
		UpdatedAt:        sess.UpdatedAt,
	}, nil
}

type completedTurnRef struct {
	turnID       string
	sourceTurnID string
}

func latestCompletedTurnLocked(sess *AttachedSession) *completedTurnRef {
	var latest *completedTurnRef
	for _, tid := range sess.TurnOrder {
		if t := sess.TurnState[tid]; t != nil && t.Terminal {
			latest = &completedTurnRef{turnID: t.GianTurnID, sourceTurnID: t.SourceTurnID}
		}
	}
	return latest
}

func retiredTurnConfig(
	cfg proxysdk.ConfigMap,
	opts []proxysdk.ConfigOption,
) (proxysdk.ConfigMap, string, string, error) {
	next := cloneConfigMap(cfg)
	var retiredModel, fallbackModel string
	if idx := findOptionIndex(opts, "model"); idx >= 0 && opts[idx].Binding == "turn" {
		if val, has := next["model"]; has && !choicesContain(opts[idx].Choices, val) {
			if !choicesContain(opts[idx].Choices, opts[idx].DefaultValue) {
				return nil, "", "", &ServiceError{
					DomainCode: string(proxysdk.DomainConfigValueInvalid),
					Message:    "Option model value was not advertised.",
				}
			}
			retiredModel = strOf(val)
			fallbackModel = strOf(opts[idx].DefaultValue)
			next["model"] = opts[idx].DefaultValue
		}
	}
	if idx := findOptionIndex(opts, "effort"); idx >= 0 && opts[idx].Binding == "turn" {
		if val, has := next["effort"]; has && !choicesContain(opts[idx].Choices, val) {
			if !choicesContain(opts[idx].Choices, opts[idx].DefaultValue) {
				return nil, "", "", &ServiceError{
					DomainCode: string(proxysdk.DomainConfigValueInvalid),
					Message:    "Option effort value was not advertised.",
				}
			}
			next["effort"] = opts[idx].DefaultValue
		}
	}
	return next, retiredModel, fallbackModel, nil
}

func validateConfigSnapshot(values proxysdk.ConfigMap, binding string, advertised []proxysdk.ConfigOption) error {
	for k, v := range values {
		var found *proxysdk.ConfigOption
		for i := range advertised {
			if advertised[i].ID == k && advertised[i].Binding == binding {
				found = &advertised[i]
				break
			}
		}
		if found == nil {
			return &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf("Unknown %s-bound config option %s.", binding, k),
			}
		}
		if found.Control == "select" && !choicesContain(found.Choices, v) {
			return &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf("Option %s value was not advertised.", k),
			}
		}
		if found.Control == "boolean" {
			if _, ok := v.(bool); !ok {
				return &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: fmt.Sprintf("Option %s must be boolean.", k)}
			}
		}
		if found.Control == "number" {
			if _, ok := asNumber(v); !ok {
				return &ServiceError{DomainCode: string(proxysdk.DomainConfigValueInvalid), Message: fmt.Sprintf("Option %s must be number.", k)}
			}
		}
	}
	for _, opt := range advertised {
		if opt.Binding != binding || !opt.Required {
			continue
		}
		if _, has := values[opt.ID]; !has {
			return &ServiceError{
				DomainCode: string(proxysdk.DomainConfigRequired),
				Message:    fmt.Sprintf("Config option %s is required.", opt.ID),
			}
		}
	}
	return nil
}

func optionValueValid(opt proxysdk.ConfigOption, v any) bool {
	switch opt.Control {
	case "select":
		return choicesContain(opt.Choices, v)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := asNumber(v)
		return ok
	case "text":
		_, ok := v.(string)
		return ok
	default:
		return false
	}
}

func choicesContain(choices []proxysdk.ConfigChoice, val any) bool {
	for _, c := range choices {
		if c.Value == val {
			return true
		}
	}
	return false
}

func findOptionIndex(opts []proxysdk.ConfigOption, id string) int {
	return slices.IndexFunc(opts, func(o proxysdk.ConfigOption) bool { return o.ID == id })
}

func noProviderMessage(home string) string {
	root := home
	if root == "" {
		root = "$DSH_HOME"
	}
	return fmt.Sprintf(
		"DeepSeek Harness has no model Provider with a usable credential in %s. "+
			"Add DEEPSEEK_API_KEY under `refs:` in %s/.credentials.yaml "+
			"(or configure another Provider in %s/cordis.patch.yml and add its key), then retry.",
		root, root, root,
	)
}

func requireStringField(m map[string]any, key string) (string, error) {
	if m == nil {
		return "", &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("params.%s must be a non-empty string.", key)}
	}
	v, ok := m[key].(string)
	if !ok || v == "" {
		return "", &ServiceError{DomainCode: "INVALID_PARAMS", Message: fmt.Sprintf("params.%s must be a non-empty string.", key)}
	}
	return v, nil
}

func nativeIDFromBridge(remote map[string]any) string {
	sess, _ := remote["session"].(map[string]any)
	nid, _ := sess["nativeId"].(string)
	return nid
}

func coerceInput(input []any) []map[string]any {
	out := make([]map[string]any, 0, len(input))
	for _, raw := range input {
		rec, _ := raw.(map[string]any)
		t := "skill"
		switch rec["type"] {
		case "text":
			t = "text"
		case "localFile":
			t = "localFile"
		case "localImage":
			t = "localImage"
		}
		item := map[string]any{"type": t}
		for _, sk := range []string{"text", "path", "name", "mime", "skill"} {
			if s, ok := rec[sk].(string); ok {
				item[sk] = s
			}
		}
		if sz, ok := asNumber(rec["size"]); ok {
			item["size"] = sz
		}
		out = append(out, item)
	}
	return out
}

func nativeTurnFromSourceID(sourceTurnID, nativeSessionID string) (int, bool) {
	prefix := nativeSessionID + ":turn:"
	if !strings.HasPrefix(sourceTurnID, prefix) {
		return 0, false
	}
	suffix := strings.TrimPrefix(sourceTurnID, prefix)
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func asConfigMap(v any) proxysdk.ConfigMap {
	m, _ := v.(map[string]any)
	out := make(proxysdk.ConfigMap, len(m))
	for k, val := range m {
		out[k] = val
	}
	return out
}

func cloneConfigMap(m proxysdk.ConfigMap) proxysdk.ConfigMap {
	out := make(proxysdk.ConfigMap, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneCaps(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func sha256Canonical(v any) string {
	raw := canonicalJSONBytes(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalJSONBytes(v any) []byte {
	// Go's encoding/json already sorts map keys lexicographically.
	// Normalize structs/slices through a round-trip so field ordering is identical.
	b, _ := proxysdk.MarshalCompactJSON(v)
	var normalized any
	if err := json.Unmarshal(b, &normalized); err != nil {
		return b
	}
	sorted := canonicalizeAny(normalized)
	out, _ := proxysdk.MarshalCompactJSON(sorted)
	return out
}

func canonicalizeAny(v any) any {
	switch x := v.(type) {
	case []any:
		res := make([]any, len(x))
		for i, elem := range x {
			res[i] = canonicalizeAny(elem)
		}
		return res
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		res := make(map[string]any, len(x))
		for _, k := range keys {
			res[k] = canonicalizeAny(x[k])
		}
		return res
	default:
		return v
	}
}
