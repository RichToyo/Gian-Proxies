package dsh

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// EmittedEvent is a projected gian.proxy notification ready for emission.
type EmittedEvent struct {
	Method string
	Params map[string]any
}

// ServiceError represents a DSH proxy domain error.
type ServiceError struct {
	DomainCode string
	Message    string
	Retryable  bool
}

func (e *ServiceError) Error() string {
	return e.Message
}

// PendingModelReselect records a retired model fallback awaiting the turn's start notice.
type PendingModelReselect struct {
	TurnID        string
	RetiredModel  string
	FallbackModel string
}

// AttachedSession tracks one Gian session (or Side Chat) mapped to a native DSH session.
type AttachedSession struct {
	ToolProfile               proxysdk.ToolProfile
	HostServices              []proxysdk.HostServiceDescriptor
	ID                        string
	BridgeSessionID           string
	AttachmentGen             uint64
	NativeSessionID           string
	StreamID                  string
	CWD                       string
	Roots                     []string
	SessionConfig             proxysdk.ConfigMap
	State                     string
	CreatedAt                 string
	UpdatedAt                 string
	Sequence                  int
	Closing                   bool
	Closed                    bool
	TurnConfigOptionsRevision string
	AcceptedTurns             map[string]string
	ActiveTurn                string
	SourceTurnByGianTurn      map[string]string
	TurnOrder                 []string
	TurnState                 map[string]*TurnState
	CreateFingerprint         string
	ExternalUserMessages      []ExternalUserMessage
	PendingGianTurns          []string
	PendingInterrupted        map[string]*interruptTrack
	PendingModelReselect      *PendingModelReselect
	ContextWindow             *int64
}

// ExternalUserMessage records an external user message observed during live streaming.
type ExternalUserMessage struct {
	Seq  int
	Data map[string]any
}

type interruptTrack struct {
	confirmed bool
	inFlight  map[uint64]bool
}

func (t *interruptTrack) active() bool {
	return t != nil && (t.confirmed || len(t.inFlight) > 0)
}

// TurnState holds live lifecycle tracking for one turn so Turn Terminal can
// guarantee zero open interactions/activities/steps/content.
type TurnState struct {
	GianTurnID        string
	SourceTurnID      string
	Started           bool
	Terminal          bool
	InteractionOrder  []string
	Interactions      map[string]*InteractionState
	ActivityOrder     []string
	Activities        map[string]*ActivityState
	StepOrder         []string
	Steps             map[string]*StepState
	ContentOrder      []string
	Content           map[string]*ContentState
	UsageSteps        map[string]bool
	SequenceBase      int
	InterruptAccepted bool
	InterruptTrack    *interruptTrack
}

// InteractionState tracks one interaction on a turn.
type InteractionState struct {
	ID              string
	Actions         []string
	Requested       bool
	Resolved        bool
	RespondAccepted bool
}

// ActivityState tracks one activity on a turn.
type ActivityState struct {
	ID             string
	Name           string
	Status         string
	EnteredRunning bool
}

// StepState tracks one step on a turn.
type StepState struct {
	ID             string
	Status         string
	EnteredRunning bool
}

// ContentState tracks one assistant text/reasoning content block on a turn.
type ContentState struct {
	ID     string
	Kind   string
	Format string
	StepID string
	Open   bool
}

var (
	authFailureCodes = map[string]bool{
		"MISSING_CREDENTIAL":       true,
		"INVALID_CREDENTIAL":       true,
		"AUTH":                     true,
		"ACCOUNT_SIGN_IN_REQUIRED": true,
		"ACCOUNT_TOKEN_INVALID":    true,
		"NO_CREDENTIAL_STORE":      true,
	}
	transientFailureCodes = map[string]bool{
		"RATE_LIMIT":         true,
		"SERVER":             true,
		"TIMEOUT":            true,
		"TRANSPORT":          true,
		"STREAM_CLOSED":      true,
		"EMPTY_RESPONSE":     true,
		"MALFORMED_RESPONSE": true,
	}
	http5xxRe        = regexp.MustCompile(`^HTTP_5\d\d$`)
	terminalActivity = map[string]bool{
		"succeeded": true,
		"failed":    true,
		"cancelled": true,
	}
)

// NativeTurnError projects a native DSH `turn/end` `{ kind: "error", error }`
// payload onto the canonical gian.proxy RuntimeErrorData shape.
func NativeTurnError(native any, home string) map[string]any {
	record, _ := native.(map[string]any)
	code := "UNKNOWN"
	if c, ok := record["code"].(string); ok && c != "" {
		code = c
	}
	nativeMessage := ""
	if m, ok := record["message"].(string); ok {
		nativeMessage = strings.TrimSpace(m)
	}
	message := nativeMessage
	if message == "" {
		message = fmt.Sprintf("DeepSeek Harness turn failed (%s).", code)
	}
	details := map[string]any{
		"nativeCode": code,
		"native":     native,
	}
	if status, ok := asNumber(record["status"]); ok {
		details["status"] = status
	}
	if reqID, ok := record["requestId"].(string); ok {
		details["requestId"] = reqID
	}
	if authFailureCodes[code] {
		h := home
		if h == "" {
			h = "$DSH_HOME"
		}
		return map[string]any{
			"domainCode": string(proxysdk.DomainRuntimeAuthRequired),
			"message": fmt.Sprintf(
				"%s Add the Provider's API key under `refs:` in %s/.credentials.yaml (DEEPSEEK_API_KEY for DeepSeek), or sign in with `dsh` in a terminal, then retry.",
				message, h,
			),
			"retryable": false,
			"details":   details,
		}
	}
	retryable := transientFailureCodes[code] || http5xxRe.MatchString(code)
	return map[string]any{
		"domainCode": string(proxysdk.DomainRuntimeError),
		"message":    message,
		"retryable":  retryable,
		"details":    details,
	}
}

// NowISO returns an RFC3339 millisecond UTC timestamp matching JS Date.toISOString().
func NowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// HashID computes the deterministic 32-hex SHA-256 identity used across live
// projection and replay.
func HashID(parts []any) string {
	raw, _ := proxysdk.MarshalCompactJSON(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:32]
}

// ContextWindowOf validates a positive safe-integer context window.
func ContextWindowOf(v any) *int64 {
	n, ok := asNonNegInt64(v)
	if !ok || n <= 0 {
		return nil
	}
	return &n
}

// UsageFromNative projects one native DSH step TokenUsage onto Gian usage.
func UsageFromNative(usage map[string]any, stepID string, contextWindow *int64) map[string]any {
	count := func(key string) int64 {
		n, ok := asNonNegInt64(usage[key])
		if !ok {
			return 0
		}
		return n
	}
	cachedInput := count("cacheReadTokens") + count("cacheWriteTokens")
	inputTokens := count("inputTokens") + cachedInput
	outputTokens := count("outputTokens")
	out := map[string]any{
		"stepId": stepID,
		"conversation": &proxysdk.ConversationUsage{
			Mode: "delta", InputTokens: &inputTokens, OutputTokens: &outputTokens,
			CachedInputTokens: proxysdk.Int64Ptr(count("cacheReadTokens")),
			CacheWriteTokens:  proxysdk.Int64Ptr(count("cacheWriteTokens")),
			TotalTokens:       proxysdk.Int64Ptr(inputTokens + outputTokens),
		},
	}
	if inputTokens > 0 {
		ctxMap := map[string]any{"used": inputTokens}
		if contextWindow != nil {
			ctxMap["window"] = *contextWindow
		}
		out["context"] = ctxMap
	}
	return out
}

// SourceTurnID derives `<nativeSessionId>:turn:<nativeTurn>`.
func SourceTurnID(nativeSessionID string, nativeTurn int) string {
	return fmt.Sprintf("%s:turn:%d", nativeSessionID, nativeTurn)
}

// StepIDFor derives `<sourceTurnId>:step:<nativeStep>`.
func StepIDFor(sourceTurnID string, nativeStep int) string {
	return fmt.Sprintf("%s:step:%d", sourceTurnID, nativeStep)
}

// ContentIDFor derives the canonical assistant content stream ID.
func ContentIDFor(sourceTurnID string, nativeStep int, kind string, index int) string {
	stepID := StepIDFor(sourceTurnID, nativeStep)
	if kind == "text" && index == 0 {
		return "assistant-" + stepID
	}
	return fmt.Sprintf("assistant-%s-%d-%s", kind, index, stepID)
}

// NativeFileDiff represents one file hunk from `@deepseek-ai/dsh-tool-fs`.
type NativeFileDiff struct {
	Path    string
	OldText *string
	NewText string
}

// DiffsFromMeta extracts validated FsDiffMeta entries from tool/result.meta.
func DiffsFromMeta(meta any) []NativeFileDiff {
	m, ok := meta.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	raw, ok := m["diffs"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]NativeFileDiff, 0, len(raw))
	for _, entry := range raw {
		cand, ok := entry.(map[string]any)
		if !ok || cand == nil {
			return nil
		}
		p, ok := cand["path"].(string)
		if !ok || p == "" {
			return nil
		}
		var oldPtr *string
		if rawOld, exists := cand["oldText"]; !exists {
			return nil
		} else if rawOld != nil {
			s, ok := rawOld.(string)
			if !ok {
				return nil
			}
			oldPtr = &s
		}
		newText, ok := cand["newText"].(string)
		if !ok {
			return nil
		}
		out = append(out, NativeFileDiff{Path: p, OldText: oldPtr, NewText: newText})
	}
	return out
}

