package proxysdk

const (
	ProtocolName          = "gian.proxy"
	JSONRPCVersion        = "2.0"
	ProtocolV20           = "2.0"
	ProtocolV21           = "2.1"
	ProtocolV22           = "2.2"
	ProtocolV23           = "2.3"
	RuntimeBootstrapEnv   = "GIAN_RUNTIME_BOOTSTRAP"
	RuntimeBootstrapValue = "1"
	HostBindingKeyEnv     = "GIAN_HOST_BINDING_KEY"
	PluginIDEnv           = "GIAN_PLUGIN_ID"
	PluginDataDirEnv      = "GIAN_PLUGIN_DATA_DIR"
	AgentHomeEnv          = "GIAN_AGENT_HOME"
	RuntimeBinEnv         = "GIAN_RUNTIME_BIN"
)

// KnownProtocolVersions lists supported protocol versions in preference order.
var KnownProtocolVersions = []string{
	ProtocolV23,
	ProtocolV22,
	ProtocolV21,
	ProtocolV20,
}

// Wire size limits (fail closed).
const (
	MaxNDJSONLineBytes          = 16 * 1024 * 1024
	MaxDiffUTF8Bytes            = 8 * 1024 * 1024
	MaxActivityJSONBytes        = 1 * 1024 * 1024
	MaxRequestJSONBytes         = 1 * 1024 * 1024
	MaxRuntimeCandidates        = 32
	MaxRuntimeSetupActions      = 16
	MaxRuntimeContentRoots      = 32
	MaxCustomizationItems       = 500
	MaxCustomizationDiagnostics = 50
	MaxCustomizationWarnings    = 20
	MaxCustomizationDetailBytes = 1024 * 1024
	MaxForkBoundaries           = 10000
	MaxSessionNameCodePoints    = 200
)

// Process scopes.
const (
	ProcessScopeShared  = "shared"
	ProcessScopeSession = "session"
)

// Standard JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	CodeDomainError    = -32000
)

// All 25 canonical gian.proxy RPC methods (8 core + 17 optional).
const (
	MethodInitialize          = "initialize"
	MethodCatalogList         = "catalog.list"
	MethodCatalogResolve      = "catalog.resolve"
	MethodSessionCreate       = "session.create"
	MethodSessionGet          = "session.get"
	MethodTurnStart           = "turn.start"
	MethodTurnInterrupt       = "turn.interrupt"
	MethodSessionClose        = "session.close"
	MethodShutdown            = "shutdown"
	MethodSessionRename       = "session.rename"
	MethodSessionNativeList   = "session.native.list"
	MethodSessionNativeDelete = "session.native.delete"
	MethodSessionReplay       = "session.replay"
	MethodSidechatCreate      = "sidechat.create"
	MethodSidechatResume      = "sidechat.resume"
	MethodSidechatClose       = "sidechat.close"
	MethodSessionFork         = "session.fork"
	MethodTurnSteer           = "turn.steer"
	MethodInteractionRespond  = "interaction.respond"
	MethodRuntimeDiscover     = "runtime.discover"
	MethodRuntimeProbe        = "runtime.probe"
	MethodRuntimeInstallPlan  = "runtime.install.plan"
	MethodCustomizationList   = "customization.list"
	MethodCustomizationDetail = "customization.detail"
	MethodAccountQuotaRead    = "account.quota.read"
)

// All 28 canonical gian.proxy capability names.
const (
	CapInputLocalFile            = "input.localFile"
	CapInputLocalImage           = "input.localImage"
	CapInputSkill                = "input.skill"
	CapCatalogResolve            = "catalog.resolve"
	CapCatalogModeSemantics      = "catalog.modeSemantics"
	CapSessionRename             = "session.rename"
	CapSessionNativeList         = "session.native.list"
	CapSessionNativeDelete       = "session.native.delete"
	CapSessionReplay             = "session.replay"
	CapSessionCreateForkBoundary = "session.create.forkBoundaries"
	CapSessionCreateHostBinding  = "session.create.hostBindingProof"
	CapSidechat                  = "sidechat"
	CapSessionFork               = "session.fork"
	CapSessionForkAtTurn         = "session.fork.atTurn"
	CapTurnSteer                 = "turn.steer"
	CapInteraction               = "interaction"
	CapEventReasoning            = "event.reasoning"
	CapEventPlan                 = "event.plan"
	CapEventDiff                 = "event.diff"
	CapEventUsage                = "event.usage"
	CapEventStep                 = "event.step"
	CapEventRequest              = "event.request"
	CapIntegrationMCPStreamable  = "integration.mcp.streamableHttp"
	CapRuntimeDiscover           = "runtime.discover"
	CapRuntimeProbe              = "runtime.probe"
	CapRuntimeInstallPlan        = "runtime.install.plan"
	CapCustomizationList         = "customization.list"
	CapAccountQuotaRead          = "account.quota.read"
)

// All 19 canonical Server -> Host notification methods (runtime.error and
// usage.updated each have two scopes in the protocol schema).
const (
	NotifyTurnStarted          = "turn.started"
	NotifyInputRecorded        = "input.recorded"
	NotifyContentDelta         = "content.delta"
	NotifyContentCompleted     = "content.completed"
	NotifySessionUpdated       = "session.updated"
	NotifyTurnCompleted        = "turn.completed"
	NotifyTurnFailed           = "turn.failed"
	NotifyRuntimeError         = "runtime.error"
	NotifyActivityUpdated      = "activity.updated"
	NotifyStepUpdated          = "step.updated"
	NotifyRequestUpdated       = "request.updated"
	NotifyInteractionRequested = "interaction.requested"
	NotifyInteractionResolved  = "interaction.resolved"
	NotifyPlanUpdated          = "plan.updated"
	NotifyDiffUpdated          = "diff.updated"
	NotifyUsageUpdated         = "usage.updated"
	NotifyCatalogChanged       = "catalog.changed"
	NotifyHistoryChanged       = "history.changed"
)

