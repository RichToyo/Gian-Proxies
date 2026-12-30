package zcode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	maxActivityBytes         = 64 * 1024
	terminalFallbackGrace    = 3 * time.Second
	providerFailureGrace     = 3 * time.Second
	PlanApprovalQuestionText = "Review this implementation plan."
)

// OuterNotification represents an emitted gian.proxy notification.
type OuterNotification struct {
	Method           string
	Params           map[string]any
	Extensions       map[string]any
	BeforeDirectSink func() `json:"-"`
}

// TerminalOutcome reports turn completion/failure to the adapter.
type TerminalOutcome struct {
	Kind         string // "completed" | "failed"
	GianTurnID   string
	NativeTurnID string
}

// ProjectorServices wires a SessionProjector to its owning adapter.
type ProjectorServices struct {
	TraceEvents       bool
	GianSessionID     string
	NativeSessionID   string
	NextSequence      func() int
	Emit              func(OuterNotification)
	OnTerminalWriting func(gianTurnID string)
	OnTerminal        func(TerminalOutcome)
}

// InteractionActionError signals an unadvertised actionId in interaction.respond.
type InteractionActionError struct {
	Message string
}

func (e *InteractionActionError) Error() string {
	return e.Message
}

// PendingInteractionEntry holds an open interaction and its native answer builder.
type PendingInteractionEntry struct {
	InteractionID string
	GianTurnID    string
	Respond       func(actionID string, values map[string]any) (map[string]any, error)
}

// TurnUsage stores inclusive token counters for one call or turn.
type TurnUsage struct {
	InputTokens       int64
	OutputTokens      int64
	CachedInputTokens int64
	TotalTokens       int64
	Seen              bool
}

var (
	internalSessionEventTypes = map[string]bool{
		"model_request_started":   true,
		"model_request_completed": true,
		"model_request_failed":    true,
		"model_retry_scheduled":   true,
		"model_stream_stalled":    true,
	}
	planToolNames = map[string]bool{
		"TodoWrite":  true,
		"UpdatePlan": true,
	}
	planStatusMap = map[string]string{
		"pending":     "pending",
		"in_progress": "in_progress",
		"completed":   "completed",
	}
	authErrorCodes = map[string]bool{
		"project_token_login_required":          true,
		"project_token_account_required":        true,
		"unauthorized":                          true,
		"authentication_error":                  true,
		"authentication_failed":                 true,
		"invalid_api_key":                       true,
		"missing_api_key":                       true,
		"credential_secure_storage_unavailable": true,
		"zcode_credential_decrypt_failed":       true,
	}
	authProviderCodes = map[string]bool{
		"1000": true,
		"1001": true,
		"1002": true,
		"1003": true,
		"1004": true,
	}
	authErrorTextRe = regexp.MustCompile(`(?i)\b(?:invalid|incorrect|missing|expired|revoked|no)\b[^.\n]{0,40}\b(?:api[ _-]?key|access token|token|credentials?)\b|\bunauthori[sz]ed\b|\bauthentication (?:failed|required|error)\b|\bnot (?:signed|logged) in\b|\blogin(?:_| )required\b`)
	keyPrefixRe     = regexp.MustCompile(`\b(?:sk|pk|ak|rk)-[A-Za-z0-9_-]{8,}`)
	longTokenRe     = regexp.MustCompile(`[A-Za-z0-9_-]{40,}`)

	resultTypeStopReasons = map[string]string{
		"success":              "completed",
		"cancelled":            "cancelled",
		"error_max_turns":      "limit_reached",
		"error_max_budget":     "limit_reached",
		"error_max_tool_calls": "limit_reached",
	}
)

func eventIDFor(parts []any) string {
	all := make([]any, 0, len(parts)+1)
	all = append(all, PluginID)
	all = append(all, parts...)
	raw, _ := proxysdk.MarshalCompactJSON(all)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:32]
}

// TerminalEventIDFor derives a stable terminal eventId shared across live and replay.
func TerminalEventIDFor(nativeSessionID, nativeTurnID, method string) string {
	return eventIDFor([]any{nativeSessionID, nativeTurnID, method})
}

func boundedValue(v any) (any, bool) {
	raw, _ := proxysdk.MarshalCompactJSON(v)
	if len(raw) <= maxActivityBytes {
		return v, false
	}
	preview := string(raw)
	if s, ok := v.(string); ok {
		preview = s
	}
	preview = proxysdk.TruncateUTF8Bytes(preview, 2000)
	return map[string]any{
		"truncated":     true,
		"originalBytes": len(raw),
		"preview":       preview,
	}, true
}

// UsageFromNative normalizes ZCode ModelUsage / ModelUsageSummary counters.
func UsageFromNative(v any) *TurnUsage {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	input, hasIn := nonNegInt64(m["inputTokens"])
	output, hasOut := nonNegInt64(m["outputTokens"])
	total, hasTot := nonNegInt64(m["totalTokens"])
	cacheRead, hasCR := nonNegInt64(m["cacheReadTokens"])
	if !hasCR {
		cacheRead, hasCR = nonNegInt64(m["cacheTokens"])
	}
	cacheWrite, _ := nonNegInt64(m["cacheWriteTokens"])
	if !hasIn && !hasOut && !hasTot && !hasCR {
		return nil
	}
	var incIn int64
	if hasIn {
		incIn = input
	} else if hasTot {
		incIn = total - output
		if incIn < 0 {
			incIn = 0
		}
	} else {
		incIn = cacheRead + cacheWrite
	}
	tot := total
	if !hasTot {
		tot = incIn + output
	}
	return &TurnUsage{
		InputTokens:       incIn,
		OutputTokens:      output,
		CachedInputTokens: cacheRead,
		TotalTokens:       tot,
		Seen:              true,
	}
}

// ContextTokensOf returns context occupancy for one model call.
func ContextTokensOf(u TurnUsage) int64 {
	if used := u.InputTokens + u.OutputTokens; used > 0 {
		return used
	}
	return u.TotalTokens
}

func addUsage(dst *TurnUsage, src TurnUsage) {
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CachedInputTokens += src.CachedInputTokens
	dst.TotalTokens += src.TotalTokens
	dst.Seen = true
}

// UsageDeltaData formats a per-turn conversation delta usage payload.
func UsageDeltaData(u TurnUsage) map[string]any {
	cached := u.CachedInputTokens
	if cached > u.InputTokens {
		cached = u.InputTokens
	}
	return map[string]any{
		"conversation": map[string]any{
			"mode":              "delta",
			"inputTokens":       u.InputTokens,
			"outputTokens":      u.OutputTokens,
			"cachedInputTokens": cached,
			"totalTokens":       u.TotalTokens,
		},
	}
}

// MapTodoSteps normalizes native TodoWrite/UpdatePlan items.
func MapTodoSteps(todos []any) []map[string]any {
	steps := make([]map[string]any, 0, len(todos))
	for i, raw := range todos {
		tm, _ := raw.(map[string]any)
		content, _ := tm["content"].(string)
		if content == "" {
			continue
		}
		st := "pending"
		if rawSt, ok := tm["status"].(string); ok {
			if mapped, exists := planStatusMap[rawSt]; exists {
				st = mapped
			}
		}
		steps = append(steps, map[string]any{
			"id":     fmt.Sprintf("step-%d", i),
			"text":   content,
			"status": st,
		})
	}
	return steps
}