// DiffStatusFor maps a NativeFileDiff to added/modified/deleted.
func DiffStatusFor(diff NativeFileDiff) string {
	if diff.OldText == nil {
		return "added"
	}
	if diff.NewText == "" {
		return "deleted"
	}
	return "modified"
}

// UnifiedDiff renders a contextual NativeFileDiff as a unified patch.
func UnifiedDiff(diff NativeFileDiff) string {
	lines := []string{
		"--- a/" + diff.Path,
		"+++ b/" + diff.Path,
	}
	var before []string
	if diff.OldText != nil {
		before = strings.Split(*diff.OldText, "\n")
		if len(before) > 0 && before[len(before)-1] == "" {
			before = before[:len(before)-1]
		}
	}
	after := strings.Split(diff.NewText, "\n")
	if len(after) > 0 && after[len(after)-1] == "" {
		after = after[:len(after)-1]
	}
	lines = append(lines, fmt.Sprintf("@@ -1,%d +1,%d @@", len(before), len(after)))
	for _, l := range before {
		lines = append(lines, "-"+l)
	}
	for _, l := range after {
		lines = append(lines, "+"+l)
	}
	return strings.Join(lines, "\n")
}

// TodoStatusFor maps native todo statuses to protocol plan step statuses.
func TodoStatusFor(status any) string {
	switch status {
	case "in_progress":
		return "in_progress"
	case "completed":
		return "completed"
	case "failed":
		return "failed"
	default:
		return "pending"
	}
}

// NormalizeDeepSeekOfficialBalance validates and normalizes DeepSeek's
// `/user/balance` JSON response into canonical gian.proxy/2.3 QuotaBalance rows.
func NormalizeDeepSeekOfficialBalance(raw map[string]any) ([]proxysdk.QuotaBalance, error) {
	if raw == nil {
		return nil, fmt.Errorf("invalid_response")
	}
	if _, ok := raw["is_available"].(bool); !ok {
		return nil, fmt.Errorf("invalid_response")
	}
	infos, ok := raw["balance_infos"].([]any)
	if !ok || len(infos) == 0 {
		return nil, fmt.Errorf("invalid_response")
	}
	balances := make([]proxysdk.QuotaBalance, 0, len(infos))
	for _, item := range infos {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			return nil, fmt.Errorf("invalid_response")
		}
		currency, _ := m["currency"].(string)
		if currency != "CNY" && currency != "USD" {
			return nil, fmt.Errorf("invalid_response")
		}
		total, ok1 := m["total_balance"].(string)
		granted, ok2 := m["granted_balance"].(string)
		toppedUp, ok3 := m["topped_up_balance"].(string)
		if !ok1 || !ok2 || !ok3 || total == "" {
			return nil, fmt.Errorf("invalid_response")
		}
		g := granted
		t := toppedUp
		balances = append(balances, proxysdk.QuotaBalance{
			Currency: currency,
			Total:    total,
			Granted:  &g,
			ToppedUp: &t,
		})
	}
	return balances, nil
}

// ServiceOptions configures DshProxyService.
type ServiceOptions struct {
	Emit          func(event EmittedEvent)
	PluginVersion string
	DSHHome       string
}

// DshProxyService manages attached session/turn lifecycles and translates
// gian.dsh.bridge/1.0 notifications into gian.proxy/2.1-2.3 events.
type DshProxyService struct {
	mu                   sync.Mutex
	opts                 ServiceOptions
	sessions             map[string]*AttachedSession
	sessionsByBridgeID   map[string]*AttachedSession
	reservedBridgeIDs    map[string]bool
	reservedHostIDs      map[string]string
	bridgeHandleSeq      uint64
	interruptSeq         uint64
	attachGen            map[string]uint64
	sourceTurnByIdentity map[string]bool
	catalogRevision      string
}

// NewDshProxyService creates a new projection service.
func NewDshProxyService(opts ServiceOptions) *DshProxyService {
	ver := opts.PluginVersion
	if ver == "" {
		ver = PluginVersion
	}
	opts.PluginVersion = ver
	return &DshProxyService{
		opts:                 opts,
		sessions:             make(map[string]*AttachedSession),
		sessionsByBridgeID:   make(map[string]*AttachedSession),
		reservedBridgeIDs:    make(map[string]bool),
		reservedHostIDs:      make(map[string]string),
		attachGen:            make(map[string]uint64),
		sourceTurnByIdentity: make(map[string]bool),
		catalogRevision:      "dsh-catalog-" + ver,
	}
}

func (s *DshProxyService) emit(method string, params map[string]any) {
	if s.opts.Emit != nil {
		s.opts.Emit(EmittedEvent{Method: method, Params: params})
	}
}

func (s *DshProxyService) emitAll(events []EmittedEvent) {
	for _, ev := range events {
		s.emit(ev.Method, ev.Params)
	}
}

// GetSession returns the attached session for sessionID if present.
func (s *DshProxyService) GetSession(sessionID string) *AttachedSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sessionID]
}

// RequireSession returns the session or SESSION_NOT_FOUND.
func (s *DshProxyService) RequireSession(sessionID string) (*AttachedSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	return sess, nil
}

// HasSession reports whether sessionID exists (open or closed).
func (s *DshProxyService) HasSession(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sessions[sessionID]
	return ok
}

// HasOpenSession reports whether sessionID is attached and not closed.
func (s *DshProxyService) HasOpenSession(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	return sess != nil && !sess.Closed
}

// GetOpenSession returns the open attached session for sessionID, or nil if absent/closed.
func (s *DshProxyService) GetOpenSession(sessionID string) *AttachedSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.Closed {
		return nil
	}
	return sess
}

// DiscardAttachment rolls back a specific optimistic session attach after a failed
// bridge call without ever disturbing another session or bridge handle mapping.
func (s *DshProxyService) DiscardAttachment(attached *AttachedSession) {
	if attached == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[attached.ID] == attached && attached.ActiveTurn == "" {
		delete(s.sessions, attached.ID)
	}
	if attached.BridgeSessionID != "" {
		if s.sessionsByBridgeID[attached.BridgeSessionID] == attached {
			delete(s.sessionsByBridgeID, attached.BridgeSessionID)
		}
		delete(s.reservedBridgeIDs, attached.BridgeSessionID)
	}
}

func (s *DshProxyService) allocBridgeHandleLocked() string {
	for {
		s.bridgeHandleSeq++
		candidate := fmt.Sprintf("dsh-bridge-att-%d-%s", s.bridgeHandleSeq, proxysdk.NewUUID())
		if !s.reservedBridgeIDs[candidate] && s.sessionsByBridgeID[candidate] == nil {
			s.reservedBridgeIDs[candidate] = true
			return candidate
		}
	}
}

// ReserveBridgeSessionID atomically allocates a globally unique, collision-free
// internal bridge handle that cannot collide with any legal Host sessionId or
// another attachment generation.
func (s *DshProxyService) ReserveBridgeSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allocBridgeHandleLocked()
}

// ReleaseBridgeSessionID releases a previously reserved bridge handle if it was
// never bound to a live session (e.g., when a bridge fork/resume request fails).
func (s *DshProxyService) ReleaseBridgeSessionID(handle string) {
	if handle == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionsByBridgeID[handle] == nil {
		delete(s.reservedBridgeIDs, handle)
	}
}

// ReserveHostSessionID atomically reserves a Host target sessionId before a
// remote fork/resume call so another lane cannot concurrently claim the same
// Host target and orphan the remote handle.
func (s *DshProxyService) ReserveHostSessionID(sessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[sessionID]; sess != nil && !sess.Closed {
		return "", &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Session %s already exists.", sessionID),
		}
	}
	if s.reservedHostIDs[sessionID] != "" {
		return "", &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Session %s is already being created.", sessionID),
		}
	}
	tok := proxysdk.NewUUID()
	s.reservedHostIDs[sessionID] = tok
	return tok, nil
}

// ReleaseHostSessionID releases an uncommitted Host sessionId reservation.
func (s *DshProxyService) ReleaseHostSessionID(sessionID, token string) {
	if sessionID == "" || token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reservedHostIDs[sessionID] == token {
		delete(s.reservedHostIDs, sessionID)
	}
}

// RequireStream validates session existence, active open state (rejecting Closed
// and Closing streams), and stream identity.
func (s *DshProxyService) RequireStream(sessionID, streamID string) (*AttachedSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.Closed || sess.Closing {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	if sess.StreamID != streamID {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionStale),
			Message:    fmt.Sprintf("Stream %s is no longer active.", streamID),
		}
	}
	return sess, nil
}