// All 24 closed domain error codes.
type DomainCode string

const (
	DomainNotInitialized            DomainCode = "NOT_INITIALIZED"
	DomainAlreadyInitialized        DomainCode = "ALREADY_INITIALIZED"
	DomainIncompatibleProtocol      DomainCode = "INCOMPATIBLE_PROTOCOL"
	DomainCapabilityNotSupported    DomainCode = "CAPABILITY_NOT_SUPPORTED"
	DomainSessionNotFound           DomainCode = "SESSION_NOT_FOUND"
	DomainSessionClosed             DomainCode = "SESSION_CLOSED"
	DomainSessionStale              DomainCode = "SESSION_STALE"
	DomainSessionError              DomainCode = "SESSION_ERROR"
	DomainSessionBusy               DomainCode = "SESSION_BUSY"
	DomainTurnNotFound              DomainCode = "TURN_NOT_FOUND"
	DomainInteractionNotFound       DomainCode = "INTERACTION_NOT_FOUND"
	DomainInteractionActionNotFound DomainCode = "INTERACTION_ACTION_NOT_FOUND"
	DomainConfigRequired            DomainCode = "CONFIG_REQUIRED"
	DomainConfigValueInvalid        DomainCode = "CONFIG_VALUE_INVALID"
	DomainConfigBindingInvalid      DomainCode = "CONFIG_BINDING_INVALID"
	DomainNativeSessionNotFound     DomainCode = "NATIVE_SESSION_NOT_FOUND"
	DomainSidechatUnavailable       DomainCode = "SIDECHAT_UNAVAILABLE"
	DomainForkBoundaryUnavailable   DomainCode = "FORK_BOUNDARY_UNAVAILABLE"
	DomainConflict                  DomainCode = "CONFLICT"
	DomainRuntimeUnavailable        DomainCode = "RUNTIME_UNAVAILABLE"
	DomainRuntimeAuthRequired       DomainCode = "RUNTIME_AUTH_REQUIRED"
	DomainRuntimeError              DomainCode = "RUNTIME_ERROR"
	DomainCancelled                 DomainCode = "CANCELLED"
	DomainInternal                  DomainCode = "INTERNAL"
)

// AllDomainCodes lists all 24 canonical domain error codes.
var AllDomainCodes = []DomainCode{
	DomainNotInitialized,
	DomainAlreadyInitialized,
	DomainIncompatibleProtocol,
	DomainCapabilityNotSupported,
	DomainSessionNotFound,
	DomainSessionClosed,
	DomainSessionStale,
	DomainSessionError,
	DomainSessionBusy,
	DomainTurnNotFound,
	DomainInteractionNotFound,
	DomainInteractionActionNotFound,
	DomainConfigRequired,
	DomainConfigValueInvalid,
	DomainConfigBindingInvalid,
	DomainNativeSessionNotFound,
	DomainSidechatUnavailable,
	DomainForkBoundaryUnavailable,
	DomainConflict,
	DomainRuntimeUnavailable,
	DomainRuntimeAuthRequired,
	DomainRuntimeError,
	DomainCancelled,
	DomainInternal,
}

// OptionalMethodCapabilities maps optional RPC methods to their required capability.
var OptionalMethodCapabilities = map[string]string{
	MethodCatalogResolve:      CapCatalogResolve,
	MethodSessionRename:       CapSessionRename,
	MethodSessionNativeList:   CapSessionNativeList,
	MethodSessionNativeDelete: CapSessionNativeDelete,
	MethodSessionReplay:       CapSessionReplay,
	MethodSidechatCreate:      CapSidechat,
	MethodSidechatResume:      CapSidechat,
	MethodSidechatClose:       CapSidechat,
	MethodSessionFork:         CapSessionFork,
	MethodTurnSteer:           CapTurnSteer,
	MethodInteractionRespond:  CapInteraction,
	MethodRuntimeDiscover:     CapRuntimeDiscover,
	MethodRuntimeProbe:        CapRuntimeProbe,
	MethodRuntimeInstallPlan:  CapRuntimeInstallPlan,
	MethodCustomizationList:   CapCustomizationList,
	MethodCustomizationDetail: CapCustomizationList,
	MethodAccountQuotaRead:    CapAccountQuotaRead,
}

// SidechatRejectedSessionMethods are session methods rejected on sidechat IDs.
var SidechatRejectedSessionMethods = map[string]bool{
	MethodSessionGet:     true,
	MethodSessionRename:  true,
	MethodSessionReplay:  true,
	MethodSessionClose:   true,
	MethodCatalogResolve: true,
}

// NegotiateVersion selects the highest version supported by both proxy and host.
func NegotiateVersion(offered []string, supported []string) (string, bool) {
	offeredSet := make(map[string]struct{}, len(offered))
	for _, v := range offered {
		offeredSet[v] = struct{}{}
	}
	for _, v := range supported {
		if _, ok := offeredSet[v]; ok {
			return v, true
		}
	}
	return "", false
}