// RenderUnifiedDiff formats jsdiff structuredPatch hunks as a unified diff.
func RenderUnifiedDiff(path string, hunks []any) string {
	lines := []string{"--- a/" + path, "+++ b/" + path}
	for _, rh := range hunks {
		hm, _ := rh.(map[string]any)
		oldStart, _ := asInt(hm["oldStart"])
		oldLines, _ := asInt(hm["oldLines"])
		newStart, _ := asInt(hm["newStart"])
		newLines, _ := asInt(hm["newLines"])
		lines = append(lines, fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, oldLines, newStart, newLines))
		if rawLines, ok := hm["lines"].([]any); ok {
			for _, rl := range rawLines {
				if s, ok := rl.(string); ok {
					lines = append(lines, s)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func cleanTextField(v any, limit int) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = proxysdk.TruncateUTF8Bytes(s, limit)
	s = proxysdk.RedactSensitiveText(s)
	s = keyPrefixRe.ReplaceAllString(s, proxysdk.RedactedPlaceholder)
	s = longTokenRe.ReplaceAllString(s, proxysdk.RedactedPlaceholder)
	return s
}

// DescribeNativeTurnError maps ZCode TurnError payloads into domain error details.
func DescribeNativeTurnError(errObj map[string]any, turnPhase string) (string, string, bool, map[string]any) {
	attr, _ := errObj["attribution"].(map[string]any)
	nativeMsg := cleanTextField(errObj["message"], 2000)
	if nativeMsg == "" {
		nativeMsg = "ZCode turn failed."
	}
	underlying := cleanTextField(errObj["underlyingErrorMessage"], 2000)
	msg := nativeMsg
	if underlying != "" && !strings.Contains(nativeMsg, underlying) {
		msg = fmt.Sprintf("%s (%s)", nativeMsg, underlying)
	}
	errType := cleanTextField(errObj["type"], 200)
	errCode := cleanTextField(errObj["code"], 200)
	providerCode := cleanTextField(attr["providerErrorCode"], 64)
	statusCode, hasStatus := asInt(attr["statusCode"])
	details := map[string]any{}
	if errType != "" {
		details["nativeType"] = errType
	}
	if errCode != "" {
		details["nativeCode"] = errCode
	}
	if providerCode != "" {
		details["providerCode"] = providerCode
	}
	if hasStatus {
		details["statusCode"] = statusCode
	}
	if turnPhase != "" {
		details["turnPhase"] = turnPhase
	}
	if pid := cleanTextField(attr["providerId"], 200); pid != "" {
		details["providerId"] = pid
	}
	if mid := cleanTextField(attr["modelId"], 200); mid != "" {
		details["modelId"] = mid
	}

	lowType := strings.ToLower(errType)
	lowCode := strings.ToLower(errCode)
	keychain := lowType == "credential_secure_storage_unavailable" || lowCode == "credential_secure_storage_unavailable"
	auth := keychain ||
		authErrorCodes[lowType] ||
		authErrorCodes[lowCode] ||
		(hasStatus && statusCode == 401) ||
		(providerCode != "" && authProviderCodes[providerCode]) ||
		authErrorTextRe.MatchString(nativeMsg+"\n"+underlying+"\n"+cleanTextField(errObj["detail"], 2000))

	if auth {
		if keychain {
			return string(proxysdk.DomainRuntimeAuthRequired),
				fmt.Sprintf("ZCode could not read its credential key from the macOS Keychain: %s Allow access to the \"ZCode Credential Encryption\" Keychain item when macOS asks (Always Allow avoids repeat prompts), or sign in again with `zcode login`, then retry.", msg),
				false, details
		}
		return string(proxysdk.DomainRuntimeAuthRequired),
			fmt.Sprintf("ZCode provider rejected the credentials or no provider is configured: %s Configure OPENAI_API_KEY or fix the API key of the selected provider in the ZCode home (v2/provider_config.json), or sign in with `zcode login`, then retry.", msg),
			false, details
	}
	retryable := false
	if r, ok := errObj["retryable"].(bool); ok {
		retryable = r
	} else if r, ok := attr["retryable"].(bool); ok {
		retryable = r
	}
	return string(proxysdk.DomainRuntimeError), msg, retryable, details
}

type openContent struct {
	contentID string
	kind      string
	text      string
}

type openActivity struct {
	activityID string
	title      string
	toolName   string
	input      any
	status     string
}

type activeTurnState struct {
	gianTurnID            string
	nativeTurnID          string
	assistantID           string
	interruptAccepted     bool
	foregroundExecutionID string
	startedEmitted        bool
	callUsage             TurnUsage
	summaryUsage          *TurnUsage
}

// Some stream deltas precede even the first native turn ID. Do not bind a
// fallback as the native ID: a later start or terminal must still match.
func (t *activeTurnState) sourceID() string {
	if t.assistantID != "" {
		return t.assistantID
	}
	if t.nativeTurnID != "" {
		return t.nativeTurnID
	}
	return t.gianTurnID
}

type queuedEmit struct {
	beforeEmit func()
	notif      *OuterNotification
	outcome    *TerminalOutcome
}

// SessionProjector translates ZCode session/event and computer-use/operation-event
// notifications into canonical gian.proxy/2.1-2.3 notifications.
type SessionProjector struct {
	mu                    sync.Mutex
	services              ProjectorServices
	streamID              string
	seenNativeEvents      map[string]bool
	seenOrder             []string
	lastNativeSeq         int
	openContent           map[string]*openContent
	openContentOrder      []string
	openActivities        map[string]*openActivity
	openActivityOrder     []string
	pendingInteractions   map[string]*PendingInteractionEntry
	pendingInterOrder     []string
	activeTurn            *activeTurnState
	finishedNativeTurns   map[string]bool
	finishedOrder         []string
	terminalSent          bool
	observedTextContent   bool
	lastPlanFingerprint   string
	terminalFallbackTimer *time.Timer
	providerFailureTimer  *time.Timer
	providerFailureHint   *InnerRuntimeFailure
	emitQueue             []queuedEmit
	emitFlushing          bool
}

// NewSessionProjector creates a SessionProjector for one attached session.
func NewSessionProjector(services ProjectorServices) *SessionProjector {
	return &SessionProjector{
		services:            services,
		seenNativeEvents:    make(map[string]bool),
		openContent:         make(map[string]*openContent),
		openActivities:      make(map[string]*openActivity),
		pendingInteractions: make(map[string]*PendingInteractionEntry),
		finishedNativeTurns: make(map[string]bool),
	}
}

// SetStreamID updates the current outer streamId.
func (p *SessionProjector) SetStreamID(streamID string) {
	p.mu.Lock()
	p.streamID = streamID
	p.mu.Unlock()
}

// StreamID returns the current outer streamId.
func (p *SessionProjector) StreamID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streamID
}

// BindTurn binds a Gian turnId ahead of sendText admission.
func (p *SessionProjector) BindTurn(gianTurnID, nativeTurnID string) {
	p.mu.Lock()
	p.activeTurn = &activeTurnState{
		gianTurnID:   gianTurnID,
		nativeTurnID: nativeTurnID,
	}
	p.terminalSent = false
	p.observedTextContent = false
	p.mu.Unlock()
}

// ClearTurn unbinds the active turn if sendText was rejected.
func (p *SessionProjector) ClearTurn() {
	p.mu.Lock()
	p.activeTurn = nil
	p.mu.Unlock()
}

// MarkInterruptAccepted marks that our turn.interrupt was sent/accepted.
func (p *SessionProjector) MarkInterruptAccepted() {
	p.mu.Lock()
	if p.activeTurn != nil {
		p.activeTurn.interruptAccepted = true
	}
	p.mu.Unlock()
}

// ClearInterruptRequest clears interruptAccepted when stop was rejected.
func (p *SessionProjector) ClearInterruptRequest() {
	p.mu.Lock()
	if p.activeTurn != nil {
		p.activeTurn.interruptAccepted = false
	}
	p.mu.Unlock()
}

// ActiveGianTurnID returns the active Gian turnId or "".
func (p *SessionProjector) ActiveGianTurnID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activeTurn == nil {
		return ""
	}
	return p.activeTurn.gianTurnID
}

// ActiveNativeTurnID returns the active native turnId or "".
func (p *SessionProjector) ActiveNativeTurnID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activeTurn == nil {
		return ""
	}
	return p.activeTurn.nativeTurnID
}

// ActiveForegroundExecutionID returns the current foregroundExecutionId guard.
func (p *SessionProjector) ActiveForegroundExecutionID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activeTurn == nil {
		return ""
	}
	return p.activeTurn.foregroundExecutionID
}

// TryResolveInteraction atomically claims and resolves interactionID ONLY if
// the expected turn is still active, non-terminal, and interactionID has not
// already been resolved by terminalization or another responder. If claimed, it
// enqueues interaction.resolved(submitted) with the authoritative non-empty
// sourceTurnId into the FIFO emit queue and returns true; otherwise it emits
// nothing and returns false.
func (p *SessionProjector) TryResolveInteraction(
	interactionID, expectedGianTurnID, responseID, actionID string,
) bool {
	p.mu.Lock()
	if p.terminalSent || p.activeTurn == nil || p.activeTurn.gianTurnID != expectedGianTurnID {
		p.mu.Unlock()
		return false
	}
	if _, exists := p.pendingInteractions[interactionID]; !exists {
		p.mu.Unlock()
		return false
	}
	nativeTurnID := p.activeTurn.nativeTurnID
	if nativeTurnID == "" {
		p.mu.Unlock()
		return false
	}
	delete(p.pendingInteractions, interactionID)
	notif := OuterNotification{
		Method: proxysdk.NotifyInteractionResolved,
		Params: map[string]any{
			"eventId":      "resolved-" + responseID,
			"sessionId":    p.services.GianSessionID,
			"streamId":     p.streamID,
			"sequence":     p.services.NextSequence(),
			"turnId":       expectedGianTurnID,
			"sourceTurnId": p.activeTurn.sourceID(),
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"interactionId": interactionID,
				"outcome":       "submitted",
				"actionId":      actionID,
			},
		},
	}
	p.enqueueAndFlushLocked([]OuterNotification{notif}, nil)
	return true
}

// enqueueAndFlushLocked appends notifications (and any terminal outcome) to the
// projector's FIFO emit queue under p.mu, releases p.mu, and drains queued items
// strictly in sequence order without holding p.mu during callbacks.
func (p *SessionProjector) enqueueAndFlushLocked(notifs []OuterNotification, outcome *TerminalOutcome) {
	p.enqueueWithHookAndFlushLocked(nil, notifs, outcome)
}

// enqueueWithHookAndFlushLocked appends an optional pre-emit hook, notifications,
// and any terminal outcome to the projector's single FIFO emit queue under p.mu,
// releases p.mu, and drains strictly sequentially so concurrent or reentrant
// emissions can never overtake earlier assigned sequences.
func (p *SessionProjector) enqueueWithHookAndFlushLocked(beforeEmit func(), notifs []OuterNotification, outcome *TerminalOutcome) {
	if beforeEmit == nil && len(notifs) == 0 && outcome == nil {
		p.mu.Unlock()
		return
	}
	if beforeEmit != nil {
		p.emitQueue = append(p.emitQueue, queuedEmit{beforeEmit: beforeEmit})
	}
	for i := range notifs {
		n := notifs[i]
		// Always emit the terminal turn.completed/turn.failed notification BEFORE
		// running OnTerminal (which marks the session idle), so a concurrent
		// session.close cannot succeed early and suppress the terminal event.
		// Attach OnTerminalWriting to the terminal notification so a Host reacting
		// immediately to the written wire frame never hits a transient SESSION_BUSY.
		if outcome != nil && i == len(notifs)-1 && p.services.OnTerminalWriting != nil {
			turnID := outcome.GianTurnID
			onWriting := p.services.OnTerminalWriting
			n.BeforeDirectSink = func() { onWriting(turnID) }
		}
		p.emitQueue = append(p.emitQueue, queuedEmit{notif: &n})
	}
	if outcome != nil {
		o := *outcome
		p.emitQueue = append(p.emitQueue, queuedEmit{outcome: &o})
	}
	if p.emitFlushing {
		p.mu.Unlock()
		return
	}
	p.emitFlushing = true
	for {
		if len(p.emitQueue) == 0 {
			p.emitFlushing = false
			p.mu.Unlock()
			return
		}
		batch := p.emitQueue
		p.emitQueue = nil
		p.mu.Unlock()

		for _, item := range batch {
			if item.beforeEmit != nil {
				item.beforeEmit()
			}
			if item.notif != nil && p.services.Emit != nil {
				p.services.Emit(*item.notif)
			}
			if item.outcome != nil && p.services.OnTerminal != nil {
				p.services.OnTerminal(*item.outcome)
			}
		}

		p.mu.Lock()
	}
}

// Dispose cancels watchdog timers when the session detaches.
func (p *SessionProjector) Dispose() {
	p.mu.Lock()
	p.clearTimersLocked()
	p.mu.Unlock()
}

func (p *SessionProjector) clearTimersLocked() {
	if p.terminalFallbackTimer != nil {
		p.terminalFallbackTimer.Stop()
		p.terminalFallbackTimer = nil
	}
	if p.providerFailureTimer != nil {
		p.providerFailureTimer.Stop()
		p.providerFailureTimer = nil
	}
}

// NoteProviderFailure arms the stderr ProviderBusinessError fallback watchdog.
func (p *SessionProjector) NoteProviderFailure(failure InnerRuntimeFailure, grace time.Duration) {
	if grace <= 0 {
		grace = providerFailureGrace
	}
	p.mu.Lock()
	if p.activeTurn == nil || p.terminalSent {
		p.mu.Unlock()
		return
	}
	f := failure
	p.providerFailureHint = &f
	if p.providerFailureTimer != nil {
		p.providerFailureTimer.Stop()
	}
	p.providerFailureTimer = time.AfterFunc(grace, func() {
		p.FinalizeTurn("error_during_execution", map[string]any{"runtimeFailure": &f})
	})
	p.mu.Unlock()
}

// FinalizeInterruptedLocally ends the active turn as interrupted if stop never yielded a terminal.
func (p *SessionProjector) FinalizeInterruptedLocally() bool {
	p.mu.Lock()
	if p.activeTurn == nil || p.terminalSent {
		p.mu.Unlock()
		return false
	}
	p.activeTurn.interruptAccepted = true
	p.mu.Unlock()
	p.FinalizeTurn("cancelled", map[string]any{})
	return true
}

// HandleNotification consumes one ZCode inner notification.
func (p *SessionProjector) HandleNotification(method string, params map[string]any) bool {
	switch method {
	case "session/event":
		p.handleSessionEvent(params)
		return true
	case "computer-use/operation-event":
		p.handleOperationEvent(params)
		return true
	default:
		return false
	}
}