// AttachParams describes a session attach request.
type AttachParams struct {
	ToolProfile       proxysdk.ToolProfile
	HostServices      []proxysdk.HostServiceDescriptor
	SessionID         string
	BridgeSessionID   string
	ReservationToken  string
	CWD               string
	Roots             []string
	SessionConfig     proxysdk.ConfigMap
	NativeSessionID   string
	CreateFingerprint string
}

// Attach creates or idempotently returns an open session attachment.
func (s *DshProxyService) Attach(p AttachParams) (*AttachedSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if resTok := s.reservedHostIDs[p.SessionID]; resTok != "" && resTok != p.ReservationToken {
		if p.BridgeSessionID != "" && s.sessionsByBridgeID[p.BridgeSessionID] == nil {
			delete(s.reservedBridgeIDs, p.BridgeSessionID)
		}
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Session %s is already being created.", p.SessionID),
		}
	}
	existing := s.sessions[p.SessionID]
	if existing != nil && !existing.Closed {
		if existing.CreateFingerprint != p.CreateFingerprint ||
			(p.NativeSessionID != "" && p.NativeSessionID != existing.NativeSessionID) {
			if p.BridgeSessionID != "" && s.sessionsByBridgeID[p.BridgeSessionID] == nil {
				delete(s.reservedBridgeIDs, p.BridgeSessionID)
			}
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s was reused with different params.", p.SessionID),
			}
		}
		if p.BridgeSessionID != "" && s.sessionsByBridgeID[p.BridgeSessionID] == nil {
			delete(s.reservedBridgeIDs, p.BridgeSessionID)
		}
		if p.ReservationToken != "" && s.reservedHostIDs[p.SessionID] == p.ReservationToken {
			delete(s.reservedHostIDs, p.SessionID)
		}
		return existing, nil
	}
	bridgeID := p.BridgeSessionID
	if bridgeID == "" {
		bridgeID = s.allocBridgeHandleLocked()
	} else if s.sessionsByBridgeID[bridgeID] != nil {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Bridge handle %s is already bound to an active session.", bridgeID),
		}
	}
	if existing != nil && existing.BridgeSessionID != "" && s.sessionsByBridgeID[existing.BridgeSessionID] == existing {
		delete(s.sessionsByBridgeID, existing.BridgeSessionID)
	}
	s.attachGen[p.SessionID]++
	gen := s.attachGen[p.SessionID]
	createdAt := NowISO()
	cfg := make(proxysdk.ConfigMap, len(p.SessionConfig))
	for k, v := range p.SessionConfig {
		cfg[k] = v
	}
	roots := append([]string(nil), p.Roots...)
	sess := &AttachedSession{
		ID:                   p.SessionID,
		BridgeSessionID:      bridgeID,
		AttachmentGen:        gen,
		NativeSessionID:      p.NativeSessionID,
		StreamID:             "stream-" + p.SessionID + "-" + proxysdk.NewUUID(),
		CWD:                  p.CWD,
		Roots:                roots,
		SessionConfig:        cfg,
		State:                "idle",
		CreatedAt:            createdAt,
		UpdatedAt:            createdAt,
		AcceptedTurns:        make(map[string]string),
		SourceTurnByGianTurn: make(map[string]string),
		TurnState:            make(map[string]*TurnState),
		ToolProfile:          p.ToolProfile,
		HostServices:         p.HostServices,
		CreateFingerprint:    p.CreateFingerprint,
	}
	s.sessions[p.SessionID] = sess
	s.sessionsByBridgeID[bridgeID] = sess
	delete(s.reservedBridgeIDs, bridgeID)
	if p.ReservationToken != "" && s.reservedHostIDs[p.SessionID] == p.ReservationToken {
		delete(s.reservedHostIDs, p.SessionID)
	}
	return sess, nil
}

// PrepareTurn enqueues a Gian-issued turnId awaiting native turn/start correlation.
func (s *DshProxyService) PrepareTurn(sessionID, turnID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	sess.PendingGianTurns = append(sess.PendingGianTurns, turnID)
	return nil
}

// BeginInterruptAttempt validates that turnID is currently active (non-terminal)
// or genuinely pending (already accepted by turn.start) on sessionID before
// recording an in-flight interrupt attempt under a unique token. Unknown or
// terminal turn IDs return TURN_NOT_FOUND without tainting interrupt state.
func (s *DshProxyService) BeginInterruptAttempt(sessionID, turnID string) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.Closed || sess.Closing {
		return 0, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	if turn := sess.TurnState[turnID]; turn != nil {
		if turn.Terminal {
			return 0, &ServiceError{
				DomainCode: string(proxysdk.DomainTurnNotFound),
				Message:    fmt.Sprintf("Turn %s is already terminal on session %s.", turnID, sessionID),
			}
		}
		if turn.InterruptTrack == nil {
			turn.InterruptTrack = &interruptTrack{inFlight: make(map[uint64]bool)}
		} else if turn.InterruptTrack.inFlight == nil {
			turn.InterruptTrack.inFlight = make(map[uint64]bool)
		}
		s.interruptSeq++
		tok := s.interruptSeq
		turn.InterruptTrack.inFlight[tok] = true
		turn.InterruptAccepted = true
		return tok, nil
	}
	for _, pendingID := range sess.PendingGianTurns {
		if pendingID == turnID {
			if sess.PendingInterrupted == nil {
				sess.PendingInterrupted = make(map[string]*interruptTrack)
			}
			tr := sess.PendingInterrupted[turnID]
			if tr == nil {
				tr = &interruptTrack{inFlight: make(map[uint64]bool)}
				sess.PendingInterrupted[turnID] = tr
			} else if tr.inFlight == nil {
				tr.inFlight = make(map[uint64]bool)
			}
			s.interruptSeq++
			tok := s.interruptSeq
			tr.inFlight[tok] = true
			return tok, nil
		}
	}
	return 0, &ServiceError{
		DomainCode: string(proxysdk.DomainTurnNotFound),
		Message:    fmt.Sprintf("Turn %s is not active or pending on session %s.", turnID, sessionID),
	}
}

// ConfirmInterruptAttempt latches confirmed interrupt acceptance for the turn
// admission that owns token, so subsequent failed interrupts cannot clear it.
func (s *DshProxyService) ConfirmInterruptAttempt(sessionID, turnID string, token uint64) {
	if token == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil {
		return
	}
	if turn := sess.TurnState[turnID]; turn != nil && !turn.Terminal && turn.InterruptTrack != nil {
		if turn.InterruptTrack.inFlight[token] {
			delete(turn.InterruptTrack.inFlight, token)
			turn.InterruptTrack.confirmed = true
			turn.InterruptAccepted = true
		}
	}
	if sess.PendingInterrupted != nil {
		if tr := sess.PendingInterrupted[turnID]; tr != nil && tr.inFlight[token] {
			delete(tr.inFlight, token)
			tr.confirmed = true
		}
	}
}

// FailInterruptAttempt removes only the failed in-flight attempt token while
// preserving any previously confirmed interrupt (or other in-flight interrupts)
// on the same turn admission.
func (s *DshProxyService) FailInterruptAttempt(sessionID, turnID string, token uint64) {
	if token == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil {
		return
	}
	if turn := sess.TurnState[turnID]; turn != nil && !turn.Terminal && turn.InterruptTrack != nil {
		if turn.InterruptTrack.inFlight[token] {
			delete(turn.InterruptTrack.inFlight, token)
			turn.InterruptAccepted = turn.InterruptTrack.active()
		}
	}
	if sess.PendingInterrupted != nil {
		if tr := sess.PendingInterrupted[turnID]; tr != nil && tr.inFlight[token] {
			delete(tr.inFlight, token)
			if !tr.active() {
				delete(sess.PendingInterrupted, turnID)
			}
		}
	}
}

// boundActivityPayload caps activity details/output payloads to MaxActivityJSONBytes (1 MiB).
func boundActivityPayload(v any) (any, bool) {
	const limit = proxysdk.MaxActivityJSONBytes - 4096
	raw, err := proxysdk.MarshalCompactJSON(v)
	if err != nil || len(raw) <= limit {
		return v, false
	}
	preview := proxysdk.TruncateUTF8Bytes(string(raw), 2048)
	return map[string]any{
		"truncated":     true,
		"originalBytes": len(raw),
		"preview":       preview,
	}, true
}

func boundActivityString(s string) string {
	const limit = proxysdk.MaxActivityJSONBytes - 4096
	return proxysdk.TruncateUTF8Bytes(s, limit)
}

