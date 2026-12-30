package proxysdk

import (
	"fmt"
	"sync"
	"time"
)

// NotificationSink emits a raw JSON-RPC notification.
type NotificationSink func(method string, params any)

// StreamSequencer maintains strictly monotonic per-stream sequence numbers
// starting at 1, safe for concurrent use.
type StreamSequencer struct {
	mu   sync.Mutex
	seqs map[string]int
}

// NewStreamSequencer creates a new per-stream sequence tracker.
func NewStreamSequencer() *StreamSequencer {
	return &StreamSequencer{seqs: make(map[string]int)}
}

// Next returns the next sequence number (1, 2, 3, ...) for streamID.
func (s *StreamSequencer) Next(streamID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seqs[streamID]++
	return s.seqs[streamID]
}

// Delete clears state for a closed stream.
func (s *StreamSequencer) Delete(streamID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seqs, streamID)
}

// ProcessNotificationParams is the envelope for process-scoped notifications.
type ProcessNotificationParams struct {
	EventID   string `json:"eventId"`
	EmittedAt string `json:"emittedAt"`
	Data      any    `json:"data"`
}

// SessionNotificationParams is the envelope for session-scoped notifications.
type SessionNotificationParams struct {
	EventID   string `json:"eventId"`
	StreamID  string `json:"streamId"`
	Sequence  int    `json:"sequence"`
	SessionID string `json:"sessionId"`
	EmittedAt string `json:"emittedAt"`
	Data      any    `json:"data"`
}

// TurnNotificationParams is the envelope for turn-scoped notifications.
type TurnNotificationParams struct {
	EventID      string `json:"eventId"`
	StreamID     string `json:"streamId"`
	Sequence     int    `json:"sequence"`
	SessionID    string `json:"sessionId"`
	TurnID       string `json:"turnId"`
	SourceTurnID string `json:"sourceTurnId"`
	EmittedAt    string `json:"emittedAt"`
	Data         any    `json:"data"`
}

// TurnScope identifies the target stream and turn for turn-scoped notifications.
type TurnScope struct {
	SessionID    string
	StreamID     string
	TurnID       string
	SourceTurnID string
}

// SessionScope identifies the target stream for session-scoped notifications.
type SessionScope struct {
	SessionID string
	StreamID  string
}

// Typed notification data payloads for all 19 canonical notifications.
type RuntimeErrorData struct {
	DomainCode DomainCode     `json:"domainCode"`
	Message    string         `json:"message"`
	Retryable  bool           `json:"retryable"`
	Details    map[string]any `json:"details"`
}

type InputRecordedData struct {
	Input []InputItem `json:"input"`
}

type ContentDeltaData struct {
	ContentID string `json:"contentId"`
	Kind      string `json:"kind"`
	Format    string `json:"format,omitempty"`
	StepID    string `json:"stepId,omitempty"`
	Delta     string `json:"delta"`
}

type ContentCompletedData struct {
	ContentID string `json:"contentId"`
	Kind      string `json:"kind"`
	Format    string `json:"format,omitempty"`
	StepID    string `json:"stepId,omitempty"`
	Content   string `json:"content,omitempty"`
}

type SessionUpdatedData struct {
	NativeSession      *NativeSessionID           `json:"nativeSession,omitempty"`
	State              string                     `json:"state,omitempty"`
	LastError          *string                    `json:"lastError,omitempty"`
	AvailableActions   map[string]AvailableAction `json:"availableActions,omitempty"`
	TurnConfigOptions  []ConfigOption             `json:"turnConfigOptions,omitempty"`
	TurnConfigRevision string                     `json:"turnConfigRevision,omitempty"`
	UpdatedAt          string                     `json:"updatedAt,omitempty"`
}

type TurnCompletedData struct {
	StopReason string `json:"stopReason"`
}

type TurnFailedData struct {
	Error RuntimeErrorData `json:"error"`
}

type ActivityPresentation struct {
	Type string `json:"type"`
	Tone string `json:"tone,omitempty"`
	Data any    `json:"data,omitempty"`
}