func (p *SessionProjector) handleSessionEvent(params map[string]any) {
	p.mu.Lock()
	if seq, ok := asInt(params["seq"]); ok && seq > p.lastNativeSeq {
		p.lastNativeSeq = seq
	}
	nativeEventID, _ := params["eventId"].(string)
	payload, _ := params["payload"].(map[string]any)
	if payload == nil {
		payload = map[string]any{}
	}
	kind, _ := payload["kind"].(string)
	eventType, _ := params["type"].(string)
	if eventType == "" {
		eventType, _ = payload["type"].(string)
	}
	if p.activeTurn != nil {
		if fg, ok := payload["foregroundExecutionId"].(string); ok && fg != "" {
			p.activeTurn.foregroundExecutionID = fg
		}
	}
	if nativeEventID != "" {
		if p.seenNativeEvents[nativeEventID] {
			p.mu.Unlock()
			return
		}
		p.seenNativeEvents[nativeEventID] = true
		p.seenOrder = append(p.seenOrder, nativeEventID)
		if len(p.seenOrder) > 5000 {
			for _, old := range p.seenOrder[:2500] {
				delete(p.seenNativeEvents, old)
			}
			p.seenOrder = p.seenOrder[2500:]
		}
	}
	envelopeTurnID, _ := params["turnId"].(string)
	if envelopeTurnID != "" && p.finishedNativeTurns[envelopeTurnID] {
		p.mu.Unlock()
		return
	}
	if p.providerFailureTimer != nil {
		p.providerFailureTimer.Stop()
		p.providerFailureTimer = nil
	}

	var out []OuterNotification
	var termOutcome *TerminalOutcome

	if kind != "" {
		if !p.acceptsTurnLocked(envelopeTurnID) {
			p.mu.Unlock()
			return
		}
		if kind == "text_start" || kind == "text_delta" || kind == "text_end" {
			if id := strField(payload, "assistantMessageId"); strings.HasPrefix(id, "msg_") {
				p.activeTurn.assistantID = id
			}
		}
		out = p.ensureTurnStartedLocked(nativeEventID)
		out = append(out, p.handleStreamPayloadLocked(nativeEventID, kind, payload)...)
		p.enqueueAndFlushLocked(out, nil)
		return
	}

	if eventType == "turn.failed" || (payload["error"] != nil && strField(payload, "turnPhase") != "") {
		if p.acceptsTurnLocked(envelopeTurnID) {
			out = append(out, p.ensureTurnStartedLocked(nativeEventID)...)
			errObj, _ := payload["error"].(map[string]any)
			details := map[string]any{"nativeError": errObj}
			if tp, ok := payload["turnPhase"].(string); ok {
				details["turnPhase"] = tp
			}
			var termNotifs []OuterNotification
			termNotifs, termOutcome = p.finalizeTurnLocked("turn_failed", details)
			out = append(out, termNotifs...)
		}
		p.enqueueAndFlushLocked(out, termOutcome)
		return
	}

	if resultType, ok := payload["resultType"].(string); ok {
		if p.acceptsTurnLocked(envelopeTurnID) {
			out = append(out, p.ensureTurnStartedLocked(nativeEventID)...)
			out = append(out, p.emitTerminalTextIfNeededLocked(payload["response"])...)
			if summary := UsageFromNative(payload["usage"]); summary != nil && p.activeTurn != nil {
				p.activeTurn.summaryUsage = summary
			}
			var termNotifs []OuterNotification
			termNotifs, termOutcome = p.finalizeTurnLocked(resultType, payload)
			out = append(out, termNotifs...)
		}
		p.enqueueAndFlushLocked(out, termOutcome)
		return
	}

	if _, hasStop := payload["stopReason"].(string); hasStop && payload["usage"] != nil {
		if !p.acceptsTurnLocked(envelopeTurnID) {
			p.mu.Unlock()
			return
		}
		out = p.ensureTurnStartedLocked(nativeEventID)
		out = append(out, p.emitTerminalTextIfNeededLocked(payload["content"])...)
		out = append(out, p.handleMessageCompletedLocked(nativeEventID, payload)...)
		p.enqueueAndFlushLocked(out, nil)
		return
	}

	if eventType == "session.updated" {
		if strField(payload, "childSessionId") != "" && p.acceptsTurnLocked(envelopeTurnID) {
			out = p.ensureTurnStartedLocked(nativeEventID)
			out = append(out, p.handleSubagentFactLocked(nativeEventID, payload)...)
		}
		p.enqueueAndFlushLocked(out, nil)
		return
	}
	if eventType == "session.resumed" || eventType == "session.created" {
		p.mu.Unlock()
		return
	}
	if strings.HasPrefix(eventType, "turn.steer") {
		if p.acceptsTurnLocked(envelopeTurnID) {
			out = p.ensureTurnStartedLocked(nativeEventID)
			out = append(out, p.handleSteerEventLocked(eventType, nativeEventID, payload)...)
		}
		p.enqueueAndFlushLocked(out, nil)
		return
	}
	if internalSessionEventTypes[eventType] {
		p.mu.Unlock()
		return
	}
	if _, hasTN := payload["toolName"].(string); hasTN || strField(payload, "tool") != "" {
		if !p.acceptsTurnLocked(envelopeTurnID) {
			p.mu.Unlock()
			return
		}
		out = p.ensureTurnStartedLocked(nativeEventID)
		out = append(out, p.handleToolLifecycleLocked(nativeEventID, payload)...)
		p.enqueueAndFlushLocked(out, nil)
		return
	}
	if _, hasTitle := payload["title"].(string); hasTitle {
		p.mu.Unlock()
		return
	}
	if _, hasTurnNum := asInt(payload["turnNumber"]); hasTurnNum {
		if _, hasIn := payload["input"].(string); hasIn {
			p.mu.Unlock()
			return
		}
	}

	out = p.emitGenericActivityLocked("payload:unknown", nativeEventID, payload)
	p.enqueueAndFlushLocked(out, nil)
}

func (p *SessionProjector) makeTurnEventLocked(method, sourceIdentity string, data map[string]any) *OuterNotification {
	if p.activeTurn == nil || !p.activeTurn.startedEmitted {
		return nil
	}
	return &OuterNotification{
		Method: method,
		Params: map[string]any{
			"eventId":      eventIDFor([]any{p.services.NativeSessionID, sourceIdentity + ":" + method, "turn-envelope"}),
			"sessionId":    p.services.GianSessionID,
			"streamId":     p.streamID,
			"sequence":     p.services.NextSequence(),
			"turnId":       p.activeTurn.gianTurnID,
			"sourceTurnId": p.activeTurn.sourceID(),
			"emittedAt":    NowISO(),
			"data":         data,
		},
	}
}

func (p *SessionProjector) handleStreamPayloadLocked(nativeEventID, kind string, payload map[string]any) []OuterNotification {
	sourceID := nativeEventID
	if sourceID == "" {
		sourceID = fmt.Sprintf("seq:%d", p.lastNativeSeq)
	}
	switch kind {
	case "text_start", "reasoning_start":
		contentID := strField(payload, "assistantMessageId")
		if contentID == "" {
			contentID = "assistant"
		}
		ck := "reasoning"
		if kind == "text_start" {
			ck = "text"
			p.observedTextContent = true
		}
		if _, exists := p.openContent[contentID]; !exists {
			p.openContentOrder = append(p.openContentOrder, contentID)
		}
		p.openContent[contentID] = &openContent{contentID: contentID, kind: ck, text: ""}
		if n := p.makeTurnEventLocked(proxysdk.NotifyContentDelta, sourceID, map[string]any{
			"contentId": contentID,
			"kind":      ck,
			"delta":     "",
		}); n != nil {
			return []OuterNotification{*n}
		}
		return nil
	case "text_delta", "reasoning_delta":
		contentID := strField(payload, "assistantMessageId")
		if contentID == "" {
			contentID = "assistant"
		}
		delta, _ := payload["delta"].(string)
		ck := "reasoning"
		if kind == "text_delta" {
			ck = "text"
			p.observedTextContent = true
		}
		existing := p.openContent[contentID]
		if existing == nil {
			existing = &openContent{contentID: contentID, kind: ck}
			p.openContent[contentID] = existing
			p.openContentOrder = append(p.openContentOrder, contentID)
		}
		existing.text += delta
		if n := p.makeTurnEventLocked(proxysdk.NotifyContentDelta, sourceID, map[string]any{
			"contentId": contentID,
			"kind":      existing.kind,
			"delta":     delta,
		}); n != nil {
			return []OuterNotification{*n}
		}
		return nil
	case "text_end", "reasoning_end":
		contentID := strField(payload, "assistantMessageId")
		if contentID == "" {
			contentID = "assistant"
		}
		ck := "reasoning"
		if kind == "text_end" {
			ck = "text"
			p.observedTextContent = true
		}
		text, _ := payload["content"].(string)
		if existing := p.openContent[contentID]; existing != nil {
			text = existing.text
			delete(p.openContent, contentID)
		}
		if n := p.makeTurnEventLocked(proxysdk.NotifyContentCompleted, sourceID, map[string]any{
			"contentId": contentID,
			"kind":      ck,
			"content":   text,
		}); n != nil {
			return []OuterNotification{*n}
		}
		return nil
	case "tool_call", "result":
		return p.handleToolLifecycleLocked(nativeEventID, payload)
	case "error":
		if strField(payload, "toolCallId") != "" {
			cp := make(map[string]any, len(payload)+1)
			for k, v := range payload {
				cp[k] = v
			}
			cp["status"] = "failed"
			return p.handleToolLifecycleLocked(nativeEventID, cp)
		}
		return p.emitGenericActivityLocked("stream:error", nativeEventID, payload)
	case "batch", "tool_result", "tool_error", "scheduled", "started", "progress",
		"start", "finish", "tool_input_start", "tool_input_delta", "tool_input_end":
		return nil
	default:
		return p.emitGenericActivityLocked("payload:"+kind, nativeEventID, payload)
	}
}