// finalizeOpenAndPendingTurnsLocked closes all non-terminal started turns AND
// any accepted PendingGianTurns that have not yet received a native turn/start
// event before session/sidechat close drops the route.
func (s *DshProxyService) finalizeOpenAndPendingTurnsLocked(sess *AttachedSession) []EmittedEvent {
	var out []EmittedEvent
	for _, turnID := range sess.TurnOrder {
		turn := sess.TurnState[turnID]
		if turn == nil || turn.Terminal {
			continue
		}
		stopReason := "cancelled"
		if turn.InterruptAccepted {
			stopReason = "interrupted"
		}
		out = append(out, s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": stopReason}, sess.Sequence+1, "turn_ended")...)
	}
	if len(sess.PendingGianTurns) > 0 {
		nativeID := sess.NativeSessionID
		if nativeID == "" {
			nativeID = sess.ID
		}
		for _, pendingTurnID := range sess.PendingGianTurns {
			var tr *interruptTrack
			if sess.PendingInterrupted != nil {
				tr = sess.PendingInterrupted[pendingTurnID]
			}
			interrupted := tr.active()
			if existing := sess.TurnState[pendingTurnID]; existing != nil {
				if existing.Terminal {
					continue
				}
				stopReason := "cancelled"
				if existing.InterruptAccepted || existing.InterruptTrack.active() || interrupted {
					stopReason = "interrupted"
				}
				out = append(out, s.terminalEventLocked(sess, existing, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": stopReason}, sess.Sequence+1, "turn_ended")...)
				continue
			}
			sourceTurnID := fmt.Sprintf("native-%s-pending-%s", nativeID, pendingTurnID)
			turn := &TurnState{
				GianTurnID:        pendingTurnID,
				SourceTurnID:      sourceTurnID,
				Started:           true,
				InterruptAccepted: interrupted,
				InterruptTrack:    tr,
				Content:           make(map[string]*ContentState),
				Steps:             make(map[string]*StepState),
				Activities:        make(map[string]*ActivityState),
				Interactions:      make(map[string]*InteractionState),
				UsageSteps:        make(map[string]bool),
				SequenceBase:      sess.Sequence,
			}
			sess.TurnState[pendingTurnID] = turn
			sess.TurnOrder = append(sess.TurnOrder, pendingTurnID)
			sess.SourceTurnByGianTurn[pendingTurnID] = sourceTurnID
			s.sourceTurnByIdentity[sourceTurnID] = true
			sess.ActiveTurn = pendingTurnID
			sess.Sequence++
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyTurnStarted,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "turn-started", sess.Sequence, pendingTurnID),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data":         map[string]any{},
				},
			})
			stopReason := "cancelled"
			if turn.InterruptAccepted {
				stopReason = "interrupted"
			}
			out = append(out, s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": stopReason}, sess.Sequence+1, "turn_ended")...)
		}
		sess.PendingGianTurns = nil
	}
	sess.PendingInterrupted = nil
	sess.ActiveTurn = ""
	return out
}

// CloseSession finalizes any open or pending accepted turns on an ordinary session
// and marks it closed so late native events are suppressed.
func (s *DshProxyService) CloseSession(sessionID, streamID string) error {
	s.mu.Lock()
	sess := s.sessions[sessionID]
	if sess == nil {
		s.mu.Unlock()
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	if sess.StreamID != streamID {
		s.mu.Unlock()
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionStale),
			Message:    fmt.Sprintf("Stream %s is no longer active.", streamID),
		}
	}
	out := s.finalizeOpenAndPendingTurnsLocked(sess)
	sess.Closed = true
	sess.State = "closed"
	sess.UpdatedAt = NowISO()
	if sess.BridgeSessionID != "" && s.sessionsByBridgeID[sess.BridgeSessionID] == sess {
		delete(s.sessionsByBridgeID, sess.BridgeSessionID)
	}
	s.mu.Unlock()
	s.emitAll(out)
	return nil
}

// BeginCloseSidechatRoute executes Phase 1 of the Contract §10.5.4 Side Chat
// close barrier: finalize any active/pending accepted turns, detach bridge
// notification routing, and mark the route Closing so new turns are rejected
// while preserving session metadata so retries can recover from a transient
// bridge session.close failure.
func (s *DshProxyService) BeginCloseSidechatRoute(sessionID string) {
	s.mu.Lock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.Closed || sess.Closing {
		s.mu.Unlock()
		return
	}
	out := s.finalizeOpenAndPendingTurnsLocked(sess)
	sess.Closing = true
	// Keep wire state strictly within SESSION_STATES ("closed" is valid; never emit "closing").
	sess.State = "closed"
	sess.UpdatedAt = NowISO()
	if sess.BridgeSessionID != "" && s.sessionsByBridgeID[sess.BridgeSessionID] == sess {
		delete(s.sessionsByBridgeID, sess.BridgeSessionID)
	}
	s.mu.Unlock()
	s.emitAll(out)
}

// FinishCloseSidechatRoute executes Phase 2 of Side Chat close once the bridge
// session.close call has succeeded, marking the route Closed and removing it.
func (s *DshProxyService) FinishCloseSidechatRoute(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil {
		return
	}
	sess.Closing = false
	sess.Closed = true
	sess.State = "closed"
	delete(s.sessions, sessionID)
	if sess.BridgeSessionID != "" && s.sessionsByBridgeID[sess.BridgeSessionID] == sess {
		delete(s.sessionsByBridgeID, sess.BridgeSessionID)
	}
}

// HandleRuntimeExited terminalizes every open turn and transitions open sessions
// to error state when the shared DSH child exits unexpectedly.
func (s *DshProxyService) HandleRuntimeExited(info BridgeExitInfo) {
	codeStr := "null"
	if info.Code != nil {
		codeStr = fmt.Sprintf("%d", *info.Code)
	}
	sigStr := "null"
	if info.Signal != nil {
		sigStr = *info.Signal
	}
	exitDesc := fmt.Sprintf(" (code=%s, signal=%s)", codeStr, sigStr)
	tail := ""
	if info.StderrTail != "" {
		tail = " DSH stderr (last lines):\n" + info.StderrTail
	}

	s.mu.Lock()
	var out []EmittedEvent
	for _, sess := range s.sessions {
		if sess.Closed || sess.Closing {
			continue
		}
		for _, turnID := range sess.TurnOrder {
			turn := sess.TurnState[turnID]
			if turn == nil || turn.Terminal {
				continue
			}
			details := map[string]any{"runtimeExited": true}
			if info.Code != nil {
				details["exitCode"] = *info.Code
			}
			if info.Signal != nil {
				details["signal"] = *info.Signal
			}
			out = append(out, s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnFailed, map[string]any{
				"error": map[string]any{
					"domainCode": string(proxysdk.DomainRuntimeError),
					"message":    fmt.Sprintf("The shared DSH runtime process exited%s before the turn reached a terminal state.%s", exitDesc, tail),
					"retryable":  false,
					"details":    details,
				},
			}, sess.Sequence+1, "runtime_ended")...)
		}
		if len(sess.PendingGianTurns) > 0 {
			nativeID := sess.NativeSessionID
			if nativeID == "" {
				nativeID = sess.ID
			}
			for _, pendingTurnID := range sess.PendingGianTurns {
				if existing := sess.TurnState[pendingTurnID]; existing != nil {
					if existing.Terminal {
						continue
					}
					details := map[string]any{"runtimeExited": true}
					if info.Code != nil {
						details["exitCode"] = *info.Code
					}
					if info.Signal != nil {
						details["signal"] = *info.Signal
					}
					out = append(out, s.terminalEventLocked(sess, existing, proxysdk.NotifyTurnFailed, map[string]any{
						"error": map[string]any{
							"domainCode": string(proxysdk.DomainRuntimeError),
							"message":    fmt.Sprintf("The shared DSH runtime process exited%s before the turn reached a terminal state.%s", exitDesc, tail),
							"retryable":  false,
							"details":    details,
						},
					}, sess.Sequence+1, "runtime_ended")...)
					continue
				}
				turn := &TurnState{
					GianTurnID:   pendingTurnID,
					SourceTurnID: fmt.Sprintf("native-%s-pending-%s", nativeID, pendingTurnID),
					Started:      true,
					Content:      make(map[string]*ContentState),
					Steps:        make(map[string]*StepState),
					Activities:   make(map[string]*ActivityState),
					Interactions: make(map[string]*InteractionState),
					UsageSteps:   make(map[string]bool),
				}
				sess.TurnState[pendingTurnID] = turn
				sess.TurnOrder = append(sess.TurnOrder, pendingTurnID)
				sess.ActiveTurn = pendingTurnID
				sess.Sequence++
				out = append(out, EmittedEvent{
					Method: proxysdk.NotifyTurnStarted,
					Params: map[string]any{
						"eventId":      s.nextEventIDLocked(sess, "turn-started", sess.Sequence, pendingTurnID),
						"sessionId":    sess.ID,
						"streamId":     sess.StreamID,
						"sequence":     sess.Sequence,
						"turnId":       turn.GianTurnID,
						"sourceTurnId": turn.SourceTurnID,
						"emittedAt":    NowISO(),
						"data":         map[string]any{},
					},
				})
				details := map[string]any{"runtimeExited": true}
				if info.Code != nil {
					details["exitCode"] = *info.Code
				}
				if info.Signal != nil {
					details["signal"] = *info.Signal
				}
				out = append(out, s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnFailed, map[string]any{
					"error": map[string]any{
						"domainCode": string(proxysdk.DomainRuntimeError),
						"message":    fmt.Sprintf("The shared DSH runtime process exited%s before the turn reached a terminal state.%s", exitDesc, tail),
						"retryable":  false,
						"details":    details,
					},
				}, sess.Sequence+1, "runtime_ended")...)
			}
			sess.PendingGianTurns = nil
		}
		if sess.State != "closed" && sess.State != "error" {
			sess.State = "error"
			sess.UpdatedAt = NowISO()
			sess.Sequence++
			out = append(out, s.buildSessionUpdatedLocked(sess))
		}
	}
	s.mu.Unlock()
	s.emitAll(out)
}