type ActivityUpdatedData struct {
	ActivityID   string               `json:"activityId"`
	Kind         string               `json:"kind"`
	Title        string               `json:"title"`
	Status       string               `json:"status"`
	StepID       string               `json:"stepId,omitempty"`
	Summary      string               `json:"summary,omitempty"`
	Presentation ActivityPresentation `json:"presentation"`
	Details      any                  `json:"details,omitempty"`
}

type StepUpdatedData struct {
	StepID string `json:"stepId"`
	Index  int    `json:"index"`
	Status string `json:"status"`
}

type LocalFileArtifact struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
	Size *int64 `json:"size,omitempty"`
}

type RequestUpdatedData struct {
	RequestID    string             `json:"requestId"`
	Reason       string             `json:"reason"`
	StepID       string             `json:"stepId,omitempty"`
	Model        map[string]any     `json:"model,omitempty"`
	Parameters   ConfigMap          `json:"parameters,omitempty"`
	SystemPrompt map[string]any     `json:"systemPrompt,omitempty"`
	Tools        []map[string]any   `json:"tools,omitempty"`
	Context      map[string]any     `json:"context,omitempty"`
	Truncated    *bool              `json:"truncated,omitempty"`
	Artifact     *LocalFileArtifact `json:"artifact,omitempty"`
}

type InteractionPresentation struct {
	Kind string `json:"kind"`
	Tone string `json:"tone,omitempty"`
}

// NewInteractionID keeps the diagnostic sequence while making the Host database
// key unique across connector processes, including restarts of the same session.
func NewInteractionID(prefix string, sequence int64) string {
	return fmt.Sprintf("%s-%s-%d", prefix, NewUUID(), sequence)
}

type InteractionRequestedData struct {
	InteractionID string                  `json:"interactionId"`
	Title         string                  `json:"title,omitempty"`
	Description   string                  `json:"description,omitempty"`
	Presentation  InteractionPresentation `json:"presentation"`
	Inputs        []InteractionInput      `json:"inputs"`
	Actions       []InteractionAction     `json:"actions"`
	Context       map[string]any          `json:"context,omitempty"`
}

type InteractionResolvedData struct {
	InteractionID  string `json:"interactionId"`
	Outcome        string `json:"outcome"`
	ActionID       string `json:"actionId,omitempty"`
	DisplaySummary string `json:"displaySummary,omitempty"`
}

type PlanStep struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"`
}

type PlanUpdatedData struct {
	PlanID string     `json:"planId"`
	Title  string     `json:"title"`
	Steps  []PlanStep `json:"steps"`
}

type DiffFileEntry struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type DiffUpdatedData struct {
	DiffID    string             `json:"diffId"`
	Diff      string             `json:"diff"`
	Truncated bool               `json:"truncated"`
	Files     []DiffFileEntry    `json:"files,omitempty"`
	Artifact  *LocalFileArtifact `json:"artifact,omitempty"`
}

type ContextUsage struct {
	Used   int64  `json:"used"`
	Window *int64 `json:"window,omitempty"`
}

type ConversationUsage struct {
	Mode              string `json:"mode"`
	InputTokens       *int64 `json:"inputTokens,omitempty"`
	OutputTokens      *int64 `json:"outputTokens,omitempty"`
	CachedInputTokens *int64 `json:"cachedInputTokens,omitempty"`
	CacheWriteTokens  *int64 `json:"-"`
	ReasoningTokens   *int64 `json:"-"`
	TotalTokens       *int64 `json:"totalTokens,omitempty"`
}

type UsageUpdatedData struct {
	StepID       string             `json:"stepId,omitempty"`
	HasContext   bool               `json:"-"`
	Context      *ContextUsage      `json:"context,omitempty"`
	Conversation *ConversationUsage `json:"conversation,omitempty"`
}