func (p *SessionProjector) handleToolLifecycleLocked(nativeEventID string, payload map[string]any) []OuterNotification {
	toolCallID := strField(payload, "toolCallId")
	if toolCallID == "" {
		toolCallID = strField(payload, "callID")
	}
	toolName := strField(payload, "toolName")
	if toolName == "" {
		toolName = strField(payload, "tool")
	}
	if toolName == "" {
		toolName = strField(payload, "name")
	}
	if toolCallID == "" {
		return p.emitGenericActivityLocked("tool:unidentified", nativeEventID, payload)
	}

	if planToolNames[toolName] {
		input, _ := payload["input"].(map[string]any)
		todos, _ := input["todos"].([]any)
		return p.emitPlanUpdatedLocked(todos)
	}

	existing := p.openActivities[toolCallID]
	status := strField(payload, "status")
	sourceID := nativeEventID
	if sourceID == "" {
		sourceID = fmt.Sprintf("%s:%d", toolCallID, p.lastNativeSeq)
	}

	if status == "completed" || status == "failed" || payload["result"] != nil {
		var out []OuterNotification
		resMap, _ := payload["result"].(map[string]any)
		if resMap == nil {
			resMap, _ = payload["output"].(map[string]any)
		}
		if resMap != nil {
			if patch, ok := resMap["structuredPatch"].([]any); ok && len(patch) > 0 {
				if fp, ok2 := resMap["filePath"].(string); ok2 && fp != "" {
					out = append(out, p.emitDiffUpdatedLocked(toolCallID, fp, patch, resMap)...)
				}
			}
		}
		actStatus := "succeeded"
		if status == "failed" || (resMap != nil && resMap["success"] == false) {
			actStatus = "failed"
		}
		var rawOut any = resMap
		if resMap != nil {
			if c, ok := resMap["content"]; ok {
				rawOut = c
			} else if o, ok := resMap["output"]; ok {
				rawOut = o
			}
		} else if payload["result"] != nil {
			rawOut = payload["result"]
		}
		boundedOut, trunc := boundedValue(proxysdk.RedactToolValue(rawOut))
		effName := toolName
		if effName == "" && existing != nil {
			effName = existing.toolName
		}
		if effName == "" {
			effName = "tool"
		}
		title := effName
		if existing != nil && existing.title != "" {
			title = existing.title
		}
		presData := map[string]any{"name": effName, "output": boundedOut}
		if existing != nil && existing.input != nil {
			presData["input"] = existing.input
		}
		actData := map[string]any{
			"activityId":   toolCallID,
			"kind":         "tool:" + effName,
			"title":        title,
			"status":       actStatus,
			"presentation": map[string]any{"type": "tool", "data": presData},
		}
		if trunc {
			actData["details"] = map[string]any{"truncated": true}
		}
		if n := p.makeTurnEventLocked(proxysdk.NotifyActivityUpdated, sourceID+":terminal", actData); n != nil {
			out = append(out, *n)
		}
		delete(p.openActivities, toolCallID)
		return out
	}

	var inputVal any
	if payload["input"] != nil {
		inputVal, _ = boundedValue(proxysdk.RedactToolValue(payload["input"]))
	} else if existing != nil {
		inputVal = existing.input
	}
	effName := toolName
	if effName == "" && existing != nil {
		effName = existing.toolName
	}
	if effName == "" {
		effName = "tool"
	}
	title := effName
	if existing != nil && existing.title != "" {
		title = existing.title
	}
	if existing == nil {
		p.openActivityOrder = append(p.openActivityOrder, toolCallID)
	}
	p.openActivities[toolCallID] = &openActivity{
		activityID: toolCallID,
		title:      title,
		toolName:   effName,
		input:      inputVal,
		status:     "running",
	}
	presData := map[string]any{"name": effName}
	if inputVal != nil {
		presData["input"] = inputVal
	}
	if n := p.makeTurnEventLocked(proxysdk.NotifyActivityUpdated, sourceID, map[string]any{
		"activityId":   toolCallID,
		"kind":         "tool:" + effName,
		"title":        title,
		"status":       "running",
		"presentation": map[string]any{"type": "tool", "data": presData},
	}); n != nil {
		return []OuterNotification{*n}
	}
	return nil
}

func (p *SessionProjector) emitPlanUpdatedLocked(todos []any) []OuterNotification {
	steps := MapTodoSteps(todos)
	fpRaw, _ := proxysdk.MarshalCompactJSON(steps)
	fp := string(fpRaw)
	if fp == p.lastPlanFingerprint {
		return nil
	}
	p.lastPlanFingerprint = fp
	if p.activeTurn == nil {
		return nil
	}
	lastID := "none"
	if len(steps) > 0 {
		lastID, _ = steps[len(steps)-1]["id"].(string)
	}
	src := fmt.Sprintf("plan:%d:%d:%s", len(fp), len(steps), lastID)
	if n := p.makeTurnEventLocked(proxysdk.NotifyPlanUpdated, src, map[string]any{
		"planId": "zcode:todos:" + p.services.NativeSessionID,
		"title":  "Plan",
		"steps":  steps,
	}); n != nil {
		return []OuterNotification{*n}
	}
	return nil
}

func (p *SessionProjector) emitDiffUpdatedLocked(toolCallID, filePath string, hunks []any, resMap map[string]any) []OuterNotification {
	if p.activeTurn == nil {
		return nil
	}
	diff := RenderUnifiedDiff(filePath, hunks)
	truncated := len(diff) > maxActivityBytes
	outDiff := diff
	if truncated && len(outDiff) > 16000 {
		outDiff = proxysdk.TruncateUTF8Bytes(outDiff, 16000)
	}
	status := "modified"
	var before any = resMap["originalFile"]
	if before == nil {
		before = resMap["oldString"]
	}
	if before == nil {
		before = resMap["before"]
	}
	if before == nil {
		before = ""
	}
	if s, ok := before.(string); ok && s == "" {
		status = "added"
	}
	src := fmt.Sprintf("%s:diff:%d:%d", toolCallID, len(hunks), len(diff))
	if n := p.makeTurnEventLocked(proxysdk.NotifyDiffUpdated, src, map[string]any{
		"diffId":    toolCallID,
		"diff":      outDiff,
		"truncated": truncated,
		"files":     []map[string]any{{"path": filePath, "status": status}},
	}); n != nil {
		return []OuterNotification{*n}
	}
	return nil
}

func (p *SessionProjector) handleSubagentFactLocked(nativeEventID string, payload map[string]any) []OuterNotification {
	childSessionID := strField(payload, "childSessionId")
	if childSessionID == "" {
		return nil
	}
	agentID := strField(payload, "agentId")
	if agentID == "" {
		agentID = childSessionID
	}
	agentType := strField(payload, "agentType")
	if agentType == "" {
		agentType = "subagent"
	}
	title := strField(payload, "description")
	if title == "" {
		title = agentType
	}
	var state string
	switch payload["status"] {
	case "running":
		state = "running"
	case "completed", "success":
		state = "completed"
	case "failed", "lost", "error":
		state = "failed"
	case "cancelled", "interrupted":
		state = "interrupted"
	default:
		return nil
	}
	actStatus := "cancelled"
	switch state {
	case "running":
		actStatus = "running"
	case "completed":
		actStatus = "succeeded"
	case "failed":
		actStatus = "failed"
	}
	src := nativeEventID
	if src == "" {
		src = fmt.Sprintf("%s:%v:%d", childSessionID, payload["status"], p.lastNativeSeq)
	}
	presData := map[string]any{
		"agentId": childSessionID,
		"state":   state,
	}
	if agentID != childSessionID {
		presData["nativeAgentId"] = agentID
	}
	if parentTC := strField(payload, "parentToolCallId"); parentTC != "" {
		presData["parentToolCallId"] = parentTC
	}
	if n := p.makeTurnEventLocked(proxysdk.NotifyActivityUpdated, src+":subagent", map[string]any{
		"activityId":   childSessionID,
		"kind":         "subagent:" + agentType,
		"title":        title,
		"status":       actStatus,
		"presentation": map[string]any{"type": "agent", "data": presData},
	}); n != nil {
		return []OuterNotification{*n}
	}
	return nil
}

func (p *SessionProjector) handleSteerEventLocked(eventType, nativeEventID string, payload map[string]any) []OuterNotification {
	var title, message string
	switch eventType {
	case "turn.steerQueued":
		title = "Steer accepted"
		message = "Guide input was queued onto the running turn."
	case "turn.steerDrained":
		title = "Steer delivered"
		message = "Guide input was inlined into the running turn."
	case "turn.steerRejected":
		title = "Steer rejected"
		if reason := strField(payload, "reason"); reason != "" {
			message = fmt.Sprintf("Guide input was rejected: %s.", reason)
		} else {
			message = "Guide input was rejected."
		}
	case "turn.steerDeliveryChanged":
		title = "Steer re-routed"
		if rc := strField(payload, "fallbackReasonCode"); rc != "" {
			message = fmt.Sprintf("Guide input fell back to the next turn (%s).", rc)
		} else {
			message = "Guide input fell back to the next turn."
		}
	case "turn.steerDiscarded":
		title = "Steer discarded"
		message = "Queued guide input was discarded."
	default:
		return nil
	}
	actID := strField(payload, "pendingInputId")
	if actID == "" {
		if nativeEventID != "" {
			actID = nativeEventID
		} else {
			actID = fmt.Sprintf("steer:%d", p.lastNativeSeq)
		}
	}
	st := "succeeded"
	if eventType == "turn.steerRejected" || eventType == "turn.steerDiscarded" {
		st = "failed"
	}
	noticeData := map[string]any{"message": message}
	if d := strField(payload, "delivery"); d != "" {
		noticeData["delivery"] = d
	}
	if tt := strField(payload, "targetTurnId"); tt != "" {
		noticeData["targetTurnId"] = tt
	}
	if n := p.makeTurnEventLocked(proxysdk.NotifyActivityUpdated, actID+":"+eventType, map[string]any{
		"activityId":   actID,
		"kind":         "zcode:turn-steer",
		"title":        title,
		"status":       st,
		"presentation": map[string]any{"type": "notice", "data": noticeData},
	}); n != nil {
		return []OuterNotification{*n}
	}
	return nil
}

func (p *SessionProjector) handleMessageCompletedLocked(nativeEventID string, payload map[string]any) []OuterNotification {
	u := UsageFromNative(payload["usage"])
	if u == nil {
		return nil
	}
	if p.activeTurn != nil {
		addUsage(&p.activeTurn.callUsage, *u)
	}
	used := ContextTokensOf(*u)
	if used <= 0 {
		return nil
	}
	ctxObj := map[string]any{"used": used}
	if w, ok := nonNegInt64(payload["contextWindow"]); ok && w >= 1 {
		ctxObj["window"] = w
	}
	src := nativeEventID
	if src == "" {
		src = fmt.Sprintf("usage:%d", p.lastNativeSeq)
	}
	if n := p.makeTurnEventLocked(proxysdk.NotifyUsageUpdated, src, map[string]any{"context": ctxObj}); n != nil {
		return []OuterNotification{*n}
	}
	return nil
}

func (p *SessionProjector) acceptsTurnLocked(envelopeTurnID string) bool {
	if p.activeTurn == nil || p.terminalSent {
		return false
	}
	if envelopeTurnID == "" {
		return true
	}
	if p.activeTurn.nativeTurnID == "" {
		p.activeTurn.nativeTurnID = envelopeTurnID
		return true
	}
	return p.activeTurn.nativeTurnID == envelopeTurnID
}

func (p *SessionProjector) ensureTurnStartedLocked(nativeEventID string) []OuterNotification {
	if p.activeTurn == nil || p.activeTurn.startedEmitted {
		return nil
	}
	p.activeTurn.startedEmitted = true
	return []OuterNotification{p.buildTurnStartedLocked(p.activeTurn.gianTurnID, p.activeTurn.sourceID(), nativeEventID)}
}