// HandleBridgeNotification projects one inbound dsh-bridge notification.
func (s *DshProxyService) HandleBridgeNotification(notification BridgeNotification) {
	if notification.Method == "catalog.changed" {
		s.emit(proxysdk.NotifyCatalogChanged, map[string]any{
			"eventId":   HashID([]any{"catalog", s.catalogRevision, time.Now().UnixMilli()}),
			"emittedAt": NowISO(),
			"data":      map[string]any{"reason": "catalog-changed"},
		})
		return
	}

	bridgeSessionID, _ := notification.Params["sessionId"].(string)
	if bridgeSessionID == "" {
		return
	}

	s.mu.Lock()
	sess := s.sessionsByBridgeID[bridgeSessionID]
	if sess == nil || sess.Closed {
		s.mu.Unlock()
		return
	}

	var out []EmittedEvent
	switch notification.Method {
	case "agent.status":
		status, _ := notification.Params["status"].(string)
		if status == "running" {
			sess.State = "running"
		} else if sess.State == "running" || sess.State == "waiting_interaction" {
			sess.State = "idle"
		}
		sess.UpdatedAt = NowISO()
	case "agent.error", "runtime.error":
		sess.State = "error"
		sess.UpdatedAt = NowISO()
		sess.Sequence++
		out = append(out, s.buildSessionUpdatedLocked(sess))
	case "interaction.requested":
		out = s.onInteractionRequestedLocked(sess, notification)
	case "interaction.resolved":
		out = s.onInteractionResolvedLocked(sess, notification)
	case "subagent.started", "subagent.finished":
		out = s.onSubagentLocked(sess, notification.Method, notification)
	case "subagent.activity":
		out = s.onSubagentActivityLocked(sess, notification)
	case "session.event":
		out = s.onSessionEventLocked(sess, notification)
	}
	s.mu.Unlock()
	s.emitAll(out)
}

func (s *DshProxyService) nextEventIDLocked(sess *AttachedSession, projectionKind string, nativeSeq int, identity ...any) string {
	nativeID := sess.NativeSessionID
	if nativeID == "" {
		nativeID = sess.ID
	}
	rev := sess.TurnConfigOptionsRevision
	if rev == "" {
		rev = s.catalogRevision
	}
	parts := make([]any, 0, 5+len(identity))
	parts = append(parts, PluginID, nativeID, projectionKind, nativeSeq)
	parts = append(parts, identity...)
	parts = append(parts, rev)
	return HashID(parts)
}

func (s *DshProxyService) buildSessionUpdatedLocked(sess *AttachedSession) EmittedEvent {
	return EmittedEvent{
		Method: proxysdk.NotifySessionUpdated,
		Params: map[string]any{
			"eventId":   s.nextEventIDLocked(sess, "session-updated", sess.Sequence),
			"sessionId": sess.ID,
			"streamId":  sess.StreamID,
			"sequence":  sess.Sequence,
			"emittedAt": NowISO(),
			"data": map[string]any{
				"state":     sess.State,
				"updatedAt": sess.UpdatedAt,
			},
		},
	}
}

func (s *DshProxyService) onSessionEventLocked(sess *AttachedSession, notification BridgeNotification) []EmittedEvent {
	evType, _ := notification.Params["type"].(string)
	data, _ := notification.Params["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	nativeSeq := sess.Sequence
	if n, ok := asInt(notification.Params["nativeSeq"]); ok {
		nativeSeq = n
	}

	switch evType {
	case "turn/start":
		return s.onTurnStartLocked(sess, data, nativeSeq)
	case "turn/end":
		return s.onTurnEndLocked(sess, data, nativeSeq)
	case "step/start":
		return s.onStepStartLocked(sess, data, nativeSeq)
	case "step/end":
		return s.onStepEndLocked(sess, data, nativeSeq)
	case "assistant/chunk":
		return s.onAssistantChunkLocked(sess, data, nativeSeq)
	case "assistant/message":
		return s.onAssistantMessageLocked(sess, data, nativeSeq)
	case "tool/call":
		return s.onToolCallLocked(sess, data, nativeSeq)
	case "tool/result":
		return s.onToolResultLocked(sess, data, nativeSeq)
	case "user/message":
		s.onUserMessageLocked(sess, data, nativeSeq)
		return nil
	case "request/header":
		return s.onRequestHeaderLocked(sess, data, nativeSeq)
	case "request/context":
		return s.onRequestContextLocked(sess, data, nativeSeq)
	case "todo/write":
		return s.onTodoWriteLocked(sess, data, nativeSeq)
	case "approval/asked", "approval/decided", "session/end-seed":
		return nil
	default:
		if strings.HasPrefix(evType, "agent/inbox/") {
			return nil
		}
		return s.onGenericEventLocked(sess, evType, data, nativeSeq)
	}
}

func (s *DshProxyService) turnForNativeLocked(sess *AttachedSession, nativeTurn int) *TurnState {
	nativeID := sess.NativeSessionID
	if nativeID == "" {
		nativeID = sess.ID
	}
	target := SourceTurnID(nativeID, nativeTurn)
	for _, tid := range sess.TurnOrder {
		if turn := sess.TurnState[tid]; turn != nil && turn.SourceTurnID == target {
			return turn
		}
	}
	return nil
}

func (s *DshProxyService) acceptTurnLocked(sess *AttachedSession, nativeTurn int) *TurnState {
	if found := s.turnForNativeLocked(sess, nativeTurn); found != nil {
		return found
	}
	// Never fabricate a live turn without an accepted host turn.start (guards
	// against late/unsolicited native turn/start events leaking onto a stream).
	if len(sess.PendingGianTurns) == 0 {
		return nil
	}
	gianTurn := sess.PendingGianTurns[0]
	sess.PendingGianTurns = sess.PendingGianTurns[1:]
	nativeID := sess.NativeSessionID
	if nativeID == "" {
		nativeID = sess.ID
	}
	identity := SourceTurnID(nativeID, nativeTurn)
	var tr *interruptTrack
	if sess.PendingInterrupted != nil {
		if existingTrack := sess.PendingInterrupted[gianTurn]; existingTrack != nil {
			tr = existingTrack
			delete(sess.PendingInterrupted, gianTurn)
		}
	}
	turn := &TurnState{
		GianTurnID:        gianTurn,
		SourceTurnID:      identity,
		Interactions:      make(map[string]*InteractionState),
		Activities:        make(map[string]*ActivityState),
		Steps:             make(map[string]*StepState),
		Content:           make(map[string]*ContentState),
		UsageSteps:        make(map[string]bool),
		SequenceBase:      sess.Sequence,
		InterruptAccepted: tr.active(),
		InterruptTrack:    tr,
	}
	sess.TurnState[gianTurn] = turn
	sess.TurnOrder = append(sess.TurnOrder, gianTurn)
	sess.SourceTurnByGianTurn[gianTurn] = identity
	s.sourceTurnByIdentity[identity] = true
	return turn
}

func (s *DshProxyService) onTurnStartLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.acceptTurnLocked(sess, nativeTurn)
	if turn == nil || turn.Started {
		return nil
	}
	turn.Started = true
	sess.ActiveTurn = turn.GianTurnID
	sess.Sequence++
	out := []EmittedEvent{{
		Method: proxysdk.NotifyTurnStarted,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "turn-started", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         map[string]any{},
		},
	}}
	if pending := sess.PendingModelReselect; pending != nil && pending.TurnID == turn.GianTurnID {
		sess.PendingModelReselect = nil
		activityID := "model-reselect-" + turn.GianTurnID
		turn.Activities[activityID] = &ActivityState{
			ID:             activityID,
			Status:         "succeeded",
			EnteredRunning: true,
		}
		turn.ActivityOrder = append(turn.ActivityOrder, activityID)
		sess.Sequence++
		out = append(out, EmittedEvent{
			Method: proxysdk.NotifyActivityUpdated,
			Params: map[string]any{
				"eventId":      s.nextEventIDLocked(sess, "model-reselect", nativeSeq, activityID),
				"sessionId":    sess.ID,
				"streamId":     sess.StreamID,
				"sequence":     sess.Sequence,
				"turnId":       turn.GianTurnID,
				"sourceTurnId": turn.SourceTurnID,
				"emittedAt":    NowISO(),
				"data": map[string]any{
					"activityId": activityID,
					"kind":       "model-reselect",
					"title":      "Reselect model",
					"status":     "succeeded",
					"presentation": map[string]any{
						"type": "notice",
						"tone": "warning",
						"data": map[string]any{
							"message": fmt.Sprintf(
								`Saved model "%s" is no longer available. This turn uses "%s". Reselect a model for later turns.`,
								pending.RetiredModel, pending.FallbackModel,
							),
						},
					},
				},
			},
		})
	}
	return out
}