// MarshalJSON preserves explicit `"context": null` when HasContext is true and Context is nil.
func (u UsageUpdatedData) MarshalJSON() ([]byte, error) {
	m := make(map[string]any, 3)
	if u.StepID != "" {
		m["stepId"] = u.StepID
	}
	if u.HasContext || u.Context != nil {
		m["context"] = u.Context
	}
	if u.Conversation != nil {
		m["conversation"] = u.Conversation
	}
	return MarshalCompactJSON(m)
}

type InvalidationData struct {
	Reason   string `json:"reason"`
	Revision string `json:"revision,omitempty"`
}

// Notifier provides strongly-typed emitters for all 19 canonical notifications.
// Per-stream locking serializes sequence allocation and sink enqueue atomically.
type Notifier struct {
	sink      NotificationSink
	seqs      *StreamSequencer
	streamMu  sync.Mutex
	streamLks map[string]*sync.Mutex
}

// NewNotifier creates a typed Notifier writing to sink.
func NewNotifier(sink NotificationSink, seqs *StreamSequencer) *Notifier {
	if seqs == nil {
		seqs = NewStreamSequencer()
	}
	return &Notifier{
		sink:      sink,
		seqs:      seqs,
		streamLks: make(map[string]*sync.Mutex),
	}
}

func (n *Notifier) lockStream(streamID string) func() {
	n.streamMu.Lock()
	lk, ok := n.streamLks[streamID]
	if !ok {
		lk = &sync.Mutex{}
		n.streamLks[streamID] = lk
	}
	n.streamMu.Unlock()
	lk.Lock()
	return lk.Unlock
}

func nowISO() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (n *Notifier) emitProcess(method string, data any) {
	n.sink(method, ProcessNotificationParams{
		EventID:   NewUUID(),
		EmittedAt: nowISO(),
		Data:      data,
	})
}

func (n *Notifier) emitSession(scope SessionScope, method string, data any) {
	unlock := n.lockStream(scope.StreamID)
	defer unlock()
	n.sink(method, SessionNotificationParams{
		EventID:   NewUUID(),
		StreamID:  scope.StreamID,
		Sequence:  n.seqs.Next(scope.StreamID),
		SessionID: scope.SessionID,
		EmittedAt: nowISO(),
		Data:      data,
	})
}

func (n *Notifier) emitTurn(scope TurnScope, method string, data any) {
	srcTurn := scope.SourceTurnID
	if srcTurn == "" {
		srcTurn = scope.TurnID
	}
	unlock := n.lockStream(scope.StreamID)
	defer unlock()
	n.sink(method, TurnNotificationParams{
		EventID:      NewUUID(),
		StreamID:     scope.StreamID,
		Sequence:     n.seqs.Next(scope.StreamID),
		SessionID:    scope.SessionID,
		TurnID:       scope.TurnID,
		SourceTurnID: srcTurn,
		EmittedAt:    nowISO(),
		Data:         data,
	})
}

// 1. turn.started (turn)
func (n *Notifier) TurnStarted(scope TurnScope) {
	n.emitTurn(scope, NotifyTurnStarted, map[string]any{})
}

// 2. input.recorded (turn; replay-only per conformance, helper provided for completeness)
func (n *Notifier) InputRecorded(scope TurnScope, data InputRecordedData) {
	n.emitTurn(scope, NotifyInputRecorded, data)
}

// 3. content.delta (turn)
func (n *Notifier) ContentDelta(scope TurnScope, data ContentDeltaData) {
	n.emitTurn(scope, NotifyContentDelta, data)
}

// 4. content.completed (turn)
func (n *Notifier) ContentCompleted(scope TurnScope, data ContentCompletedData) {
	n.emitTurn(scope, NotifyContentCompleted, data)
}

// 5. session.updated (session)
func (n *Notifier) SessionUpdated(scope SessionScope, data SessionUpdatedData) {
	n.emitSession(scope, NotifySessionUpdated, data)
}