func (p *SessionProjector) buildTurnStartedLocked(gianTurnID, nativeTurnID, nativeEventID string) OuterNotification {
	idBasis := nativeEventID
	if idBasis == "" {
		idBasis = nativeTurnID
	}
	return OuterNotification{
		Method: proxysdk.NotifyTurnStarted,
		Params: map[string]any{
			"eventId":      eventIDFor([]any{p.services.NativeSessionID, idBasis, "turn.started"}),
			"sessionId":    p.services.GianSessionID,
			"streamId":     p.streamID,
			"sequence":     p.services.NextSequence(),
			"turnId":       gianTurnID,
			"sourceTurnId": nativeTurnID,
			"emittedAt":    NowISO(),
			"data":         map[string]any{},
		},
	}
}

func (p *SessionProjector) emitTerminalTextIfNeededLocked(v any) []OuterNotification {
	if p.observedTextContent {
		return nil
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	p.observedTextContent = true
	tid := "current"
	if p.activeTurn != nil && p.activeTurn.nativeTurnID != "" {
		tid = p.activeTurn.nativeTurnID
	}
	contentID := "assistant:" + tid
	var out []OuterNotification
	if n := p.makeTurnEventLocked(proxysdk.NotifyContentDelta, contentID+":fallback-delta", map[string]any{
		"contentId": contentID,
		"kind":      "text",
		"delta":     s,
	}); n != nil {
		out = append(out, *n)
	}
	if n := p.makeTurnEventLocked(proxysdk.NotifyContentCompleted, contentID+":fallback-completed", map[string]any{
		"contentId": contentID,
		"kind":      "text",
		"content":   s,
	}); n != nil {
		out = append(out, *n)
	}
	return out
}

// FinalizeTurn runs deterministic terminal finalization for the bound turn.
func (p *SessionProjector) FinalizeTurn(resultType string, nativeDetails map[string]any) {
	p.mu.Lock()
	notifs, outcome := p.finalizeTurnLocked(resultType, nativeDetails)
	p.enqueueAndFlushLocked(notifs, outcome)
}

func (p *SessionProjector) finalizeTurnLocked(resultType string, nativeDetails map[string]any) ([]OuterNotification, *TerminalOutcome) {
	if p.terminalSent || p.activeTurn == nil {
		return nil, nil
	}
	var out []OuterNotification
	if p.activeTurn.nativeTurnID == "" {
		p.activeTurn.nativeTurnID = p.activeTurn.gianTurnID
	}
	out = append(out, p.ensureTurnStartedLocked("")...)
	p.terminalSent = true

	var runtimeFailure *InnerRuntimeFailure
	if rf, ok := nativeDetails["runtimeFailure"].(*InnerRuntimeFailure); ok {
		runtimeFailure = rf
	} else if rfm, ok := nativeDetails["runtimeFailure"].(map[string]any); ok && rfm != nil {
		runtimeFailure = &InnerRuntimeFailure{
			ProviderCode: strField(rfm, "providerCode"),
			DomainCode:   strField(rfm, "domainCode"),
			Message:      strField(rfm, "message"),
			Retryable:    rfm["retryable"] == true,
		}
	}

	// 1. Pending interactions -> turn_ended / runtime_ended
	resolveOutcome := "turn_ended"
	if runtimeFailure != nil {
		resolveOutcome = "runtime_ended"
	}
	for _, iid := range p.pendingInterOrder {
		if _, exists := p.pendingInteractions[iid]; !exists {
			continue
		}
		out = append(out, OuterNotification{
			Method: proxysdk.NotifyInteractionResolved,
			Params: map[string]any{
				"eventId":      eventIDFor([]any{p.services.NativeSessionID, iid, "resolved", "turn_ended"}),
				"sessionId":    p.services.GianSessionID,
				"streamId":     p.streamID,
				"sequence":     p.services.NextSequence(),
				"turnId":       p.activeTurn.gianTurnID,
				"sourceTurnId": p.activeTurn.sourceID(),
				"emittedAt":    NowISO(),
				"data": map[string]any{
					"interactionId": iid,
					"outcome":       resolveOutcome,
				},
			},
		})
	}
	p.pendingInteractions = make(map[string]*PendingInteractionEntry)
	p.pendingInterOrder = nil

	// 2. Open content -> content.completed
	for _, cid := range p.openContentOrder {
		c := p.openContent[cid]
		if c == nil {
			continue
		}
		if n := p.makeTurnEventLocked(proxysdk.NotifyContentCompleted, cid+":finalizer", map[string]any{
			"contentId": cid,
			"kind":      c.kind,
			"content":   c.text,
		}); n != nil {
			out = append(out, *n)
		}
	}
	p.openContent = make(map[string]*openContent)
	p.openContentOrder = nil

	// 3. Running activities -> terminal status
	interrupted := p.activeTurn.interruptAccepted
	for _, aid := range p.openActivityOrder {
		act := p.openActivities[aid]
		if act == nil {
			continue
		}
		st := "failed"
		if interrupted {
			st = "cancelled"
		}
		presData := map[string]any{"name": act.toolName}
		if act.input != nil {
			presData["input"] = act.input
		}
		if n := p.makeTurnEventLocked(proxysdk.NotifyActivityUpdated, aid+":finalizer", map[string]any{
			"activityId":   aid,
			"kind":         "tool:" + act.toolName,
			"title":        act.title,
			"status":       st,
			"presentation": map[string]any{"type": "tool", "data": presData},
		}); n != nil {
			out = append(out, *n)
		}
	}
	p.openActivities = make(map[string]*openActivity)
	p.openActivityOrder = nil

	// 4. Single per-turn conversation delta usage
	var turnUsage *TurnUsage
	if p.activeTurn.summaryUsage != nil {
		turnUsage = p.activeTurn.summaryUsage
	} else if p.activeTurn.callUsage.Seen {
		u := p.activeTurn.callUsage
		turnUsage = &u
	}
	if turnUsage != nil && turnUsage.TotalTokens > 0 {
		if n := p.makeTurnEventLocked(proxysdk.NotifyUsageUpdated, p.activeTurn.nativeTurnID+":turn-usage", UsageDeltaData(*turnUsage)); n != nil {
			out = append(out, *n)
		}
	}

	// 5. Single terminal event
	turn := p.activeTurn
	finishLocked := func(kind string) *TerminalOutcome {
		p.clearTimersLocked()
		p.providerFailureHint = nil
		if turn.nativeTurnID != "" {
			p.finishedNativeTurns[turn.nativeTurnID] = true
			p.finishedOrder = append(p.finishedOrder, turn.nativeTurnID)
			if len(p.finishedOrder) > 256 {
				delete(p.finishedNativeTurns, p.finishedOrder[0])
				p.finishedOrder = p.finishedOrder[1:]
			}
		}
		p.activeTurn = nil
		return &TerminalOutcome{
			Kind:         kind,
			GianTurnID:   turn.gianTurnID,
			NativeTurnID: turn.sourceID(),
		}
	}

	emitCompleted := func(stopReason string) OuterNotification {
		// Keep the transient execution ID for routing and late-event rejection.
		// The Host persists the completed bubble's stable assistant entity ID.
		sourceID := turn.sourceID()
		return OuterNotification{
			Method: proxysdk.NotifyTurnCompleted,
			Params: map[string]any{
				"eventId":      TerminalEventIDFor(p.services.NativeSessionID, sourceID, proxysdk.NotifyTurnCompleted),
				"sessionId":    p.services.GianSessionID,
				"streamId":     p.streamID,
				"sequence":     p.services.NextSequence(),
				"turnId":       turn.gianTurnID,
				"sourceTurnId": sourceID,
				"emittedAt":    NowISO(),
				"data":         map[string]any{"stopReason": stopReason},
			},
		}
	}

	if resultType == "success" {
		out = append(out, emitCompleted("completed"))
		return out, finishLocked("completed")
	}
	if resultType == "cancelled" {
		sr := "cancelled"
		if interrupted {
			sr = "interrupted"
		}
		out = append(out, emitCompleted(sr))
		return out, finishLocked("completed")
	}
	if resultTypeStopReasons[resultType] == "limit_reached" {
		out = append(out, emitCompleted("limit_reached"))
		return out, finishLocked("completed")
	}

	domCode := string(proxysdk.DomainRuntimeError)
	errMsg := fmt.Sprintf("ZCode turn ended with %s.", resultType)
	retryable := false
	errDetails := map[string]any{}

	if nativeErr, ok := nativeDetails["nativeError"].(map[string]any); ok && nativeErr != nil {
		domCode, errMsg, retryable, errDetails = DescribeNativeTurnError(nativeErr, strField(nativeDetails, "turnPhase"))
		if _, hasPC := errDetails["providerCode"]; !hasPC && p.providerFailureHint != nil && p.providerFailureHint.ProviderCode != "" {
			errDetails["providerCode"] = p.providerFailureHint.ProviderCode
		}
	} else if runtimeFailure != nil {
		if runtimeFailure.DomainCode != "" {
			domCode = runtimeFailure.DomainCode
		}
		if runtimeFailure.Message != "" {
			errMsg = runtimeFailure.Message
		}
		retryable = runtimeFailure.Retryable
		if runtimeFailure.ProviderCode != "" {
			errDetails["providerCode"] = runtimeFailure.ProviderCode
		}
	}

	out = append(out, OuterNotification{
		Method: proxysdk.NotifyTurnFailed,
		Params: map[string]any{
			"eventId":      TerminalEventIDFor(p.services.NativeSessionID, turn.sourceID(), proxysdk.NotifyTurnFailed),
			"sessionId":    p.services.GianSessionID,
			"streamId":     p.streamID,
			"sequence":     p.services.NextSequence(),
			"turnId":       turn.gianTurnID,
			"sourceTurnId": turn.sourceID(),
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"error": map[string]any{
					"domainCode": domCode,
					"message":    errMsg,
					"retryable":  retryable,
					"details":    errDetails,
				},
			},
		},
		Extensions: map[string]any{
			PluginID: map[string]any{
				"schemaVersion": 1,
				"payload":       map[string]any{"nativeResultType": resultType},
			},
		},
	})
	return out, finishLocked("failed")
}