func (s *DshProxyService) terminalEventLocked(
	sess *AttachedSession,
	turn *TurnState,
	method string,
	data map[string]any,
	nativeSeq int,
	finalizeOutcome string,
) []EmittedEvent {
	if turn.Terminal {
		return nil
	}
	var out []EmittedEvent
	for _, iid := range turn.InteractionOrder {
		inter := turn.Interactions[iid]
		if inter != nil && !inter.Resolved {
			inter.Resolved = true
			sess.Sequence++
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyInteractionResolved,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "interaction-resolved", nativeSeq, inter.ID),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data": map[string]any{
						"interactionId": inter.ID,
						"outcome":       finalizeOutcome,
					},
				},
			})
		}
	}
	for _, aid := range turn.ActivityOrder {
		act := turn.Activities[aid]
		if act != nil && act.EnteredRunning && !terminalActivity[act.Status] {
			act.Status = "cancelled"
			sess.Sequence++
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyActivityUpdated,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "activity-final", nativeSeq, act.ID),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data": map[string]any{
						"activityId":   act.ID,
						"kind":         act.ID,
						"title":        act.ID,
						"status":       "cancelled",
						"presentation": map[string]any{"type": "generic"},
					},
				},
			})
		}
	}
	for _, sid := range turn.StepOrder {
		st := turn.Steps[sid]
		if st != nil && st.EnteredRunning && st.Status == "running" {
			st.Status = "failed"
			sess.Sequence++
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyStepUpdated,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "step-final", nativeSeq, st.ID),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data": map[string]any{
						"stepId": st.ID,
						"index":  0,
						"status": "failed",
					},
				},
			})
		}
	}
	for _, cid := range turn.ContentOrder {
		c := turn.Content[cid]
		if c != nil && c.Open {
			c.Open = false
			sess.Sequence++
			cdata := map[string]any{
				"contentId": c.ID,
				"kind":      c.Kind,
			}
			if c.Format != "" {
				cdata["format"] = c.Format
			}
			if c.StepID != "" {
				cdata["stepId"] = c.StepID
			}
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyContentCompleted,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "content-final", nativeSeq, c.ID),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data":         cdata,
				},
			})
		}
	}

	turn.Terminal = true
	sess.ActiveTurn = ""
	sess.State = "idle"
	sess.Sequence++
	out = append(out, EmittedEvent{
		Method: method,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, method, nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         data,
		},
	})
	sess.UpdatedAt = NowISO()
	sess.Sequence++
	out = append(out, s.buildSessionUpdatedLocked(sess))
	return out
}

func (s *DshProxyService) onTurnEndLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	reason, _ := data["reason"].(map[string]any)
	kind, _ := reason["kind"].(string)
	if kind == "" {
		kind = "completed"
	}
	abortReason, _ := reason["reason"].(map[string]any)
	abortKind, _ := abortReason["kind"].(string)
	if abortKind == "" {
		abortKind = "unknown"
	}

	switch kind {
	case "completed":
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": "completed"}, nativeSeq, "turn_ended")
	case "max-tokens":
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": "limit_reached"}, nativeSeq, "turn_ended")
	case "blocked":
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": "refused"}, nativeSeq, "turn_ended")
	case "aborted":
		stopReason := "cancelled"
		if abortKind == "user" && turn.InterruptAccepted {
			stopReason = "interrupted"
		}
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": stopReason}, nativeSeq, "turn_ended")
	case "interrupted":
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnFailed, map[string]any{
			"error": map[string]any{
				"domainCode": string(proxysdk.DomainRuntimeError),
				"message":    "Native turn was interrupted by persistence crash repair.",
				"retryable":  false,
				"details":    map[string]any{"crashRepaired": true},
			},
		}, nativeSeq, "turn_ended")
	case "error":
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnFailed, map[string]any{
			"error": NativeTurnError(reason["error"], s.opts.DSHHome),
		}, nativeSeq, "turn_ended")
	default:
		return s.terminalEventLocked(sess, turn, proxysdk.NotifyTurnCompleted, map[string]any{"stopReason": "other"}, nativeSeq, "turn_ended")
	}
}

func (s *DshProxyService) onStepStartLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	step, _ := asInt(data["step"])
	stepID := StepIDFor(turn.SourceTurnID, step)
	if _, exists := turn.Steps[stepID]; !exists {
		turn.StepOrder = append(turn.StepOrder, stepID)
	}
	turn.Steps[stepID] = &StepState{ID: stepID, Status: "running", EnteredRunning: true}
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyStepUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "step-updated", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         map[string]any{"stepId": stepID, "index": step, "status": "running"},
		},
	}}
}

func (s *DshProxyService) onStepEndLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	step, _ := asInt(data["step"])
	stepID := StepIDFor(turn.SourceTurnID, step)
	if st := turn.Steps[stepID]; st != nil {
		st.Status = "completed"
	}
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyStepUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "step-updated", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         map[string]any{"stepId": stepID, "index": step, "status": "completed"},
		},
	}}
}

func assistantContentLocked(turn *TurnState, step int, kind string, index int) *ContentState {
	stepID := StepIDFor(turn.SourceTurnID, step)
	contentID := ContentIDFor(turn.SourceTurnID, step, kind, index)
	if prior := turn.Content[contentID]; prior != nil {
		return prior
	}
	format := ""
	if kind == "text" {
		format = "markdown"
	}
	st := &ContentState{
		ID:     contentID,
		Kind:   kind,
		Format: format,
		StepID: stepID,
		Open:   true,
	}
	turn.Content[contentID] = st
	turn.ContentOrder = append(turn.ContentOrder, contentID)
	return st
}

func (s *DshProxyService) onAssistantChunkLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	step, _ := asInt(data["step"])
	chunk, _ := data["chunk"].(map[string]any)
	if chunk == nil {
		return nil
	}
	var kind string
	switch chunk["type"] {
	case "reasoning-delta":
		kind = "reasoning"
	case "text-delta":
		kind = "text"
	default:
		return nil
	}
	index, _ := asInt(chunk["index"])
	delta, ok := chunk["text"].(string)
	if !ok {
		if d, ok2 := chunk["delta"].(string); ok2 {
			delta = d
		}
	}
	if delta == "" {
		return nil
	}
	st := assistantContentLocked(turn, step, kind, index)
	if !st.Open {
		return nil
	}
	sess.Sequence++
	var eventID string
	if attemptID, ok := data["liveAttemptId"].(string); ok && attemptID != "" {
		if chunkIdx, ok2 := asInt(data["liveChunkIndex"]); ok2 {
			nativeID := sess.NativeSessionID
			if nativeID == "" {
				nativeID = sess.ID
			}
			eventID = HashID([]any{nativeID, "assistant-stream", attemptID, chunkIdx})
		}
	}
	if eventID == "" {
		eventID = s.nextEventIDLocked(sess, "content-delta", nativeSeq)
	}
	payload := map[string]any{
		"contentId": st.ID,
		"kind":      st.Kind,
		"delta":     delta,
	}
	if st.Format != "" {
		payload["format"] = st.Format
	}
	if st.StepID != "" {
		payload["stepId"] = st.StepID
	}
	return []EmittedEvent{{
		Method: proxysdk.NotifyContentDelta,
		Params: map[string]any{
			"eventId":      eventID,
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         payload,
		},
	}}
}

func (s *DshProxyService) onAssistantMessageLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	step, _ := asInt(data["step"])
	message, _ := data["message"].(map[string]any)
	blocks, _ := message["content"].([]any)
	var out []EmittedEvent
	for idx, rawBlock := range blocks {
		block, _ := rawBlock.(map[string]any)
		if block == nil {
			continue
		}
		var kind string
		switch block["type"] {
		case "reasoning":
			kind = "reasoning"
		case "text":
			kind = "text"
		default:
			continue
		}
		st := assistantContentLocked(turn, step, kind, idx)
		if !st.Open {
			continue
		}
		st.Open = false
		sess.Sequence++
		text, _ := block["text"].(string)
		payload := map[string]any{
			"contentId": st.ID,
			"kind":      st.Kind,
			"content":   text,
		}
		if st.Format != "" {
			payload["format"] = st.Format
		}
		if st.StepID != "" {
			payload["stepId"] = st.StepID
		}
		out = append(out, EmittedEvent{
			Method: proxysdk.NotifyContentCompleted,
			Params: map[string]any{
				"eventId":      s.nextEventIDLocked(sess, "content-completed", nativeSeq, st.ID),
				"sessionId":    sess.ID,
				"streamId":     sess.StreamID,
				"sequence":     sess.Sequence,
				"turnId":       turn.GianTurnID,
				"sourceTurnId": turn.SourceTurnID,
				"emittedAt":    NowISO(),
				"data":         payload,
			},
		})
	}

	if usage, ok := data["usage"].(map[string]any); ok && usage != nil {
		stepID := StepIDFor(turn.SourceTurnID, step)
		if !turn.UsageSteps[stepID] {
			turn.UsageSteps[stepID] = true
			sess.Sequence++
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyUsageUpdated,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "usage-updated", nativeSeq),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data":         UsageFromNative(usage, stepID, sess.ContextWindow),
				},
			})
		}
	}
	return out
}