// 6. turn.completed (turn)
func (n *Notifier) TurnCompleted(scope TurnScope, stopReason string) {
	n.emitTurn(scope, NotifyTurnCompleted, TurnCompletedData{StopReason: stopReason})
}

// 7. turn.failed (turn)
func (n *Notifier) TurnFailed(scope TurnScope, errData RuntimeErrorData) {
	if errData.Details == nil {
		errData.Details = map[string]any{}
	}
	errData.Message = RedactSensitiveText(errData.Message)
	n.emitTurn(scope, NotifyTurnFailed, TurnFailedData{Error: errData})
}

// 8. runtime.error (session)
func (n *Notifier) SessionRuntimeError(scope SessionScope, errData RuntimeErrorData) {
	if errData.Details == nil {
		errData.Details = map[string]any{}
	}
	errData.Message = RedactSensitiveText(errData.Message)
	n.emitSession(scope, NotifyRuntimeError, errData)
}

// 9. runtime.error (process)
func (n *Notifier) ProcessRuntimeError(errData RuntimeErrorData) {
	if errData.Details == nil {
		errData.Details = map[string]any{}
	}
	errData.Message = RedactSensitiveText(errData.Message)
	n.emitProcess(NotifyRuntimeError, errData)
}

// 10. activity.updated (turn) — enforces 1 MiB cap on details and presentation.data.
func (n *Notifier) ActivityUpdated(scope TurnScope, data ActivityUpdatedData) {
	if data.Details != nil {
		data.Details = BoundJSONField(data.Details, MaxActivityJSONBytes)
	}
	if data.Presentation.Data != nil {
		data.Presentation.Data = BoundPresentationData(data.Presentation.Type, data.Presentation.Data, MaxActivityJSONBytes)
	}
	n.emitTurn(scope, NotifyActivityUpdated, data)
}

// 11. step.updated (turn)
func (n *Notifier) StepUpdated(scope TurnScope, data StepUpdatedData) {
	n.emitTurn(scope, NotifyStepUpdated, data)
}

// 12. request.updated (turn)
func (n *Notifier) RequestUpdated(scope TurnScope, data RequestUpdatedData) {
	n.emitTurn(scope, NotifyRequestUpdated, data)
}

// 13. interaction.requested (turn)
func (n *Notifier) InteractionRequested(scope TurnScope, data InteractionRequestedData) {
	if data.Inputs == nil {
		data.Inputs = []InteractionInput{}
	}
	n.emitTurn(scope, NotifyInteractionRequested, data)
}

// 14. interaction.resolved (turn)
func (n *Notifier) InteractionResolved(scope TurnScope, data InteractionResolvedData) {
	n.emitTurn(scope, NotifyInteractionResolved, data)
}

// 15. plan.updated (turn)
func (n *Notifier) PlanUpdated(scope TurnScope, data PlanUpdatedData) {
	if data.Steps == nil {
		data.Steps = []PlanStep{}
	}
	n.emitTurn(scope, NotifyPlanUpdated, data)
}

// 16. diff.updated (turn)
func (n *Notifier) DiffUpdated(scope TurnScope, data DiffUpdatedData) {
	n.emitTurn(scope, NotifyDiffUpdated, data)
}

// 17. usage.updated (turn)
func (n *Notifier) TurnUsageUpdated(scope TurnScope, data UsageUpdatedData) {
	n.emitTurn(scope, NotifyUsageUpdated, data)
}

// 18. usage.updated (session)
func (n *Notifier) SessionUsageUpdated(scope SessionScope, data UsageUpdatedData) {
	n.emitSession(scope, NotifyUsageUpdated, data)
}

// 19a. catalog.changed (process)
func (n *Notifier) CatalogChanged(reason, revision string) {
	n.emitProcess(NotifyCatalogChanged, InvalidationData{Reason: reason, Revision: revision})
}

// 19b. history.changed (session)
func (n *Notifier) HistoryChanged(scope SessionScope, reason, revision string) {
	n.emitSession(scope, NotifyHistoryChanged, InvalidationData{Reason: reason, Revision: revision})
}