func (p *SessionProjector) handleOperationEvent(params map[string]any) {
	p.mu.Lock()
	kind := strField(params, "kind")
	nativeEventID := strField(params, "eventId")
	turnID := strField(params, "turnId")
	var out []OuterNotification
	if p.services.TraceEvents {
		active := "null"
		if turn := p.activeTurn; turn != nil {
			active = turn.gianTurnID + ":" + turn.nativeTurnID
		}
		// Never include the operation payload, tool arguments or headers.
		msg := fmt.Sprintf("[zcode] op-event kind=%.128s eventId=%.128s turnId=%.128s activeTurn=%.256s", kind, nativeEventID, turnID, active)
		out = append(out, OuterNotification{Method: "debug", Params: map[string]any{"message": proxysdk.RedactSensitiveText(msg)}})
	}

	if turnID != "" && p.finishedNativeTurns[turnID] {
		p.enqueueAndFlushLocked(out, nil)
		return
	}
	if p.providerFailureTimer != nil {
		p.providerFailureTimer.Stop()
		p.providerFailureTimer = nil
	}

	if kind == "turn-completed" || kind == "turn-failed" || kind == "session-closed" {
		turn := p.activeTurn
		if kind != "session-closed" && turn != nil && !p.terminalSent &&
			(turnID == "" || turn.nativeTurnID == "" || turn.nativeTurnID == turnID) {
			if p.terminalFallbackTimer != nil {
				p.terminalFallbackTimer.Stop()
			}
			k := kind
			capturedTurn := turn
			p.terminalFallbackTimer = time.AfterFunc(terminalFallbackGrace, func() {
				p.mu.Lock()
				if p.activeTurn != capturedTurn || p.terminalSent {
					p.mu.Unlock()
					return
				}
				var notifs []OuterNotification
				var outcome *TerminalOutcome
				if k == "turn-failed" {
					notifs, outcome = p.finalizeTurnLocked("turn_failed", map[string]any{
						"nativeError": map[string]any{
							"type":    "turn_failed",
							"message": "ZCode reported the turn as failed without error details.",
						},
					})
				} else {
					rt := "success"
					if capturedTurn.interruptAccepted {
						rt = "cancelled"
					}
					notifs, outcome = p.finalizeTurnLocked(rt, map[string]any{})
				}
				p.enqueueAndFlushLocked(notifs, outcome)
			})
		}
		p.enqueueAndFlushLocked(out, nil)
		return
	}

	if nativeEventID != "" {
		if p.seenNativeEvents[nativeEventID] {
			p.enqueueAndFlushLocked(out, nil)
			return
		}
		p.seenNativeEvents[nativeEventID] = true
		p.seenOrder = append(p.seenOrder, nativeEventID)
	}

	switch kind {
	case "turn-started":
		if p.activeTurn != nil && turnID != "" {
			if p.activeTurn.nativeTurnID == "" || p.activeTurn.nativeTurnID == turnID {
				p.activeTurn.nativeTurnID = turnID
				if !p.activeTurn.startedEmitted {
					p.activeTurn.startedEmitted = true
					out = append(out, p.buildTurnStartedLocked(p.activeTurn.gianTurnID, turnID, nativeEventID))
				}
			}
		} else if turnID != "" {
			p.activeTurn = &activeTurnState{
				gianTurnID:     turnID,
				nativeTurnID:   turnID,
				startedEmitted: true,
			}
			p.terminalSent = false
			out = append(out, p.buildTurnStartedLocked(turnID, turnID, nativeEventID))
		}
	case "tool-scheduled", "tool-started":
		tcid := strField(params, "toolCallId")
		if tcid != "" && p.openActivities[tcid] == nil && p.acceptsTurnLocked(turnID) {
			out = append(out, p.ensureTurnStartedLocked(nativeEventID)...)
			tname := strField(params, "toolName")
			if tname == "" {
				tname = "tool"
			}
			p.openActivityOrder = append(p.openActivityOrder, tcid)
			p.openActivities[tcid] = &openActivity{
				activityID: tcid,
				title:      tname,
				toolName:   tname,
				status:     "running",
			}
			src := nativeEventID
			if src == "" {
				src = tcid
			}
			if n := p.makeTurnEventLocked(proxysdk.NotifyActivityUpdated, src, map[string]any{
				"activityId":   tcid,
				"kind":         "tool:" + tname,
				"title":        tname,
				"status":       "running",
				"presentation": map[string]any{"type": "tool", "data": map[string]any{"name": tname}},
			}); n != nil {
				out = append(out, *n)
			}
		}
	}
	p.enqueueAndFlushLocked(out, nil)
}

func (p *SessionProjector) emitGenericActivityLocked(source, nativeEventID string, payload map[string]any) []OuterNotification {
	out := p.ensureTurnStartedLocked(nativeEventID)
	bv, trunc := boundedValue(payload)
	src := nativeEventID
	if src == "" {
		src = source
	}
	details := map[string]any{"payload": bv}
	if trunc {
		if m, ok := bv.(map[string]any); ok {
			details = m
		}
	}
	params := map[string]any{
		"eventId":   eventIDFor([]any{p.services.NativeSessionID, src, "generic", p.lastNativeSeq}),
		"sessionId": p.services.GianSessionID,
		"streamId":  p.streamID,
		"sequence":  p.services.NextSequence(),
		"emittedAt": NowISO(),
		"data": map[string]any{
			"activityId":   eventIDFor([]any{p.services.NativeSessionID, source, "generic-activity"})[:24],
			"kind":         "zcode:" + source,
			"title":        "ZCode " + source,
			"status":       "succeeded",
			"presentation": map[string]any{"type": "generic"},
			"details":      details,
		},
	}
	if p.activeTurn != nil {
		params["turnId"] = p.activeTurn.gianTurnID
		params["sourceTurnId"] = p.activeTurn.sourceID()
	}
	return append(out, OuterNotification{Method: proxysdk.NotifyActivityUpdated, Params: params})
}

// HandlePermissionRequest translates `interaction/requestPermission` into a
// pending interaction and emits `interaction.requested`. If beforeEmit is
// non-nil, it is invoked after releasing p.mu and before emitting
// `interaction.requested` so callers can register the pending interaction
// before the Host can observe the notification.
func (p *SessionProjector) HandlePermissionRequest(params map[string]any, beforeEmit func(*PendingInteractionEntry)) *PendingInteractionEntry {
	p.mu.Lock()
	turn := p.activeTurn
	if !p.acceptsTurnLocked(strField(params, "turnId")) || turn.nativeTurnID == "" {
		p.mu.Unlock()
		return nil
	}
	var out []OuterNotification
	out = append(out, p.ensureTurnStartedLocked("")...)

	requestID := strField(params, "requestId")
	interactionID := "int:" + requestID
	if existing := p.pendingInteractions[interactionID]; existing != nil {
		var hook func()
		if beforeEmit != nil {
			hook = func() { beforeEmit(existing) }
		}
		p.enqueueWithHookAndFlushLocked(hook, out, nil)
		return existing
	}

	rawOpts, _ := params["options"].([]any)
	type safeOpt struct {
		optionID string
		response map[string]any
	}
	var actions []map[string]any
	var safeOptions []safeOpt
	for _, ro := range rawOpts {
		om, _ := ro.(map[string]any)
		if om == nil {
			continue
		}
		oid := strField(om, "optionId")
		resp, _ := om["response"].(map[string]any)
		if oid == "" || resp == nil {
			continue
		}
		decision, ok := resp["decision"].(string)
		if !ok || decision == "" {
			continue
		}
		label := strField(om, "name")
		if label == "" {
			label = oid
		}
		style := "primary"
		if decision == "deny" {
			style = "danger"
		} else if om["kind"] == "allow_always" {
			style = "secondary"
		}
		actions = append(actions, map[string]any{"id": oid, "label": label, "style": style})
		safeOptions = append(safeOptions, safeOpt{optionID: oid, response: resp})
	}
	if len(actions) == 0 {
		p.enqueueAndFlushLocked(out, nil)
		return nil
	}

	riskLevel := strField(params, "riskLevel")
	tone := "warning"
	if riskLevel == "high" || riskLevel == "critical" {
		tone = "danger"
	}
	toolName := strField(params, "toolName")
	title := toolName
	if title == "" {
		title = "Permission required"
	}
	ctxObj := map[string]any{"toolName": toolName}
	if params["input"] != nil {
		safe := proxysdk.RedactSensitiveValue(params["input"])
		input, _ := safe.(map[string]any)
		if cmd := strField(input, "command"); cmd != "" {
			input["command"] = commandPreview(proxysdk.RedactToolText(cmd))
			ctxObj["command"] = input["command"]
		}
		for _, key := range []string{"filePath", "file_path", "path"} {
			if path := strField(input, key); path != "" && len(path) <= 4096 {
				ctxObj["filePath"] = path
				break
			}
		}
		ctxObj["input"], _ = boundedValue(safe)
	}
	data := map[string]any{
		"interactionId": interactionID,
		"title":         title,
		"presentation":  map[string]any{"kind": "permission", "tone": tone},
		"inputs":        []any{},
		"actions":       actions,
		"context":       ctxObj,
	}
	if reason := strField(params, "reason"); reason != "" {
		data["description"] = reason
	}

	out = append(out, OuterNotification{
		Method: proxysdk.NotifyInteractionRequested,
		Params: map[string]any{
			"eventId":      eventIDFor([]any{p.services.NativeSessionID, requestID, "interaction.requested"}),
			"sessionId":    p.services.GianSessionID,
			"streamId":     p.streamID,
			"sequence":     p.services.NextSequence(),
			"turnId":       turn.gianTurnID,
			"sourceTurnId": turn.sourceID(),
			"emittedAt":    NowISO(),
			"data":         data,
		},
		Extensions: map[string]any{
			PluginID: map[string]any{
				"schemaVersion": 1,
				"payload": map[string]any{
					"nativeMethod": "interaction/requestPermission",
					"requestId":    requestID,
					"riskLevel":    riskLevel,
				},
			},
		},
	})

	entry := &PendingInteractionEntry{
		InteractionID: interactionID,
		GianTurnID:    turn.gianTurnID,
		Respond: func(actionID string, _ map[string]any) (map[string]any, error) {
			for _, opt := range safeOptions {
				if opt.optionID == actionID {
					return opt.response, nil
				}
			}
			return nil, &InteractionActionError{Message: actionID}
		},
	}
	p.pendingInteractions[interactionID] = entry
	p.pendingInterOrder = append(p.pendingInterOrder, interactionID)
	var hook func()
	if beforeEmit != nil {
		hook = func() { beforeEmit(entry) }
	}
	p.enqueueWithHookAndFlushLocked(hook, out, nil)
	return entry
}