func (s *DshProxyService) onToolCallLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	callID, _ := data["callId"].(string)
	name, _ := data["name"].(string)
	step, _ := asInt(data["step"])
	argsStr, _ := data["arguments"].(string)
	if _, exists := turn.Activities[callID]; !exists {
		turn.ActivityOrder = append(turn.ActivityOrder, callID)
	}
	turn.Activities[callID] = &ActivityState{ID: callID, Name: name, Status: "running", EnteredRunning: true}
	safeArgs := proxysdk.RedactToolText(argsStr)
	presData := proxysdk.BoundPresentationData("tool", map[string]any{
		"name":  name,
		"input": boundActivityString(safeArgs),
	}, proxysdk.MaxActivityJSONBytes)
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyActivityUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "activity-updated", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"activityId": callID,
				"kind":       name,
				"title":      name,
				"status":     "running",
				"stepId":     StepIDFor(turn.SourceTurnID, step),
				"presentation": map[string]any{
					"type": "tool",
					"data": presData,
				},
			},
		},
	}}
}

func (s *DshProxyService) onToolResultLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	message, _ := data["message"].(map[string]any)
	callID, _ := message["callId"].(string)
	activityID := callID
	if activityID == "" {
		activityID = fmt.Sprintf("tool-%d", nativeSeq)
	}
	status := "succeeded"
	if data["error"] != nil {
		if b, isBool := data["error"].(bool); !isBool || b {
			status = "failed"
		}
	}
	toolName := ""
	if callID != "" {
		if act := turn.Activities[callID]; act != nil {
			act.Status = status
			toolName = act.Name
		}
	}
	if toolName == "" {
		toolName, _ = message["name"].(string)
	}
	if toolName == "" {
		toolName, _ = data["name"].(string)
	}
	if toolName == "" {
		toolName = activityID
	}
	safeContent := proxysdk.RedactToolValue(message["content"])
	contentVal, _ := boundActivityPayload(safeContent)
	outputBytes, _ := proxysdk.MarshalCompactJSON(contentVal)
	if contentVal == nil {
		outputBytes = []byte(`""`)
	}
	outputStr := boundActivityString(string(outputBytes))
	presData := proxysdk.BoundPresentationData("tool", map[string]any{
		"name":   toolName,
		"output": outputStr,
	}, proxysdk.MaxActivityJSONBytes)
	detailsVal := proxysdk.BoundJSONField(map[string]any{
		"native": contentVal,
	}, proxysdk.MaxActivityJSONBytes)

	sess.Sequence++
	out := []EmittedEvent{{
		Method: proxysdk.NotifyActivityUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "activity-updated", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"activityId": activityID,
				"kind":       toolName,
				"title":      toolName,
				"status":     status,
				"presentation": map[string]any{
					"type": "tool",
					"data": presData,
				},
				"details": detailsVal,
			},
		},
	}}

	diffs := DiffsFromMeta(data["meta"])
	if len(diffs) > 0 {
		nativeID := sess.NativeSessionID
		if nativeID == "" {
			nativeID = sess.ID
		}
		keyCall := callID
		if keyCall == "" {
			keyCall = fmt.Sprintf("%d", nativeSeq)
		}
		for idx, file := range diffs {
			sess.Sequence++
			diffID := HashID([]any{nativeID, "diff", keyCall, file.Path, idx})
			out = append(out, EmittedEvent{
				Method: proxysdk.NotifyDiffUpdated,
				Params: map[string]any{
					"eventId":      s.nextEventIDLocked(sess, "diff-updated", nativeSeq, diffID),
					"sessionId":    sess.ID,
					"streamId":     sess.StreamID,
					"sequence":     sess.Sequence,
					"turnId":       turn.GianTurnID,
					"sourceTurnId": turn.SourceTurnID,
					"emittedAt":    NowISO(),
					"data": map[string]any{
						"diffId":    diffID,
						"diff":      proxysdk.RedactToolText(UnifiedDiff(file)),
						"truncated": false,
						"files": []map[string]any{
							{"path": file.Path, "status": DiffStatusFor(file)},
						},
					},
				},
			})
		}
	}
	return out
}

func (s *DshProxyService) onUserMessageLocked(sess *AttachedSession, data map[string]any, nativeSeq int) {
	source, _ := data["source"].(string)
	if source == "" || source == "gian" {
		return
	}
	sess.ExternalUserMessages = append(sess.ExternalUserMessages, ExternalUserMessage{Seq: nativeSeq, Data: data})
}

func (s *DshProxyService) onRequestHeaderLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	nativeTurn, _ := asInt(data["turn"])
	turn := s.turnForNativeLocked(sess, nativeTurn)
	if turn == nil {
		return nil
	}
	step, _ := asInt(data["step"])
	reason := "initial"
	switch data["reason"] {
	case "resume":
		reason = "resume"
	case "change":
		reason = "change"
	}
	header, _ := data["header"].(map[string]any)
	config, _ := header["config"].(map[string]any)
	stepID := StepIDFor(turn.SourceTurnID, step)
	payload := map[string]any{
		"requestId": "request-" + stepID,
		"reason":    reason,
		"stepId":    stepID,
	}
	if model, ok := config["model"].(string); ok && model != "" {
		m := map[string]any{"id": model}
		if provider, ok2 := config["provider"].(string); ok2 && provider != "" {
			m["provider"] = provider
		}
		payload["model"] = m
	}
	if sysPrompt, ok := header["system"].(string); ok {
		payload["systemPrompt"] = map[string]any{"text": sysPrompt, "truncated": false}
	}
	if rawTools, ok := header["tools"].([]any); ok {
		tools := make([]map[string]any, 0, len(rawTools))
		for _, rt := range rawTools {
			tm, _ := rt.(map[string]any)
			name, _ := tm["name"].(string)
			tools = append(tools, map[string]any{"name": name})
		}
		payload["tools"] = tools
	}
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyRequestUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "request-updated", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         payload,
		},
	}}
}

func (s *DshProxyService) onRequestContextLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	cw := ContextWindowOf(data["contextWindow"])
	sess.ContextWindow = cw
	if sess.ActiveTurn == "" {
		return nil
	}
	turn := sess.TurnState[sess.ActiveTurn]
	if turn == nil {
		return nil
	}
	payload := map[string]any{
		"requestId": "request-" + turn.SourceTurnID,
		"reason":    "change",
	}
	if cw != nil {
		payload["context"] = map[string]any{"window": *cw}
	}
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyRequestUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "request-context", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         payload,
		},
	}}
}

func (s *DshProxyService) onTodoWriteLocked(sess *AttachedSession, data map[string]any, nativeSeq int) []EmittedEvent {
	if sess.ActiveTurn == "" {
		return nil
	}
	turn := sess.TurnState[sess.ActiveTurn]
	if turn == nil {
		return nil
	}
	rawTodos, _ := data["todos"].([]any)
	nativeID := sess.NativeSessionID
	if nativeID == "" {
		nativeID = sess.ID
	}
	steps := make([]map[string]any, 0, len(rawTodos))
	for i, rt := range rawTodos {
		tm, _ := rt.(map[string]any)
		content, _ := tm["content"].(string)
		steps = append(steps, map[string]any{
			"id":     HashID([]any{nativeID, "todo", i, content}),
			"text":   content,
			"status": TodoStatusFor(tm["status"]),
		})
	}
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyPlanUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "plan-updated", nativeSeq),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"planId": "plan-" + nativeID,
				"title":  "Todo list",
				"steps":  steps,
			},
		},
	}}
}

func (s *DshProxyService) onSubagentActivityLocked(sess *AttachedSession, notification BridgeNotification) []EmittedEvent {
	if sess.ActiveTurn == "" {
		return nil
	}
	turn := sess.TurnState[sess.ActiveTurn]
	if turn == nil {
		return nil
	}
	agentID, _ := notification.Params["agentId"].(string)
	if agentID == "" {
		return nil
	}
	callID, _ := notification.Params["callId"].(string)
	name, _ := notification.Params["name"].(string)
	if name == "" {
		name = "tool"
	}
	isCall := notification.Params["kind"] == "tool/call"
	status := "succeeded"
	if isCall {
		status = "running"
	} else if errFlag, _ := notification.Params["error"].(bool); errFlag {
		status = "failed"
	}
	activityID := "child-" + agentID
	if callID != "" {
		activityID += "-" + callID
	}
	if act := turn.Activities[activityID]; act != nil {
		act.Status = status
	} else {
		turn.Activities[activityID] = &ActivityState{ID: activityID, Status: status, EnteredRunning: true}
		turn.ActivityOrder = append(turn.ActivityOrder, activityID)
	}
	sess.Sequence++
	return []EmittedEvent{{
		Method: proxysdk.NotifyActivityUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "subagent-activity", sess.Sequence, activityID),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"activityId": activityID,
				"kind":       name,
				"title":      name,
				"status":     status,
				"presentation": map[string]any{
					"type": "tool",
					"data": map[string]any{
						"name":    name,
						"agentId": agentID,
					},
				},
				"details": map[string]any{
					"subagent":      agentID,
					"childNativeId": notification.Params["childNativeId"],
				},
			},
		},
	}}
}