// HandleUserInputRequest translates `interaction/requestUserInput`
// (AskUserQuestion, ExitPlanMode plan_approval, and MCP elicitation).
// If beforeEmit is non-nil, it runs after releasing p.mu and before emitting
// `interaction.requested`.
func (p *SessionProjector) HandleUserInputRequest(params map[string]any, beforeEmit func(*PendingInteractionEntry)) *PendingInteractionEntry {
	p.mu.Lock()
	turn := p.activeTurn
	if !p.acceptsTurnLocked(strField(params, "turnId")) || turn.nativeTurnID == "" {
		p.mu.Unlock()
		return nil
	}
	var out []OuterNotification
	out = append(out, p.ensureTurnStartedLocked("")...)

	requestID := strField(params, "requestId")
	interactionID := "int:" + requestID
	if existing := p.pendingInteractions[interactionID]; existing != nil {
		var hook func()
		if beforeEmit != nil {
			hook = func() { beforeEmit(existing) }
		}
		p.enqueueWithHookAndFlushLocked(hook, out, nil)
		return existing
	}

	rawQuestions, _ := params["questions"].([]any)
	type qSpec struct {
		question string
		raw      map[string]any
	}
	var questions []qSpec
	for _, rq := range rawQuestions {
		qm, _ := rq.(map[string]any)
		if q := strField(qm, "question"); q != "" {
			questions = append(questions, qSpec{question: q, raw: qm})
		}
	}
	schema, _ := params["schema"].(map[string]any)
	isPlanApproval := schema != nil && schema["interaction"] == "plan_approval"
	isMcpElicitation := schema != nil && schema["interaction"] == "mcp_elicitation"
	mcpRequired := mcpElicitationRequiredFields(schema)

	var inputs []map[string]any
	for idx, qs := range questions {
		rawChoices, _ := qs.raw["options"].([]any)
		var choices []map[string]any
		for _, rc := range rawChoices {
			cm, _ := rc.(map[string]any)
			val := strField(cm, "value")
			if val == "" {
				continue
			}
			label := strField(cm, "label")
			if label == "" {
				label = val
			}
			choices = append(choices, map[string]any{"value": val, "displayName": label})
		}
		freeText := isMcpElicitation && len(choices) == 1 && choices[0]["value"] == "__zcode_free_text__"
		inType := "single_select"
		if freeText {
			inType = "text"
		} else if qs.raw["multiSelect"] == true {
			inType = "multi_select"
		}
		req := true
		if isMcpElicitation && idx < len(mcpRequired) {
			req = mcpRequired[idx]
		}
		item := map[string]any{
			"id":       fmt.Sprintf("q%d", idx),
			"type":     inType,
			"label":    qs.question,
			"required": req,
		}
		if !freeText && len(choices) > 0 {
			item["choices"] = choices
		}
		inputs = append(inputs, item)
	}

	var actions []map[string]any
	if isPlanApproval {
		actions = []map[string]any{
			{"id": "approve", "label": "Approve plan", "style": "primary"},
			{"id": "feedback", "label": "Request changes", "style": "secondary"},
			{"id": "decline", "label": "Decline", "style": "danger"},
		}
		inputs = append(inputs, map[string]any{
			"id":        "feedback",
			"type":      "multiline_text",
			"label":     `Feedback for the plan (required for "Request changes")`,
			"required":  false,
			"multiline": true,
		})
	} else {
		actions = []map[string]any{
			{"id": "accept", "label": "Submit", "style": "primary"},
			{"id": "decline", "label": "Decline", "style": "danger"},
		}
	}
	if len(inputs) == 0 || len(actions) == 0 {
		p.enqueueAndFlushLocked(out, nil)
		return nil
	}

	toolName := strField(params, "toolName")
	title := "Question"
	if isPlanApproval {
		title = "Plan approval"
	} else if toolName != "" {
		title = toolName
	}
	presKind := "questions"
	if isPlanApproval {
		presKind = "plan_approval"
	}
	ctxObj := map[string]any{}
	if toolName != "" {
		ctxObj["toolName"] = toolName
	}
	if len(rawQuestions) > 0 {
		bq, _ := boundedValue(rawQuestions)
		ctxObj["questions"] = bq
	}
	if params["input"] != nil {
		bi, _ := boundedValue(params["input"])
		ctxObj["input"] = bi
	}
	if params["origin"] != nil {
		bo, _ := boundedValue(params["origin"])
		ctxObj["origin"] = bo
	}

	data := map[string]any{
		"interactionId": interactionID,
		"title":         title,
		"presentation":  map[string]any{"kind": presKind, "tone": "info"},
		"inputs":        inputs,
		"actions":       actions,
		"context":       ctxObj,
	}
	if prompt := strField(params, "prompt"); prompt != "" {
		data["description"] = prompt
	}
	extInter := "askUserQuestion"
	if isPlanApproval {
		extInter = "plan_approval"
	} else if isMcpElicitation {
		extInter = "mcp_elicitation"
	}

	out = append(out, OuterNotification{
		Method: proxysdk.NotifyInteractionRequested,
		Params: map[string]any{
			"eventId":      eventIDFor([]any{p.services.NativeSessionID, requestID, "interaction.requested"}),
			"sessionId":    p.services.GianSessionID,
			"streamId":     p.streamID,
			"sequence":     p.services.NextSequence(),
			"turnId":       turn.gianTurnID,
			"sourceTurnId": turn.sourceID(),
			"emittedAt":    NowISO(),
			"data":         data,
		},
		Extensions: map[string]any{
			PluginID: map[string]any{
				"schemaVersion": 1,
				"payload": map[string]any{
					"nativeMethod": "interaction/requestUserInput",
					"requestId":    requestID,
					"interaction":  extInter,
				},
			},
		},
	})

	qCopy := append([]qSpec(nil), questions...)
	entry := &PendingInteractionEntry{
		InteractionID: interactionID,
		GianTurnID:    turn.gianTurnID,
		Respond: func(actionID string, values map[string]any) (map[string]any, error) {
			if isPlanApproval {
				switch actionID {
				case "approve":
					return map[string]any{
						"action":  "accept",
						"content": map[string]any{"answers": map[string]any{PlanApprovalQuestionText: "approve"}},
					}, nil
				case "feedback":
					fb := readFeedbackValue(values)
					if fb == "" {
						return nil, &InteractionActionError{Message: "feedback requires values.feedback text."}
					}
					return map[string]any{"action": "accept", "content": map[string]any{"answer": fb}}, nil
				case "decline":
					return map[string]any{"action": "decline"}, nil
				default:
					return nil, &InteractionActionError{Message: actionID}
				}
			}
			switch actionID {
			case "accept":
				if isMcpElicitation {
					content := map[string]any{}
					for i := range qCopy {
						if ans, ok := values[fmt.Sprintf("q%d", i)].(string); ok {
							content[fmt.Sprintf("answer_%d", i)] = ans
						}
					}
					return map[string]any{"action": "accept", "content": content}, nil
				}
				answers := map[string]any{}
				for i, q := range qCopy {
					if norm, ok := normalizeAnswerValue(values[fmt.Sprintf("q%d", i)]); ok {
						answers[q.question] = norm
					}
				}
				return map[string]any{"action": "accept", "content": map[string]any{"answers": answers}}, nil
			case "decline":
				return map[string]any{"action": "decline"}, nil
			default:
				return nil, &InteractionActionError{Message: actionID}
			}
		},
	}

	p.pendingInteractions[interactionID] = entry
	p.pendingInterOrder = append(p.pendingInterOrder, interactionID)
	var hook func()
	if beforeEmit != nil {
		hook = func() { beforeEmit(entry) }
	}
	p.enqueueWithHookAndFlushLocked(hook, out, nil)
	return entry
}

const mcpPropertyOrderKey = "__gian_propertyOrder"

func extractJSONObjectKeyOrder(raw []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil
	}
	var keys []string
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := ktok.(string)
		if !ok {
			return nil
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil
		}
		keys = append(keys, key)
	}
	return keys
}

func extractMCPElicitationPropertyOrderFromEnvelope(raw []byte) []string {
	var env struct {
		Params struct {
			Schema struct {
				RequestedSchema struct {
					Properties json.RawMessage `json:"properties"`
				} `json:"requestedSchema"`
			} `json:"schema"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &env) != nil || len(env.Params.Schema.RequestedSchema.Properties) == 0 {
		return nil
	}
	return extractJSONObjectKeyOrder(env.Params.Schema.RequestedSchema.Properties)
}

func mcpElicitationRequiredFields(schema map[string]any) []bool {
	if schema == nil {
		return nil
	}
	var reqSchema map[string]any
	var rawPropOrder []string
	switch rs := schema["requestedSchema"].(type) {
	case map[string]any:
		reqSchema = rs
	case json.RawMessage:
		var parsed struct {
			Properties json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(rs, &parsed) == nil && len(parsed.Properties) > 0 {
			rawPropOrder = extractJSONObjectKeyOrder(parsed.Properties)
		}
		_ = json.Unmarshal(rs, &reqSchema)
	case []byte:
		var parsed struct {
			Properties json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(rs, &parsed) == nil && len(parsed.Properties) > 0 {
			rawPropOrder = extractJSONObjectKeyOrder(parsed.Properties)
		}
		_ = json.Unmarshal(rs, &reqSchema)
	}
	if reqSchema == nil {
		return nil
	}
	var props map[string]any
	switch rp := reqSchema["properties"].(type) {
	case map[string]any:
		props = rp
	case json.RawMessage:
		if len(rawPropOrder) == 0 {
			rawPropOrder = extractJSONObjectKeyOrder(rp)
		}
		_ = json.Unmarshal(rp, &props)
	case []byte:
		if len(rawPropOrder) == 0 {
			rawPropOrder = extractJSONObjectKeyOrder(rp)
		}
		_ = json.Unmarshal(rp, &props)
	}
	if props == nil {
		return nil
	}
	if len(rawPropOrder) == 0 {
		if hint, ok := schema[mcpPropertyOrderKey].([]string); ok && len(hint) > 0 {
			rawPropOrder = hint
		}
	}
	reqSet := make(map[string]bool)
	if rawReq, ok := reqSchema["required"].([]any); ok {
		for _, rr := range rawReq {
			if s, ok := rr.(string); ok {
				reqSet[s] = true
			}
		}
	}

	keys := make([]string, 0, len(props))
	if len(rawPropOrder) > 0 {
		seen := make(map[string]bool, len(props))
		for _, k := range rawPropOrder {
			if _, exists := props[k]; exists && !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		var rest []string
		for k := range props {
			if !seen[k] {
				rest = append(rest, k)
			}
		}
		sort.Strings(rest)
		keys = append(keys, rest...)
	} else {
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
	}

	var out []bool
	for _, name := range keys {
		pm, _ := props[name].(map[string]any)
		if pm == nil {
			continue
		}
		_, hasEnum := pm["enum"].([]any)
		t, _ := pm["type"].(string)
		if hasEnum || t == "string" || t == "number" || t == "integer" || t == "boolean" {
			out = append(out, reqSet[name])
		}
	}
	return out
}

func normalizeAnswerValue(v any) (string, bool) {
	if s, ok := v.(string); ok {
		trimmed := strings.TrimSpace(s)
		return trimmed, trimmed != ""
	}
	if arr, ok := v.([]any); ok {
		var parts []string
		for _, item := range arr {
			if s, ok := item.(string); ok {
				if tr := strings.TrimSpace(s); tr != "" {
					parts = append(parts, tr)
				}
			}
		}
		return strings.Join(parts, ", "), true
	}
	return "", false
}

func readFeedbackValue(values map[string]any) string {
	for _, k := range []string{"feedback", "text", "q0"} {
		if norm, ok := normalizeAnswerValue(values[k]); ok && norm != "" {
			return norm
		}
	}
	return ""
}

func hiddenReplayEntry(m map[string]any) bool {
	semantics, _ := m["semantics"].(map[string]any)
	return m["synthetic"] == true || m["visibility"] == "model-only" || semantics["uiVisibility"] == "hidden"
}

func visibleReplayMessage(msg map[string]any) map[string]any {
	info, _ := msg["info"].(map[string]any)
	if info == nil || hiddenReplayEntry(msg) || hiddenReplayEntry(info) {
		return nil
	}
	parts, _ := msg["parts"].([]any)
	visible := make([]any, 0, len(parts))
	for _, raw := range parts {
		part, _ := raw.(map[string]any)
		if part != nil && !hiddenReplayEntry(part) {
			visible = append(visible, part)
		}
	}
	if len(parts) > 0 && len(visible) == 0 {
		return nil
	}
	return map[string]any{"info": info, "parts": visible}
}

// BuildReplayEvents projects ZCode `session/messages` into canonical replay events.
func BuildReplayEvents(gianSessionID, replayStreamID, nativeSessionID string, messages []any, usageMode string) []map[string]any {
	type replayTurn struct {
		nativeTurnID string
		user         map[string]any
		assistants   []map[string]any
		anchorTime   any
	}

	var turns []*replayTurn
	userToTurn := make(map[string]*replayTurn)
	for _, raw := range messages {
		msg, _ := raw.(map[string]any)
		msg = visibleReplayMessage(msg)
		if msg == nil {
			continue
		}
		info, _ := msg["info"].(map[string]any)
		role := strField(info, "role")
		msgID := strField(info, "messageId")
		if msgID == "" {
			msgID = strField(info, "id")
		}
		var created any
		if tmap, ok := info["time"].(map[string]any); ok {
			created = tmap["created"]
		}
		if role == "user" {
			ntid := msgID
			if ntid == "" {
				ntid = fmt.Sprintf("turn-%d", len(turns))
			}
			t := &replayTurn{nativeTurnID: ntid, user: msg, anchorTime: created}
			turns = append(turns, t)
			if msgID != "" {
				userToTurn[msgID] = t
			}
		} else if role == "assistant" {
			parent := strField(info, "parentMessageId")
			if host := userToTurn[parent]; parent != "" && host != nil {
				host.assistants = append(host.assistants, msg)
			} else {
				ntid := readAnchorTurnID(msg)
				if ntid == "" {
					ntid = msgID
				}
				if ntid == "" {
					ntid = fmt.Sprintf("turn-%d", len(turns))
				}
				turns = append(turns, &replayTurn{
					nativeTurnID: ntid,
					assistants:   []map[string]any{msg},
					anchorTime:   created,
				})
			}
		}
	}

	emittedAt := func(tv any) string {
		if ms, ok := nonNegInt64(tv); ok && ms > 0 {
			return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
		}
		return NowISO()
	}

	var events []map[string]any
	seq := 0
	for _, turn := range turns {
		for _, a := range turn.assistants {
			if anchor := readAnchorTurnID(a); anchor != "" {
				turn.nativeTurnID = anchor
				break
			}
		}
		sourceTurnID := turn.nativeTurnID
		// Match the last visible assistant text entity chosen at live completion.
		for _, a := range turn.assistants {
			info, _ := a["info"].(map[string]any)
			id := strField(info, "messageId")
			if id == "" {
				id = strField(info, "id")
			}
			if !strings.HasPrefix(id, "msg_") {
				continue
			}
			parts, _ := a["parts"].([]any)
			for _, part := range parts {
				pm, _ := part.(map[string]any)
				if pm["type"] == "text" {
					sourceTurnID = id
					break
				}
			}
		}
		var allMsgs []map[string]any
		if turn.user != nil {
			allMsgs = append(allMsgs, turn.user)
		}
		allMsgs = append(allMsgs, turn.assistants...)

		var lastTime any
		if len(allMsgs) > 0 {
			if info, ok := allMsgs[len(allMsgs)-1]["info"].(map[string]any); ok {
				if tm, ok := info["time"].(map[string]any); ok {
					lastTime = tm["created"]
				}
			}
		}

		push := func(method string, idParts any, data map[string]any, ts any, stableID string) {
			seq++
			eid := stableID
			if eid == "" {
				raw, _ := proxysdk.MarshalCompactJSON([]any{nativeSessionID, idParts})
				sum := sha256.Sum256(raw)
				eid = "replay-" + hex.EncodeToString(sum[:])[:16]
			}
			t := ts
			if t == nil {
				t = turn.anchorTime
			}
			events = append(events, map[string]any{
				"method":         method,
				"eventId":        eid,
				"sessionId":      gianSessionID,
				"replayStreamId": replayStreamID,
				"sequence":       seq,
				"sourceTurnId":   sourceTurnID,
				"emittedAt":      emittedAt(t),
				"data":           data,
			})
		}

		push(proxysdk.NotifyTurnStarted, []any{sourceTurnID, "started"}, map[string]any{}, turn.anchorTime, "")
		var turnUsage TurnUsage
		var lastContext int64
		var lastUsageTime any

		for _, msg := range allMsgs {
			info, _ := msg["info"].(map[string]any)
			msgID := strField(info, "messageId")
			if msgID == "" {
				msgID = strField(info, "id")
			}
			var created any
			if tm, ok := info["time"].(map[string]any); ok {
				created = tm["created"]
			}
			parts, _ := msg["parts"].([]any)
			if strField(info, "role") == "user" {
				var texts []string
				for _, rp := range parts {
					pm, _ := rp.(map[string]any)
					if pm != nil && pm["type"] == "text" {
						if txt, ok := pm["text"].(string); ok {
							texts = append(texts, txt)
						}
					}
				}
				push(proxysdk.NotifyInputRecorded, []any{msgID, "input"}, map[string]any{
					"input": []map[string]any{{"type": "text", "text": strings.Join(texts, "\n")}},
				}, created, "")
				continue
			}

			var openTextID, openText string
			flushOpenText := func() {
				if openTextID != "" {
					push(proxysdk.NotifyContentCompleted, []any{openTextID, "content"}, map[string]any{
						"contentId": openTextID,
						"kind":      "text",
						"format":    "markdown",
						"content":   openText,
					}, created, "")
					openTextID = ""
					openText = ""
				}
			}

			for _, rp := range parts {
				pm, _ := rp.(map[string]any)
				if pm == nil {
					continue
				}
				partID := strField(pm, "id")
				if partID == "" {
					partID = fmt.Sprintf("%s:%v", msgID, pm["type"])
				}
				switch pm["type"] {
				case "text":
					txt, _ := pm["text"].(string)
					if openTextID == "" {
						openTextID = partID
						openText = txt
					} else {
						openTextID = partID
						openText += txt
					}
				case "reasoning":
					flushOpenText()
					txt, _ := pm["text"].(string)
					push(proxysdk.NotifyContentCompleted, []any{partID, "reasoning"}, map[string]any{
						"contentId": partID,
						"kind":      "reasoning",
						"content":   txt,
					}, created, "")
				case "tool":
					flushOpenText()
					stateMap, _ := pm["state"].(map[string]any)
					toolName := strField(pm, "tool")
					if toolName == "" {
						toolName = "tool"
					}
					actID := strField(pm, "callID")
					if actID == "" {
						actID = partID
					}
					actStatus := "succeeded"
					switch stateMap["status"] {
					case "failed", "error":
						actStatus = "failed"
					case "cancelled":
						actStatus = "cancelled"
					}
					outVal, trunc := boundedValue(proxysdk.RedactToolValue(stateMap["output"]))
					presData := map[string]any{"name": toolName, "output": outVal}
					if stateMap["input"] != nil {
						inVal, _ := boundedValue(proxysdk.RedactToolValue(stateMap["input"]))
						presData["input"] = inVal
					}
					actData := map[string]any{
						"activityId":   actID,
						"kind":         "tool:" + toolName,
						"title":        toolName,
						"status":       actStatus,
						"presentation": map[string]any{"type": "tool", "data": proxysdk.BoundPresentationData("tool", presData, proxysdk.MaxActivityJSONBytes)},
					}
					if trunc {
						actData["details"] = map[string]any{"truncated": true}
					}
					var endTime any = created
					if stTime, ok := stateMap["time"].(map[string]any); ok && stTime["end"] != nil {
						endTime = stTime["end"]
					}
					push(proxysdk.NotifyActivityUpdated, []any{partID, "activity"}, actData, endTime, "")
				default:
					flushOpenText()
				}
			}
			flushOpenText()

			if tokens, ok := info["tokens"].(map[string]any); ok && len(tokens) > 0 {
				cacheMap, _ := tokens["cache"].(map[string]any)
				cacheRead, _ := nonNegInt64(cacheMap["read"])
				cacheWrite, _ := nonNegInt64(cacheMap["write"])
				inBase, _ := nonNegInt64(tokens["input"])
				outBase, _ := nonNegInt64(tokens["output"])
				reasOut, _ := nonNegInt64(tokens["reasoning"])
				in := inBase + cacheRead + cacheWrite
				outTok := outBase + reasOut
				tot, hasTot := nonNegInt64(tokens["total"])
				if !hasTot {
					tot = in + outTok
				}
				turnUsage.InputTokens += in
				turnUsage.OutputTokens += outTok
				turnUsage.CachedInputTokens += cacheRead
				turnUsage.TotalTokens += tot
				turnUsage.Seen = true
				if in+outTok > 0 {
					lastContext = in + outTok
				} else {
					lastContext = tot
				}
				lastUsageTime = created
			}
		}

		if turnUsage.Seen && usageMode == "delta" && turnUsage.TotalTokens > 0 {
			push(proxysdk.NotifyUsageUpdated, []any{sourceTurnID, "usage-delta"}, UsageDeltaData(turnUsage), lastUsageTime, "")
		} else if turnUsage.Seen && usageMode != "delta" && lastContext > 0 {
			push(proxysdk.NotifyUsageUpdated, []any{sourceTurnID, "usage-context"}, map[string]any{
				"context": map[string]any{"used": lastContext},
			}, lastUsageTime, "")
		}

		push(
			proxysdk.NotifyTurnCompleted,
			[]any{sourceTurnID, "terminal"},
			map[string]any{"stopReason": "completed"},
			lastTime,
			TerminalEventIDFor(nativeSessionID, sourceTurnID, proxysdk.NotifyTurnCompleted),
		)
	}

	return events
}

func readAnchorTurnID(msg map[string]any) string {
	parts, _ := msg["parts"].([]any)
	for _, rp := range parts {
		pm, _ := rp.(map[string]any)
		if pm != nil && pm["type"] == "timeline" {
			if anchor := strField(pm, "anchorTurnId"); anchor != "" {
				return anchor
			}
		}
	}
	return ""
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.Trunc(n) == n && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return int(n), true
		}
	}
	return 0, false
}

func nonNegInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		if n >= 0 {
			return int64(n), true
		}
	case int64:
		if n >= 0 {
			return n, true
		}
	case float64:
		if n >= 0 && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return int64(n), true
		}
	}
	return 0, false
}

func unsafeDisplayRune(r rune) bool {
	return unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') || r == 0x2028 || r == 0x2029
}

// Bound the redacted display, keeping each rune and escape intact. Count
// omitted bytes in the redacted command, before control characters expand.
func commandPreview(command string) string {
	const limit = 4096
	var b strings.Builder
	cut, kept := 0, 0
	for i, r := range command {
		if b.Len() <= limit-40 {
			cut, kept = i, b.Len()
		}
		if unsafeDisplayRune(r) {
			fmt.Fprintf(&b, "<U+%04X>", r)
		} else {
			b.WriteRune(r)
		}
		if b.Len() > limit {
			return b.String()[:kept] + fmt.Sprintf(" ... [%d bytes omitted]", len(command)-cut)
		}
	}
	return b.String()
}