func (s *DshProxyService) onGenericEventLocked(sess *AttachedSession, evType string, data map[string]any, nativeSeq int) []EmittedEvent {
	if sess.ActiveTurn == "" {
		return nil
	}
	turn := sess.TurnState[sess.ActiveTurn]
	if turn == nil {
		return nil
	}
	activityID := fmt.Sprintf("generic-%s-%d", turn.SourceTurnID, nativeSeq)
	if _, exists := turn.Activities[activityID]; !exists {
		turn.ActivityOrder = append(turn.ActivityOrder, activityID)
	}
	turn.Activities[activityID] = &ActivityState{ID: activityID, Status: "succeeded", EnteredRunning: true}
	sess.Sequence++
	boundedData, _ := boundActivityPayload(data)
	detailsVal := proxysdk.BoundJSONField(boundedData, proxysdk.MaxActivityJSONBytes)
	return []EmittedEvent{{
		Method: proxysdk.NotifyActivityUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "activity-generic", nativeSeq, activityID),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data": map[string]any{
				"activityId":   activityID,
				"kind":         evType,
				"title":        evType,
				"status":       "succeeded",
				"presentation": map[string]any{"type": "generic"},
				"details":      detailsVal,
			},
		},
	}}
}

func (s *DshProxyService) onInteractionRequestedLocked(sess *AttachedSession, notification BridgeNotification) []EmittedEvent {
	params := notification.Params
	var turn *TurnState
	if sess.ActiveTurn != "" {
		turn = sess.TurnState[sess.ActiveTurn]
	} else if t, ok := asInt(params["turn"]); ok {
		turn = s.turnForNativeLocked(sess, t)
	}
	if turn == nil {
		return nil
	}
	interactionID, _ := params["interactionId"].(string)
	if interactionID == "" {
		interactionID = "native-interaction-" + turn.SourceTurnID
	}
	if _, exists := turn.Interactions[interactionID]; exists {
		return nil
	}

	rawActions, _ := params["actions"].([]any)
	actions := make([]map[string]any, 0, len(rawActions))
	actionIDs := make([]string, 0, len(rawActions))
	for _, ra := range rawActions {
		am, _ := ra.(map[string]any)
		if am == nil {
			continue
		}
		aid, _ := am["id"].(string)
		label, _ := am["label"].(string)
		style, _ := am["style"].(string)
		if style != "primary" && style != "secondary" && style != "danger" {
			style = "secondary"
		}
		actions = append(actions, map[string]any{"id": aid, "label": label, "style": style})
		actionIDs = append(actionIDs, aid)
	}
	if len(actions) == 0 {
		actions = append(actions, map[string]any{"id": "submit", "label": "Submit", "style": "primary"})
		actionIDs = append(actionIDs, "submit")
	}

	rawInputs, _ := params["inputs"].([]any)
	inputs := make([]map[string]any, 0, len(rawInputs))
	for _, ri := range rawInputs {
		im, _ := ri.(map[string]any)
		if im == nil {
			continue
		}
		inType, _ := im["type"].(string)
		switch inType {
		case "text", "multiline_text", "single_select", "multi_select", "boolean":
		default:
			inType = "text"
		}
		item := map[string]any{
			"id":       strOf(im["id"]),
			"type":     inType,
			"label":    strOf(im["label"]),
			"required": im["required"] == true,
		}
		if rawChoices, ok := im["choices"].([]any); ok {
			choices := make([]map[string]any, 0, len(rawChoices))
			for _, rc := range rawChoices {
				cm, _ := rc.(map[string]any)
				choices = append(choices, map[string]any{
					"value":       strOf(cm["value"]),
					"displayName": strOf(cm["displayName"]),
				})
			}
			item["choices"] = choices
		}
		if im["sensitive"] == true {
			item["sensitive"] = true
		}
		inputs = append(inputs, item)
	}

	turn.Interactions[interactionID] = &InteractionState{
		ID:        interactionID,
		Actions:   actionIDs,
		Requested: true,
	}
	turn.InteractionOrder = append(turn.InteractionOrder, interactionID)
	sess.State = "waiting_interaction"
	sess.Sequence++

	identitySeq := sess.Sequence
	if n, ok := asInt(params["nativeSeq"]); ok {
		identitySeq = n
	}
	kindStr, _ := params["kind"].(string)
	presKind := "choice"
	switch kindStr {
	case "approval":
		presKind = "permission"
	case "question":
		presKind = "question"
	case "plan_review":
		presKind = "confirmation"
	}
	payload := map[string]any{
		"interactionId": interactionID,
		"presentation":  map[string]any{"kind": presKind},
		"inputs":        inputs,
		"actions":       actions,
	}
	if title, ok := params["title"].(string); ok {
		payload["title"] = proxysdk.RedactToolText(title)
	}
	if desc, ok := params["description"].(string); ok {
		payload["description"] = proxysdk.RedactToolText(desc)
	}
	if ctxMap, ok := params["context"].(map[string]any); ok && ctxMap != nil {
		payload["context"] = proxysdk.RedactToolValue(ctxMap)
	}

	return []EmittedEvent{{
		Method: proxysdk.NotifyInteractionRequested,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "interaction-requested", identitySeq, interactionID),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         payload,
		},
	}}
}

func (s *DshProxyService) onInteractionResolvedLocked(sess *AttachedSession, notification BridgeNotification) []EmittedEvent {
	params := notification.Params
	interactionID, _ := params["interactionId"].(string)
	outcome := "cancelled"
	if params["outcome"] == "submitted" {
		outcome = "submitted"
	}
	actionID, hasAction := params["actionId"].(string)

	var turn *TurnState
	if sess.ActiveTurn != "" {
		turn = sess.TurnState[sess.ActiveTurn]
	}
	if turn == nil {
		for _, tid := range sess.TurnOrder {
			if cand := sess.TurnState[tid]; cand != nil && cand.Interactions[interactionID] != nil {
				turn = cand
				break
			}
		}
	}
	if turn == nil {
		return nil
	}
	inter := turn.Interactions[interactionID]
	if inter == nil || inter.Resolved {
		return nil
	}
	inter.Resolved = true
	sess.State = "running"
	sess.Sequence++
	identitySeq := sess.Sequence
	if n, ok := asInt(params["nativeSeq"]); ok {
		identitySeq = n
	}
	payload := map[string]any{
		"interactionId": interactionID,
		"outcome":       outcome,
	}
	if outcome == "submitted" && hasAction && actionID != "" {
		payload["actionId"] = actionID
	}
	if summary, ok := params["displaySummary"].(string); ok {
		payload["displaySummary"] = summary
	}
	return []EmittedEvent{{
		Method: proxysdk.NotifyInteractionResolved,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "interaction-resolved", identitySeq, interactionID),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         payload,
		},
	}}
}

func (s *DshProxyService) onSubagentLocked(sess *AttachedSession, method string, notification BridgeNotification) []EmittedEvent {
	if sess.ActiveTurn == "" {
		return nil
	}
	turn := sess.TurnState[sess.ActiveTurn]
	if turn == nil {
		return nil
	}
	agentID, _ := notification.Params["agentId"].(string)
	if agentID == "" {
		agentID = fmt.Sprintf("child-%d", time.Now().UnixMilli())
	}
	rawState := "completed"
	if method == "subagent.started" {
		rawState = "running"
	} else if st, ok := notification.Params["state"].(string); ok && st != "" {
		rawState = st
	}
	agentState := "completed"
	switch rawState {
	case "running", "completed", "failed", "interrupted":
		agentState = rawState
	case "cancelled":
		agentState = "interrupted"
	}
	activityStatus := "cancelled"
	switch agentState {
	case "running":
		activityStatus = "running"
	case "completed":
		activityStatus = "succeeded"
	case "failed":
		activityStatus = "failed"
	}
	sess.Sequence++
	payload := map[string]any{
		"activityId": agentID,
		"kind":       "subagent",
		"title":      agentID,
		"status":     activityStatus,
		"presentation": map[string]any{
			"type": "agent",
			"data": map[string]any{
				"agentId": agentID,
				"state":   agentState,
			},
		},
	}
	if stopReason, ok := notification.Params["stopReason"].(string); ok {
		payload["details"] = map[string]any{"stopReason": stopReason}
	}
	return []EmittedEvent{{
		Method: proxysdk.NotifyActivityUpdated,
		Params: map[string]any{
			"eventId":      s.nextEventIDLocked(sess, "subagent-"+method, sess.Sequence, agentID),
			"sessionId":    sess.ID,
			"streamId":     sess.StreamID,
			"sequence":     sess.Sequence,
			"turnId":       turn.GianTurnID,
			"sourceTurnId": turn.SourceTurnID,
			"emittedAt":    NowISO(),
			"data":         payload,
		},
	}}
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

func asNonNegInt64(v any) (int64, bool) {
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
		if n >= 0 && math.Trunc(n) == n && !math.IsInf(n, 0) && !math.IsNaN(n) && n <= 9007199254740991 {
			return int64(n), true
		}
	}
	return 0, false
}

func asNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		if !math.IsInf(n, 0) && !math.IsNaN(n) {
			return n, true
		}
	}
	return 0, false
}

func strOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}
