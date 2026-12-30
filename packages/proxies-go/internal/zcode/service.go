package zcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// DefaultIdleTimeout is how long a ZCode app-server may sit idle before parking.
	DefaultIdleTimeout  = 10 * time.Minute
	startupProbeTimeout = 20 * time.Second
)

// Scheduling lane sets matching packages/proxies/zcode-proxy/src/cli/spawn.ts.
var (
	OvertakeMethods = map[string]bool{
		proxysdk.MethodInteractionRespond: true,
		proxysdk.MethodTurnInterrupt:      true,
		proxysdk.MethodShutdown:           true,
	}
	BarrierMethods = map[string]bool{
		proxysdk.MethodInitialize: true,
	}
)

// LaneKey serializes requests per Gian session while running sessions concurrently.
func LaneKey(req proxysdk.WireRequest) string {
	var params map[string]any
	if err := json.Unmarshal(req.Params, &params); err != nil || params == nil {
		return ""
	}
	key := "sessionId"
	if req.Method == proxysdk.MethodSessionFork {
		key = "sourceSessionId"
	}
	if id, ok := params[key].(string); ok && id != "" {
		return "session:" + id
	}
	return ""
}

// SharedServiceOptions configures ZcodeSharedService.
type SharedServiceOptions struct {
	RuntimeBin         string
	NodeBin            string
	ExtraArgs          []string
	DataDir            string
	CatalogWorkspace   string
	InteractionEnabled bool
	Env                map[string]string
	Getenv             func(string) string
	IdleTimeout        time.Duration // < 0 disables, 0 uses DefaultIdleTimeout
	DisableIdleParking bool
	InterruptDeadline  time.Duration
	OnStderr           func(runtimeKey, line string)
	OnDiagnostic       func(runtimeKey string, info map[string]any)
	Emit               proxysdk.NotificationSink
}

type runtimeEntry struct {
	key        string
	adapter    *ZcodeAdapter
	transport  *ZCodeTransport
	sessionIDs map[string]bool
	stopping   bool
	exited     bool
	exitMu     *sync.RWMutex
	wsGuard    *workspaceOwnershipGuard
}

type sessionRoute struct {
	runtime         *runtimeEntry
	nativeSessionID string
	streamID        string
	provisional     bool // true after publishSessionRoute until final commit (post-isRuntimeAlive)
}

type notificationHold struct {
	depth    int
	flushing bool
	buffer   []OuterNotification
}

var (
	sessionMethods = map[string]bool{
		proxysdk.MethodSessionGet:         true,
		proxysdk.MethodTurnStart:          true,
		proxysdk.MethodTurnInterrupt:      true,
		proxysdk.MethodInteractionRespond: true,
		proxysdk.MethodSessionClose:       true,
		proxysdk.MethodSessionReplay:      true,
		proxysdk.MethodSessionRename:      true,
		proxysdk.MethodTurnSteer:          true,
		proxysdk.MethodSessionFork:        true,
	}
	unattachedMethods = map[string]bool{
		proxysdk.MethodSessionNativeDelete: true,
		proxysdk.MethodSidechatCreate:      true,
		proxysdk.MethodSidechatResume:      true,
		proxysdk.MethodSidechatClose:       true,
	}
)

type sessionCommitEntry struct {
	mu   sync.Mutex
	refs int
}

const maxTrackedClosedStreams = 4096

// ZcodeSharedService implements proxysdk.Handler over a per-workspace pool of
// ZCode app-server processes (plus one catalog app-server) with idle parking
// and per-session Response-before-Notification ordering.
type ZcodeSharedService struct {
	opts       SharedServiceOptions
	modelFacts *ModelFactStore

	commitMu    sync.Mutex
	commitLocks map[string]*sessionCommitEntry

	mu                          sync.Mutex
	initParams                  map[string]any
	catalogRuntime              *runtimeEntry
	catalogPending              chan struct{}
	workspaceRuntimes           map[string]*runtimeEntry
	workspacePending            map[string]chan struct{}
	wsGuards                    map[string]*workspaceOwnershipGuard
	sessionRoutes               map[string]*sessionRoute
	reservedSessions            map[string]uint64
	reservedNativeOwners        map[string]string
	reservedNativeTokens        map[string]uint64
	nextReservationToken        uint64
	nativeOwners                map[string]string
	crashedSessionStream        map[string]string
	crashedSessionStreamOrder   []string
	closedStreams               map[string]bool
	closedStreamOrder           []string
	closed                      bool
	beforeAdapterHandle         func(method, sessionID string) // optional test hooks for deterministic race tests
	beforePublishRoute          func(method, sessionID string)
	afterAliveBeforeRegistry    func(method, sessionID string)
	afterPublishBeforeRespond   func(method, sessionID string)
	afterAliveBeforeEmitResp    func(method, sessionID string)
	beforeCleanupFailedPublish  func(sessionID string)
	beforeReleaseReservationDef func(method, sessionID string)
	afterCreateBeforeInstall    func(key string)

	holdMu   sync.Mutex
	holdCond *sync.Cond
	holds    map[string]*notificationHold
	emitSink proxysdk.NotificationSink

	// pinMu is a strict leaf lock (never acquires any other lock) tracking how
	// many buffered or actively-draining notifications exist per streamID so
	// quiescent crashed-history FIFO eviction NEVER drops a stream with pending
	// undelivered notifications.
	pinMu            sync.Mutex
	pinnedStreamRefs map[string]int

	idleStop chan struct{}
	idleOnce sync.Once
}

// NewSharedService constructs a ZcodeSharedService.
func NewSharedService(opts SharedServiceOptions) *ZcodeSharedService {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.CatalogWorkspace == "" {
		if opts.DataDir != "" {
			opts.CatalogWorkspace = opts.DataDir
		} else {
			opts.CatalogWorkspace = os.TempDir()
		}
	}
	if !opts.DisableIdleParking && opts.IdleTimeout == 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}
	s := &ZcodeSharedService{
		opts:                 opts,
		modelFacts:           NewModelFactStore(),
		commitLocks:          make(map[string]*sessionCommitEntry),
		workspaceRuntimes:    make(map[string]*runtimeEntry),
		workspacePending:     make(map[string]chan struct{}),
		wsGuards:             make(map[string]*workspaceOwnershipGuard),
		sessionRoutes:        make(map[string]*sessionRoute),
		reservedSessions:     make(map[string]uint64),
		reservedNativeOwners: make(map[string]string),
		reservedNativeTokens: make(map[string]uint64),
		nativeOwners:         make(map[string]string),
		crashedSessionStream: make(map[string]string),
		closedStreams:        make(map[string]bool),
		holds:                make(map[string]*notificationHold),
		emitSink:             opts.Emit,
		pinnedStreamRefs:     make(map[string]int),
		idleStop:             make(chan struct{}),
	}
	s.holdCond = sync.NewCond(&s.holdMu)
	if !opts.DisableIdleParking && opts.IdleTimeout > 0 {
		interval := opts.IdleTimeout / 4
		if interval < 250*time.Millisecond {
			interval = 250 * time.Millisecond
		}
		if interval > 60*time.Second {
			interval = 60 * time.Second
		}
		go s.idleLoop(interval)
	}
	return s
}

func (s *ZcodeSharedService) idleLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.idleStop:
			return
		case <-ticker.C:
			s.stopIdleRuntimes()
		}
	}
}

func (s *ZcodeSharedService) stopIdleRuntimes() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	runtimes := make([]*runtimeEntry, 0, len(s.workspaceRuntimes)+1)
	if s.catalogRuntime != nil {
		runtimes = append(runtimes, s.catalogRuntime)
	}
	for _, rt := range s.workspaceRuntimes {
		runtimes = append(runtimes, rt)
	}
	s.mu.Unlock()

	now := time.Now()
	for _, rt := range runtimes {
		s.mu.Lock()
		stopping := rt.stopping
		s.mu.Unlock()
		if stopping || !rt.adapter.IsIdle(now, s.opts.IdleTimeout) {
			continue
		}
		if s.opts.OnDiagnostic != nil {
			s.opts.OnDiagnostic(rt.key, map[string]any{"kind": "idle-stop", "idleMs": s.opts.IdleTimeout.Milliseconds()})
		}
		_ = rt.adapter.Park()
	}
}

// SetEmitSink replaces the notification sink.
func (s *ZcodeSharedService) SetEmitSink(sink proxysdk.NotificationSink) {
	s.holdMu.Lock()
	s.emitSink = sink
	s.holdMu.Unlock()
}

func holdKeyOf(params map[string]any) string {
	if sid, ok := params["sessionId"].(string); ok && sid != "" {
		return "session:" + sid
	}
	return "*"
}

func requestHoldKeys(params map[string]any) []string {
	seen := make(map[string]bool)
	var keys []string
	for _, field := range []string{"sessionId", "sourceSessionId"} {
		if v, ok := params[field].(string); ok && v != "" {
			k := "session:" + v
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	if len(keys) == 0 {
		keys = append(keys, "*")
	}
	return keys
}

func (s *ZcodeSharedService) lockSessionCommit(sessionID string) func() {
	if sessionID == "" {
		return func() {}
	}
	s.commitMu.Lock()
	entry := s.commitLocks[sessionID]
	if entry == nil {
		entry = &sessionCommitEntry{}
		s.commitLocks[sessionID] = entry
	}
	entry.refs++
	s.commitMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		s.commitMu.Lock()
		entry.refs--
		if entry.refs == 0 && s.commitLocks[sessionID] == entry {
			delete(s.commitLocks, sessionID)
		}
		s.commitMu.Unlock()
	}
}

func (s *ZcodeSharedService) workspaceGuardFor(key string) *workspaceOwnershipGuard {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.wsGuards[key]
	if g == nil {
		g = &workspaceOwnershipGuard{}
		s.wsGuards[key] = g
	}
	return g
}

func (s *ZcodeSharedService) reserveSessionLocked(sessionID string) (uint64, bool) {
	if s.reservedSessions[sessionID] != 0 {
		return 0, false
	}
	s.nextReservationToken++
	tok := s.nextReservationToken
	s.reservedSessions[sessionID] = tok
	return tok, true
}

func (s *ZcodeSharedService) reserveNativeLocked(nativeID, sessionID string, token uint64) error {
	if nativeID == "" {
		return nil
	}
	if owner := s.nativeOwners[nativeID]; owner != "" && owner != sessionID {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionBusy),
			Message:    fmt.Sprintf("Native session %s is already owned by another Gian session.", nativeID),
		}
	}
	if rOwner := s.reservedNativeOwners[nativeID]; rOwner != "" && rOwner != sessionID {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionBusy),
			Message:    fmt.Sprintf("Native session %s is already being attached by another Gian session.", nativeID),
		}
	}
	s.reservedNativeOwners[nativeID] = sessionID
	s.reservedNativeTokens[nativeID] = token
	return nil
}

func (s *ZcodeSharedService) releaseNativeReservationsForTokenLocked(token uint64) {
	if token == 0 {
		return
	}
	for nid, tok := range s.reservedNativeTokens {
		if tok == token {
			delete(s.reservedNativeTokens, nid)
			delete(s.reservedNativeOwners, nid)
		}
	}
}

func (s *ZcodeSharedService) releaseReservation(method, sessionID string, token uint64) {
	if token == 0 {
		return
	}
	s.mu.Lock()
	hook := s.beforeReleaseReservationDef
	s.mu.Unlock()
	if hook != nil {
		hook(method, sessionID)
	}
	s.mu.Lock()
	if s.reservedSessions[sessionID] == token {
		delete(s.reservedSessions, sessionID)
	}
	s.releaseNativeReservationsForTokenLocked(token)
	s.mu.Unlock()
}

func (s *ZcodeSharedService) pinStream(streamID string, delta int) bool {
	if streamID == "" || delta == 0 {
		return false
	}
	s.pinMu.Lock()
	next := s.pinnedStreamRefs[streamID] + delta
	droppedToZero := false
	if next <= 0 {
		if _, had := s.pinnedStreamRefs[streamID]; had {
			droppedToZero = true
		}
		delete(s.pinnedStreamRefs, streamID)
	} else {
		s.pinnedStreamRefs[streamID] = next
	}
	s.pinMu.Unlock()
	return droppedToZero
}

func (s *ZcodeSharedService) pinNotification(n OuterNotification) {
	if streamID, _ := n.Params["streamId"].(string); streamID != "" {
		s.pinStream(streamID, 1)
	}
}

func (s *ZcodeSharedService) unpinNotification(n OuterNotification) bool {
	if streamID, _ := n.Params["streamId"].(string); streamID != "" {
		return s.pinStream(streamID, -1)
	}
	return false
}

func (s *ZcodeSharedService) isStreamPinned(streamID string) bool {
	if streamID == "" {
		return false
	}
	s.pinMu.Lock()
	pinned := s.pinnedStreamRefs[streamID] > 0
	s.pinMu.Unlock()
	return pinned
}

func (s *ZcodeSharedService) removeCrashedOrderLocked(sessionID string) {
	for i, sid := range s.crashedSessionStreamOrder {
		if sid == sessionID {
			s.crashedSessionStreamOrder = append(s.crashedSessionStreamOrder[:i], s.crashedSessionStreamOrder[i+1:]...)
			return
		}
	}
}

// evictExcessQuiescentCrashedLocked bounds quiescent (unpinned) entries in
// crashedSessionStream to maxTrackedClosedStreams while NEVER evicting a
// crashed stream that still has buffered or actively-draining notifications.
func (s *ZcodeSharedService) evictExcessQuiescentCrashedLocked() {
	quiescent := 0
	for _, streamID := range s.crashedSessionStream {
		if !s.isStreamPinned(streamID) {
			quiescent++
		}
	}
	if quiescent <= maxTrackedClosedStreams {
		return
	}
	toEvict := quiescent - maxTrackedClosedStreams
	kept := s.crashedSessionStreamOrder[:0]
	for _, sid := range s.crashedSessionStreamOrder {
		streamID, ok := s.crashedSessionStream[sid]
		if !ok {
			continue
		}
		if toEvict > 0 && !s.isStreamPinned(streamID) {
			delete(s.crashedSessionStream, sid)
			if streamID != "" {
				s.markClosedStreamLocked(streamID)
			}
			toEvict--
			continue
		}
		kept = append(kept, sid)
	}
	s.crashedSessionStreamOrder = kept
}

func (s *ZcodeSharedService) evictExcessQuiescentCrashedStreams() {
	s.mu.Lock()
	s.evictExcessQuiescentCrashedLocked()
	s.mu.Unlock()
}

func (s *ZcodeSharedService) markCrashedSessionStreamLocked(sessionID, streamID string) {
	if sessionID == "" || streamID == "" {
		return
	}
	if prev := s.crashedSessionStream[sessionID]; prev != "" {
		if prev != streamID {
			s.markClosedStreamLocked(prev)
		}
		s.removeCrashedOrderLocked(sessionID)
	}
	s.crashedSessionStream[sessionID] = streamID
	s.crashedSessionStreamOrder = append(s.crashedSessionStreamOrder, sessionID)
	s.evictExcessQuiescentCrashedLocked()
}

// retireCrashedSessionLocked permanently revokes any prior crashed-stream
// notification eligibility for sessionID (except keepStreamID if provided) and
// returns the retired streamID so callers can purge buffered hold entries.
func (s *ZcodeSharedService) retireCrashedSessionLocked(sessionID, keepStreamID string) string {
	if sessionID == "" {
		return ""
	}
	prev := s.crashedSessionStream[sessionID]
	if prev == "" || prev == keepStreamID {
		return ""
	}
	delete(s.crashedSessionStream, sessionID)
	s.removeCrashedOrderLocked(sessionID)
	s.markClosedStreamLocked(prev)
	return prev
}

// commitSupersedeCrashedStream commits a provisional replacement route,
// permanently retires any prior crashed stream for sessionID, and waits for
// any in-flight notification drain of that retired stream to finish BEFORE
// the replacement success response is emitted to the Host.
func (s *ZcodeSharedService) commitSupersedeCrashedStream(sessionID, keepStreamID string) {
	s.mu.Lock()
	if cur := s.sessionRoutes[sessionID]; cur != nil && (keepStreamID == "" || cur.streamID == keepStreamID) {
		cur.provisional = false
	}
	retired := s.retireCrashedSessionLocked(sessionID, keepStreamID)
	s.mu.Unlock()
	if retired != "" {
		s.purgeAndWaitNotificationFlush("session:"+sessionID, sessionID, retired, "")
	}
}

func (s *ZcodeSharedService) markClosedStreamLocked(streamID string) {
	if streamID == "" {
		return
	}
	if s.closedStreams[streamID] {
		return
	}
	s.closedStreams[streamID] = true
	s.closedStreamOrder = append(s.closedStreamOrder, streamID)
	for len(s.closedStreamOrder) > maxTrackedClosedStreams {
		oldest := s.closedStreamOrder[0]
		s.closedStreamOrder = s.closedStreamOrder[1:]
		delete(s.closedStreams, oldest)
	}
}

func (s *ZcodeSharedService) isNotificationAllowed(n OuterNotification) bool {
	sid, _ := n.Params["sessionId"].(string)
	if sid == "" {
		return true
	}
	streamID, _ := n.Params["streamId"].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if streamID == "" {
		return true
	}
	if s.closedStreams[streamID] {
		return false
	}
	// Live route state is the authoritative source of truth for active streams,
	// so churn of other sessions can NEVER evict or disable a live session.
	// While a replacement route is still provisional (uncommitted), do NOT
	// preempt or truncate an in-flight drain of the outgoing crashed stream.
	if cur := s.sessionRoutes[sid]; cur != nil {
		if cur.streamID == "" || cur.streamID == streamID {
			return true
		}
		if cur.provisional && s.crashedSessionStream[sid] == streamID {
			return true
		}
		return false
	}
	// If no live route exists, allow notifications ONLY for the session's current
	// un-superseded crashed published stream (never for unpublished adoption or
	// an earlier stream superseded by a replacement attachment or closure).
	return s.crashedSessionStream[sid] == streamID
}

// flushBufferedNotificationsForStream drains any buffered notifications for
// (sessionID, streamID/altStreamID) to the wire BEFORE session.close marks the
// stream closed and emits its success response, ensuring an accepted turn's
// terminal notification buffered under session.close's hold is never dropped.
func (s *ZcodeSharedService) flushBufferedNotificationsForStream(k, sessionID, streamID, altStreamID string) {
	matchesStream := func(n OuterNotification) bool {
		bsid, _ := n.Params["sessionId"].(string)
		if bsid != sessionID {
			return false
		}
		bstream, _ := n.Params["streamId"].(string)
		if bstream == "" {
			return true
		}
		if streamID != "" && bstream == streamID {
			return true
		}
		if altStreamID != "" && bstream == altStreamID {
			return true
		}
		return streamID == "" && altStreamID == ""
	}
	s.holdMu.Lock()
	for {
		h := s.holds[k]
		if h == nil {
			s.holdMu.Unlock()
			return
		}
		if h.flushing {
			s.holdCond.Wait()
			continue
		}
		var toFlush []OuterNotification
		if len(h.buffer) > 0 {
			kept := h.buffer[:0]
			for _, bn := range h.buffer {
				if matchesStream(bn) {
					toFlush = append(toFlush, bn)
				} else {
					kept = append(kept, bn)
				}
			}
			if len(kept) == 0 {
				h.buffer = nil
			} else {
				h.buffer = kept
			}
		}
		if len(toFlush) == 0 {
			s.holdMu.Unlock()
			return
		}
		h.flushing = true
		sink := s.emitSink
		s.holdMu.Unlock()

		anyUnpinned := false
		if sink != nil {
			for _, n := range toFlush {
				if s.isNotificationAllowed(n) {
					if n.BeforeDirectSink != nil {
						n.BeforeDirectSink()
					}
					sink(n.Method, n.Params)
				}
				if s.unpinNotification(n) {
					anyUnpinned = true
				}
			}
		} else {
			for _, n := range toFlush {
				if s.unpinNotification(n) {
					anyUnpinned = true
				}
			}
		}
		if anyUnpinned {
			s.evictExcessQuiescentCrashedStreams()
		}

		s.holdMu.Lock()
		h.flushing = false
		s.holdCond.Broadcast()
		s.holdMu.Unlock()
		return
	}
}

func (s *ZcodeSharedService) purgeAndWaitNotificationFlush(k, sessionID, streamID, altStreamID string) {
	matchesClosed := func(n OuterNotification) bool {
		bsid, _ := n.Params["sessionId"].(string)
		if bsid != sessionID {
			return false
		}
		bstream, _ := n.Params["streamId"].(string)
		if bstream == "" {
			return true
		}
		if streamID != "" && bstream == streamID {
			return true
		}
		if altStreamID != "" && bstream == altStreamID {
			return true
		}
		return streamID == "" && altStreamID == ""
	}
	anyUnpinned := false
	s.holdMu.Lock()
	for {
		h := s.holds[k]
		if h == nil {
			break
		}
		if len(h.buffer) > 0 {
			kept := h.buffer[:0]
			for _, bn := range h.buffer {
				if matchesClosed(bn) {
					if s.unpinNotification(bn) {
						anyUnpinned = true
					}
					continue
				}
				kept = append(kept, bn)
			}
			if len(kept) == 0 {
				h.buffer = nil
			} else {
				h.buffer = kept
			}
		}
		if !h.flushing {
			if h.depth == 0 && len(h.buffer) == 0 {
				delete(s.holds, k)
			}
			break
		}
		s.holdCond.Wait()
	}
	s.holdMu.Unlock()
	if anyUnpinned {
		s.evictExcessQuiescentCrashedStreams()
	}
}

// purgeDisallowedBufferedNotifications drops buffered notifications for
// sessionID belonging only to unpublished/disallowed streams, preserving any
// notifications belonging to the currently attached live stream or an intact
// un-superseded crashed stream.
func (s *ZcodeSharedService) purgeDisallowedBufferedNotifications(k, sessionID string) {
	s.mu.Lock()
	var keepLive, keepCrashed string
	if cur := s.sessionRoutes[sessionID]; cur != nil {
		keepLive = cur.streamID
	}
	keepCrashed = s.crashedSessionStream[sessionID]
	s.mu.Unlock()

	anyUnpinned := false
	s.holdMu.Lock()
	for {
		h := s.holds[k]
		if h == nil {
			break
		}
		if len(h.buffer) > 0 {
			kept := h.buffer[:0]
			for _, bn := range h.buffer {
				bsid, _ := bn.Params["sessionId"].(string)
				if bsid == sessionID {
					bstream, _ := bn.Params["streamId"].(string)
					if bstream != "" && bstream != keepLive && bstream != keepCrashed {
						if s.unpinNotification(bn) {
							anyUnpinned = true
						}
						continue
					}
				}
				kept = append(kept, bn)
			}
			if len(kept) == 0 {
				h.buffer = nil
			} else {
				h.buffer = kept
			}
		}
		if !h.flushing {
			if h.depth == 0 && len(h.buffer) == 0 {
				delete(s.holds, k)
			}
			break
		}
		s.holdCond.Wait()
	}
	s.holdMu.Unlock()
	if anyUnpinned {
		s.evictExcessQuiescentCrashedStreams()
	}
}

func (s *ZcodeSharedService) routeNotification(n OuterNotification) {
	if !s.isNotificationAllowed(n) {
		return
	}
	k := holdKeyOf(n.Params)
	s.pinNotification(n)
	s.holdMu.Lock()
	h := s.holds[k]
	if h != nil && (h.depth > 0 || h.flushing) {
		h.buffer = append(h.buffer, n)
		s.holdMu.Unlock()
		return
	}
	if h == nil {
		h = &notificationHold{}
		s.holds[k] = h
	}
	h.flushing = true
	sink := s.emitSink
	s.holdMu.Unlock()

	if sink != nil && s.isNotificationAllowed(n) {
		if n.BeforeDirectSink != nil {
			n.BeforeDirectSink()
		}
		sink(n.Method, n.Params)
	}
	if s.unpinNotification(n) {
		s.evictExcessQuiescentCrashedStreams()
	}

	s.holdMu.Lock()
	s.drainHoldLocked(k, h)
}

func (s *ZcodeSharedService) releaseHoldKeys(keys []string) {
	for _, k := range keys {
		s.releaseHoldKey(k)
	}
}

func (s *ZcodeSharedService) releaseHoldKey(k string) {
	s.holdMu.Lock()
	h := s.holds[k]
	if h == nil {
		s.holdMu.Unlock()
		return
	}
	h.depth--
	if h.depth < 0 {
		h.depth = 0
	}
	if h.depth > 0 || h.flushing {
		s.holdMu.Unlock()
		return
	}
	if len(h.buffer) == 0 {
		delete(s.holds, k)
		s.holdMu.Unlock()
		return
	}
	h.flushing = true
	s.drainHoldLocked(k, h)
}

// drainHoldLocked drains h.buffer strictly FIFO while h.flushing is true,
// dropping any notifications belonging to closed or superseded streams.
// Caller must hold s.holdMu; drainHoldLocked releases s.holdMu before returning.
func (s *ZcodeSharedService) drainHoldLocked(k string, h *notificationHold) {
	for {
		if h.depth > 0 || len(h.buffer) == 0 {
			h.flushing = false
			if h.depth == 0 && len(h.buffer) == 0 {
				delete(s.holds, k)
			}
			s.holdCond.Broadcast()
			s.holdMu.Unlock()
			return
		}
		batch := h.buffer
		h.buffer = nil
		sink := s.emitSink
		s.holdMu.Unlock()

		anyUnpinned := false
		if sink != nil {
			for _, n := range batch {
				if s.isNotificationAllowed(n) {
					if n.BeforeDirectSink != nil {
						n.BeforeDirectSink()
					}
					sink(n.Method, n.Params)
				}
				if s.unpinNotification(n) {
					anyUnpinned = true
				}
			}
		} else {
			for _, n := range batch {
				if s.unpinNotification(n) {
					anyUnpinned = true
				}
			}
		}
		if anyUnpinned {
			s.evictExcessQuiescentCrashedStreams()
		}

		s.holdMu.Lock()
	}
}

// Dispatch implements proxysdk.Handler with per-session Response-before-Notification ordering.
func (s *ZcodeSharedService) Dispatch(ctx context.Context, req proxysdk.WireRequest, respond proxysdk.RespondFunc) error {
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

	keys := requestHoldKeys(params)
	s.holdMu.Lock()
	for _, k := range keys {
		h := s.holds[k]
		if h == nil {
			h = &notificationHold{}
			s.holds[k] = h
		}
		h.depth++
	}
	s.holdMu.Unlock()

	var responded bool
	var respErr error
	emitResp := func(res any, err error) {
		if responded {
			return
		}
		responded = true
		respErr = err
		if req.Method == proxysdk.MethodSidechatClose && err == nil {
			s.releaseHoldKeys(keys)
			respond(res, err)
			return
		}
		respond(res, err)
	}

	res, err := s.dispatch(ctx, req.Method, params, req.Extensions, emitResp)
	if !responded {
		emitResp(res, err)
	}
	if !(req.Method == proxysdk.MethodSidechatClose && respErr == nil) {
		s.releaseHoldKeys(keys)
	}
	return nil
}

func (s *ZcodeSharedService) dispatch(ctx context.Context, method string, params map[string]any, extensions json.RawMessage, emitResp proxysdk.RespondFunc) (any, error) {
	switch method {
	case proxysdk.MethodInitialize:
		return s.initialize(ctx, params)
	case proxysdk.MethodCatalogList, proxysdk.MethodCatalogResolve, proxysdk.MethodSessionNativeList:
		return s.dispatchCatalog(ctx, method, params, extensions)
	case proxysdk.MethodSessionCreate:
		profile, err := proxysdk.ParseToolProfile(params)
		if err != nil {
			return nil, err
		}
		if profile == proxysdk.HostOnly && len(s.opts.ExtraArgs) > 0 {
			return nil, proxysdk.ErrConfigValueInvalid("host_only cannot use custom ZCode arguments.")
		}
		return s.createSession(ctx, params, extensions, emitResp)
	case proxysdk.MethodShutdown:
		return s.shutdown(ctx)
	default:
		if method == proxysdk.MethodInteractionRespond && !s.opts.InteractionEnabled {
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainCapabilityNotSupported), Message: "interaction capability is not declared."}
		}
		if unattachedMethods[method] {
			return s.dispatchCatalog(ctx, method, params, extensions)
		}
		if sessionMethods[method] {
			return s.dispatchSession(ctx, method, params, extensions, emitResp)
		}
		return s.dispatchCatalog(ctx, method, params, extensions)
	}
}

func (s *ZcodeSharedService) requireInitialized() error {
	s.mu.Lock()
	ok := s.initParams != nil
	s.mu.Unlock()
	if !ok {
		return &ServiceError{DomainCode: string(proxysdk.DomainNotInitialized), Message: "initialize must be the first request."}
	}
	return nil
}

func (s *ZcodeSharedService) initialize(ctx context.Context, params map[string]any) (any, error) {
	s.mu.Lock()
	if s.initParams != nil {
		s.mu.Unlock()
		return nil, &ServiceError{DomainCode: string(proxysdk.DomainAlreadyInitialized), Message: "initialize can only be sent once."}
	}
	s.mu.Unlock()

	rt, err := s.getOrCreateCatalogRuntime(ctx)
	if err != nil {
		return nil, err
	}
	res, err := rt.adapter.Handle(ctx, proxysdk.MethodInitialize, params, nil)
	if err != nil {
		return nil, err
	}
	if probeErr := rt.adapter.ProbeLiveness(ctx, startupProbeTimeout); probeErr != "" {
		s.mu.Lock()
		rt.stopping = true
		if s.catalogRuntime == rt {
			s.catalogRuntime = nil
		}
		s.mu.Unlock()
		_ = rt.transport.Stop()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			Message:    probeErr,
			Retryable:  true,
		}
	}

	cp := make(map[string]any, len(params))
	for k, v := range params {
		cp[k] = v
	}
	s.mu.Lock()
	s.initParams = cp
	s.mu.Unlock()
	return res, nil
}

func (s *ZcodeSharedService) dispatchCatalog(ctx context.Context, method string, params map[string]any, extensions json.RawMessage) (any, error) {
	if err := s.requireInitialized(); err != nil {
		return nil, err
	}
	rt, err := s.getOrCreateCatalogRuntime(ctx)
	if err != nil {
		return nil, err
	}
	return rt.adapter.Handle(ctx, method, params, extensions)
}

func (s *ZcodeSharedService) createSession(ctx context.Context, params map[string]any, extensions json.RawMessage, emitResp proxysdk.RespondFunc) (any, error) {
	if err := s.requireInitialized(); err != nil {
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

	var reqNativeID string
	if nsMap, ok := params["nativeSession"].(map[string]any); ok && nsMap != nil {
		reqNativeID = strField(nsMap, "id")
	}

	s.mu.Lock()
	existing := s.sessionRoutes[sessionID]
	var resToken uint64
	var existingStreamID, existingNativeID string
	if existing == nil {
		tok, ok := s.reserveSessionLocked(sessionID)
		if !ok {
			s.mu.Unlock()
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s is already being created or forked.", sessionID),
			}
		}
		resToken = tok
	} else {
		existingStreamID = existing.streamID
		existingNativeID = existing.nativeSessionID
	}
	beforeHandleHook := s.beforeAdapterHandle
	s.mu.Unlock()
	if resToken != 0 {
		defer s.releaseReservation(proxysdk.MethodSessionCreate, sessionID, resToken)
	}

	var rt *runtimeEntry
	callCtx := ctx
	if existing != nil {
		rt = existing.runtime
		callCtx = withExistingRouteExpectation(ctx, existingStreamID, existingNativeID)
	} else {
		rt, err = s.getOrCreateWorkspaceRuntime(ctx, cwd)
		if err != nil {
			return nil, err
		}
		if reqNativeID != "" {
			// Preserve CONFLICT precedence when sessionID already has a persisted
			// binding to a different native session in this workspace; otherwise
			// atomically reserve process-wide native ownership before attach.
			if persisted := rt.adapter.registry.Get(sessionID); persisted == nil || persisted.NativeSessionID == reqNativeID {
				s.mu.Lock()
				nerr := s.reserveNativeLocked(reqNativeID, sessionID, resToken)
				s.mu.Unlock()
				if nerr != nil {
					return nil, nerr
				}
			}
		}
	}
	if beforeHandleHook != nil {
		beforeHandleHook(proxysdk.MethodSessionCreate, sessionID)
	}
	res, err := rt.adapter.Handle(callCtx, proxysdk.MethodSessionCreate, params, extensions)
	if err != nil {
		if resToken != 0 {
			s.purgeDisallowedBufferedNotifications("session:"+sessionID, sessionID)
		}
		return nil, err
	}

	nativeID := extractNativeIDFromResult(res)
	streamID := extractStreamIDFromResult(res)
	s.mu.Lock()
	beforePublishHook := s.beforePublishRoute
	afterPublishHook := s.afterPublishBeforeRespond
	afterAliveEmitHook := s.afterAliveBeforeEmitResp
	s.mu.Unlock()
	if beforePublishHook != nil {
		beforePublishHook(proxysdk.MethodSessionCreate, sessionID)
	}

	// Atomically validate/publish the route AND write the wire response under
	// the per-session commit lock AND rt.exitMu.RLock() so neither session.close
	// nor runtime exit/eviction can interleave between liveness validation,
	// route publication, and wire response emission.
	unlock := s.lockSessionCommit(sessionID)
	defer unlock()
	rt.exitMu.RLock()
	if pubErr := s.publishSessionRoute(proxysdk.MethodSessionCreate, sessionID, rt, nativeID, streamID, resToken, existing); pubErr != nil {
		if resToken != 0 {
			s.cleanupFailedReservedPublication(sessionID, rt, nativeID, streamID)
		}
		rt.exitMu.RUnlock()
		if emitResp != nil {
			emitResp(nil, pubErr)
		}
		return nil, pubErr
	}
	if afterPublishHook != nil {
		afterPublishHook(proxysdk.MethodSessionCreate, sessionID)
	}
	if !s.isRuntimeAlive(rt) {
		if resToken != 0 {
			s.rollbackUnemittedPublication(sessionID, rt, nativeID, streamID)
		}
		rt.exitMu.RUnlock()
		exitErr := &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    "ZCode runtime exited before session response was emitted.",
			Retryable:  true,
		}
		if emitResp != nil {
			emitResp(nil, exitErr)
		}
		return nil, exitErr
	}
	if afterAliveEmitHook != nil {
		afterAliveEmitHook(proxysdk.MethodSessionCreate, sessionID)
	}
	if resToken != 0 {
		s.commitSupersedeCrashedStream(sessionID, streamID)
	}
	if emitResp != nil {
		emitResp(res, nil)
	}
	rt.exitMu.RUnlock()
	return res, nil
}

func (s *ZcodeSharedService) isRuntimeAlive(rt *runtimeEntry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isRuntimeAliveLocked(rt)
}

func (s *ZcodeSharedService) isRuntimeAliveLocked(rt *runtimeEntry) bool {
	if rt == nil || rt.stopping || rt.exited {
		return false
	}
	if rt.key == "catalog" {
		if s.catalogRuntime != rt {
			return false
		}
	} else if s.workspaceRuntimes[rt.key] != rt {
		return false
	}
	if rt.transport != nil && rt.transport.IsProcessDead() && !rt.adapter.IsParked() {
		return false
	}
	return true
}

// rollbackUnemittedPublication undoes a just-published route whose runtime
// exited before its wire response was emitted, ensuring no zombie route,
// leaked notification, or stale registry entry remains.
func (s *ZcodeSharedService) rollbackUnemittedPublication(sessionID string, rt *runtimeEntry, nativeID, streamID string) {
	s.mu.Lock()
	if cur := s.sessionRoutes[sessionID]; cur != nil && cur.runtime == rt && (streamID == "" || cur.streamID == streamID) {
		delete(s.sessionRoutes, sessionID)
		delete(rt.sessionIDs, sessionID)
		if nativeID != "" && s.nativeOwners[nativeID] == sessionID {
			delete(s.nativeOwners, nativeID)
		}
	}
	if streamID != "" {
		s.markClosedStreamLocked(streamID)
	}
	s.mu.Unlock()
	s.cleanupFailedReservedPublication(sessionID, rt, nativeID, streamID)
}

// cleanupFailedReservedPublication purges any buffered notifications for an
// unpublished attachment and removes its orphaned/quarantined registry entry
// without clobbering any newer replacement runtime's ownership file on disk.
func (s *ZcodeSharedService) cleanupFailedReservedPublication(sessionID string, rt *runtimeEntry, nativeID, streamID string) {
	s.mu.Lock()
	if streamID != "" {
		s.markClosedStreamLocked(streamID)
	}
	hook := s.beforeCleanupFailedPublish
	s.mu.Unlock()

	if hook != nil {
		hook(sessionID)
	}

	if streamID != "" {
		s.purgeAndWaitNotificationFlush("session:"+sessionID, sessionID, streamID, "")
	} else {
		s.purgeDisallowedBufferedNotifications("session:"+sessionID, sessionID)
	}
	// SessionRegistry.persistLocked is fenced by rt.wsGuard at generation
	// rt.persistGen: if a newer replacement runtime has already claimed this
	// workspace, CleanupOrphanedAttachment updates rt in memory only without
	// overwriting the replacement's ownership file on disk.
	rt.adapter.CleanupOrphanedAttachment(sessionID, streamID)
	if rt.wsGuard != nil {
		rt.wsGuard.recordOrDetachQuarantined(rt.adapter.registry, sessionID, nativeID)
	}
}

// publishSessionRoute safely commits or updates a session route under s.mu.
// Brand-new creates/forks (resToken!=0) only publish while their token-scoped
// reservation is still held, the runtime is still active (not stopping/exited/evicted),
// and the adapter still owns the matching non-quarantined stream. Idempotent
// session.create retries (resToken==0) NEVER resurrect a closed route or
// overwrite a newer replacement route in another workspace, and return an
// explicit domain error when publication is declined so callers never return a
// stale attachment.
func (s *ZcodeSharedService) publishSessionRoute(
	method string,
	sessionID string,
	rt *runtimeEntry,
	nativeID string,
	streamID string,
	resToken uint64,
	existing *sessionRoute,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		if resToken != 0 && s.reservedSessions[sessionID] == resToken {
			delete(s.reservedSessions, sessionID)
		}
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			Message:    "ZCode runtime is shutting down.",
		}
	}
	if resToken != 0 {
		if s.reservedSessions[sessionID] != resToken || s.sessionRoutes[sessionID] != nil {
			return &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s was replaced concurrently.", sessionID),
			}
		}
		if rt.stopping {
			delete(s.reservedSessions, sessionID)
			return &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeUnavailable),
				Message:    "ZCode runtime is shutting down.",
			}
		}
		if !s.isRuntimeAliveLocked(rt) {
			delete(s.reservedSessions, sessionID)
			return &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeError),
				Message:    "ZCode runtime exited before session publication.",
				Retryable:  true,
			}
		}
		if hook := s.afterAliveBeforeRegistry; hook != nil {
			s.mu.Unlock()
			hook(method, sessionID)
			s.mu.Lock()
			if s.closed || s.reservedSessions[sessionID] != resToken || s.sessionRoutes[sessionID] != nil {
				return &ServiceError{
					DomainCode: string(proxysdk.DomainConflict),
					Message:    fmt.Sprintf("Session %s was replaced concurrently.", sessionID),
				}
			}
		}
		rec := rt.adapter.registry.Get(sessionID)
		if rec == nil || (streamID != "" && rec.StreamID != streamID) {
			delete(s.reservedSessions, sessionID)
			return &ServiceError{
				DomainCode: string(proxysdk.DomainSessionStale),
				Message:    fmt.Sprintf("Session %s attachment changed before route publication.", sessionID),
			}
		}
		if rec.State == StateQuarantined {
			delete(s.reservedSessions, sessionID)
			return &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeError),
				Message:    fmt.Sprintf("Session %s was quarantined before route publication.", sessionID),
				Retryable:  true,
			}
		}
		if !s.isRuntimeAliveLocked(rt) {
			delete(s.reservedSessions, sessionID)
			return &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeError),
				Message:    "ZCode runtime exited before session publication.",
				Retryable:  true,
			}
		}
		if nativeID != "" {
			if owner := s.nativeOwners[nativeID]; owner != "" && owner != sessionID {
				delete(s.reservedSessions, sessionID)
				s.releaseNativeReservationsForTokenLocked(resToken)
				return &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("Native session %s is already owned by another Gian session.", nativeID),
				}
			}
			if rOwner := s.reservedNativeOwners[nativeID]; rOwner != "" && rOwner != sessionID {
				delete(s.reservedSessions, sessionID)
				s.releaseNativeReservationsForTokenLocked(resToken)
				return &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("Native session %s is already being attached by another Gian session.", nativeID),
				}
			}
		}
		delete(s.reservedSessions, sessionID)
		s.releaseNativeReservationsForTokenLocked(resToken)
		rt.sessionIDs[sessionID] = true
		s.sessionRoutes[sessionID] = &sessionRoute{
			runtime:         rt,
			nativeSessionID: nativeID,
			streamID:        streamID,
			provisional:     true,
		}
		if nativeID != "" {
			s.nativeOwners[nativeID] = sessionID
		}
		return nil
	}
	cur := s.sessionRoutes[sessionID]
	if cur == nil {
		if s.reservedSessions[sessionID] != 0 {
			return &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s is being replaced concurrently.", sessionID),
			}
		}
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionStale),
			Message:    fmt.Sprintf("Session %s was closed while request was in flight.", sessionID),
		}
	}
	if cur != existing || cur.runtime != rt {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Session %s was replaced concurrently.", sessionID),
		}
	}
	if rt.stopping {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeUnavailable),
			Message:    "ZCode runtime is shutting down.",
		}
	}
	if !s.isRuntimeAliveLocked(rt) {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    "ZCode runtime exited while request was in flight.",
			Retryable:  true,
		}
	}
	if streamID != "" && cur.streamID != "" && cur.streamID != streamID {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    fmt.Sprintf("Session %s attachment changed concurrently.", sessionID),
		}
	}
	rec := rt.adapter.registry.Get(sessionID)
	if rec == nil || (streamID != "" && rec.StreamID != streamID) {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainSessionStale),
			Message:    fmt.Sprintf("Session %s was closed or changed while request was in flight.", sessionID),
		}
	}
	if rec.State == StateQuarantined {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("Session %s was quarantined while request was in flight.", sessionID),
			Retryable:  true,
		}
	}
	if !s.isRuntimeAliveLocked(rt) {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    "ZCode runtime exited while request was in flight.",
			Retryable:  true,
		}
	}
	if cur.nativeSessionID == "" && nativeID != "" {
		cur.nativeSessionID = nativeID
		s.nativeOwners[nativeID] = sessionID
	}
	if cur.streamID == "" && streamID != "" {
		cur.streamID = streamID
	}
	return nil
}

func (s *ZcodeSharedService) dispatchSession(ctx context.Context, method string, params map[string]any, extensions json.RawMessage, emitResp proxysdk.RespondFunc) (any, error) {
	if err := s.requireInitialized(); err != nil {
		return nil, err
	}
	keyField := "sessionId"
	if method == proxysdk.MethodSessionFork {
		keyField = "sourceSessionId"
	}
	routingID, err := requireStringField(params, keyField)
	if err != nil {
		return nil, err
	}

	// Serialize session.get and session.close under the per-session commit lock
	// so their route observation/mutation, notification purge, and wire response
	// are strictly ordered against session.create and session.fork.
	if method == proxysdk.MethodSessionGet {
		unlock := s.lockSessionCommit(routingID)
		defer unlock()
		s.mu.Lock()
		route := s.sessionRoutes[routingID]
		s.mu.Unlock()
		if route == nil {
			notFound := &ServiceError{
				DomainCode: string(proxysdk.DomainSessionNotFound),
				Message:    fmt.Sprintf("Session %s is not attached.", routingID),
			}
			if emitResp != nil {
				emitResp(nil, notFound)
			}
			return nil, notFound
		}
		res, herr := route.runtime.adapter.Handle(ctx, method, params, extensions)
		if emitResp != nil {
			emitResp(res, herr)
		}
		return res, herr
	}

	if method == proxysdk.MethodSessionClose {
		reqStreamID, _ := params["streamId"].(string)
		unlock := s.lockSessionCommit(routingID)
		defer unlock()
		s.mu.Lock()
		route := s.sessionRoutes[routingID]
		s.mu.Unlock()
		if route == nil {
			notFound := &ServiceError{
				DomainCode: string(proxysdk.DomainSessionNotFound),
				Message:    fmt.Sprintf("Session %s is not attached.", routingID),
			}
			if emitResp != nil {
				emitResp(nil, notFound)
			}
			return nil, notFound
		}
		res, herr := route.runtime.adapter.Handle(ctx, method, params, extensions)
		if herr != nil {
			if emitResp != nil {
				emitResp(nil, herr)
			}
			return nil, herr
		}
		// Flush any buffered notifications for this stream (e.g., an accepted
		// turn's terminal notification buffered under session.close's hold)
		// BEFORE marking the stream closed and writing session.close success.
		s.mu.Lock()
		closedStreamID := route.streamID
		s.mu.Unlock()
		s.flushBufferedNotificationsForStream("session:"+routingID, routingID, closedStreamID, reqStreamID)

		var stopRT *runtimeEntry
		s.mu.Lock()
		retiredCrashed := s.retireCrashedSessionLocked(routingID, "")
		if closedStreamID != "" {
			s.markClosedStreamLocked(closedStreamID)
		}
		if reqStreamID != "" {
			s.markClosedStreamLocked(reqStreamID)
		}
		if s.sessionRoutes[routingID] == route {
			delete(s.sessionRoutes, routingID)
			delete(route.runtime.sessionIDs, routingID)
			if route.nativeSessionID != "" && s.nativeOwners[route.nativeSessionID] == routingID {
				delete(s.nativeOwners, route.nativeSessionID)
			}
		}
		if !route.runtime.stopping && len(route.runtime.sessionIDs) == 0 {
			route.runtime.stopping = true
			if s.workspaceRuntimes[route.runtime.key] == route.runtime {
				delete(s.workspaceRuntimes, route.runtime.key)
			}
			stopRT = route.runtime
		}
		s.mu.Unlock()

		// Purge any straggler notifications for the closed stream (and any retired
		// crashed stream) and wait for any active flush to finish BEFORE writing
		// session.close success.
		s.purgeAndWaitNotificationFlush("session:"+routingID, routingID, closedStreamID, reqStreamID)
		if retiredCrashed != "" {
			s.purgeAndWaitNotificationFlush("session:"+routingID, routingID, retiredCrashed, "")
		}
		if stopRT != nil {
			_, _ = stopRT.adapter.Handle(ctx, proxysdk.MethodShutdown, map[string]any{}, nil)
		}
		if emitResp != nil {
			emitResp(res, nil)
		}
		return res, nil
	}

	var forkChildID string
	var forkResToken uint64
	if method == proxysdk.MethodSessionFork {
		forkChildID, err = requireStringField(params, "sessionId")
		if err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	route := s.sessionRoutes[routingID]
	if route == nil {
		s.mu.Unlock()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", routingID),
		}
	}
	if method == proxysdk.MethodSessionFork {
		// Per packages/proxy-protocol/src/conformance.ts (acceptSessionFork) and
		// shipping TS zcode-proxy, session.fork always creates a fresh target
		// session and must reject any already-attached target with CONFLICT so
		// it can never reset Host lifecycle/sequence tracking for a live session.
		if s.sessionRoutes[forkChildID] != nil {
			s.mu.Unlock()
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s already exists.", forkChildID),
			}
		}
		tok, ok := s.reserveSessionLocked(forkChildID)
		if !ok {
			s.mu.Unlock()
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Session %s is already being created or forked.", forkChildID),
			}
		}
		forkResToken = tok
	}
	beforeHandleHook := s.beforeAdapterHandle
	s.mu.Unlock()
	if forkResToken != 0 {
		defer s.releaseReservation(proxysdk.MethodSessionFork, forkChildID, forkResToken)
	}

	if method == proxysdk.MethodSessionFork && beforeHandleHook != nil {
		beforeHandleHook(proxysdk.MethodSessionFork, forkChildID)
	}

	res, err := route.runtime.adapter.Handle(ctx, method, params, extensions)
	if err != nil {
		if forkResToken != 0 {
			s.purgeDisallowedBufferedNotifications("session:"+forkChildID, forkChildID)
		}
		return nil, err
	}

	if method == proxysdk.MethodSessionFork {
		childID := extractSessionIDFromResult(res)
		childNativeID := extractNativeIDFromResult(res)
		childStreamID := extractStreamIDFromResult(res)
		if childID != "" {
			s.mu.Lock()
			beforePublishHook := s.beforePublishRoute
			afterPublishHook := s.afterPublishBeforeRespond
			afterAliveEmitHook := s.afterAliveBeforeEmitResp
			s.mu.Unlock()
			if beforePublishHook != nil {
				beforePublishHook(proxysdk.MethodSessionFork, childID)
			}
			unlock := s.lockSessionCommit(childID)
			defer unlock()
			route.runtime.exitMu.RLock()
			if pubErr := s.publishSessionRoute(proxysdk.MethodSessionFork, childID, route.runtime, childNativeID, childStreamID, forkResToken, nil); pubErr != nil {
				if forkResToken != 0 {
					s.cleanupFailedReservedPublication(childID, route.runtime, childNativeID, childStreamID)
				}
				route.runtime.exitMu.RUnlock()
				if emitResp != nil {
					emitResp(nil, pubErr)
				}
				return nil, pubErr
			}
			if afterPublishHook != nil {
				afterPublishHook(proxysdk.MethodSessionFork, childID)
			}
			if !s.isRuntimeAlive(route.runtime) {
				if forkResToken != 0 {
					s.rollbackUnemittedPublication(childID, route.runtime, childNativeID, childStreamID)
				}
				route.runtime.exitMu.RUnlock()
				exitErr := &ServiceError{
					DomainCode: string(proxysdk.DomainRuntimeError),
					Message:    "ZCode runtime exited before fork response was emitted.",
					Retryable:  true,
				}
				if emitResp != nil {
					emitResp(nil, exitErr)
				}
				return nil, exitErr
			}
			if afterAliveEmitHook != nil {
				afterAliveEmitHook(proxysdk.MethodSessionFork, childID)
			}
			if forkResToken != 0 {
				s.commitSupersedeCrashedStream(childID, childStreamID)
			}
			if emitResp != nil {
				emitResp(res, nil)
			}
			route.runtime.exitMu.RUnlock()
		}
	}
	return res, nil
}

func (s *ZcodeSharedService) shutdown(ctx context.Context) (any, error) {
	s.idleOnce.Do(func() { close(s.idleStop) })

	for {
		s.mu.Lock()
		s.closed = true
		var runtimes []*runtimeEntry
		if s.catalogRuntime != nil {
			s.catalogRuntime.stopping = true
			runtimes = append(runtimes, s.catalogRuntime)
			s.catalogRuntime = nil
		}
		for k, rt := range s.workspaceRuntimes {
			rt.stopping = true
			runtimes = append(runtimes, rt)
			delete(s.workspaceRuntimes, k)
		}
		var pendingChs []chan struct{}
		if s.catalogPending != nil {
			pendingChs = append(pendingChs, s.catalogPending)
		}
		for _, ch := range s.workspacePending {
			if ch != nil {
				pendingChs = append(pendingChs, ch)
			}
		}
		for _, route := range s.sessionRoutes {
			if route != nil && route.streamID != "" {
				s.markClosedStreamLocked(route.streamID)
			}
		}
		s.sessionRoutes = make(map[string]*sessionRoute)
		s.nativeOwners = make(map[string]string)
		s.reservedNativeOwners = make(map[string]string)
		s.reservedNativeTokens = make(map[string]uint64)
		s.crashedSessionStream = make(map[string]string)
		s.crashedSessionStreamOrder = nil
		s.mu.Unlock()

		s.holdMu.Lock()
		for _, h := range s.holds {
			for _, bn := range h.buffer {
				s.unpinNotification(bn)
			}
			h.buffer = nil
		}
		s.holdMu.Unlock()

		for _, rt := range runtimes {
			_, _ = rt.adapter.Handle(ctx, proxysdk.MethodShutdown, map[string]any{}, nil)
		}

		if len(pendingChs) == 0 {
			break
		}
		for _, ch := range pendingChs {
			select {
			case <-ch:
			case <-ctx.Done():
				return proxysdk.OKResult{OK: true}, nil
			}
		}
	}
	return proxysdk.OKResult{OK: true}, nil
}

// Close stops all supervised ZCode app-server process groups cleanly.
func (s *ZcodeSharedService) Close() error {
	_, err := s.shutdown(context.Background())
	return err
}

func (s *ZcodeSharedService) initRuntimeWithShutdownCancel(ctx context.Context, rt *runtimeEntry, initParams map[string]any) error {
	initCtx, cancelInit := context.WithCancel(ctx)
	initDone := make(chan struct{})
	go func() {
		select {
		case <-s.idleStop:
			cancelInit()
		case <-initDone:
		}
	}()
	_, err := rt.adapter.Handle(initCtx, proxysdk.MethodInitialize, initParams, nil)
	close(initDone)
	cancelInit()
	return err
}

func (s *ZcodeSharedService) getOrCreateCatalogRuntime(ctx context.Context) (*runtimeEntry, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode service is shut down."}
		}
		if s.catalogRuntime != nil {
			rt := s.catalogRuntime
			s.mu.Unlock()
			return rt, nil
		}
		if ch := s.catalogPending; ch != nil {
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		s.catalogPending = ch
		initParams := s.initParams
		s.mu.Unlock()

		ws, err := filepath.Abs(s.opts.CatalogWorkspace)
		if err != nil {
			ws = s.opts.CatalogWorkspace
		}
		_ = os.MkdirAll(ws, 0o755)
		rt, cerr := s.createRuntime("catalog", ws)
		if cerr == nil && initParams != nil {
			if ierr := s.initRuntimeWithShutdownCancel(ctx, rt, initParams); ierr != nil {
				s.mu.Lock()
				rt.stopping = true
				s.mu.Unlock()
				_ = rt.transport.Stop()
				cerr = ierr
			}
		}
		if cerr == nil && s.afterCreateBeforeInstall != nil {
			s.afterCreateBeforeInstall("catalog")
		}

		s.mu.Lock()
		closedNow := s.closed
		if cerr == nil && !closedNow {
			s.catalogRuntime = rt
			s.catalogPending = nil
			close(ch)
			s.mu.Unlock()
			return rt, nil
		}
		if cerr == nil && closedNow {
			rt.stopping = true
		}
		s.mu.Unlock()

		if cerr == nil && closedNow {
			_, _ = rt.adapter.Handle(context.Background(), proxysdk.MethodShutdown, map[string]any{}, nil)
			_ = rt.transport.Stop()
			cerr = &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode service is shut down."}
		}

		s.mu.Lock()
		if s.catalogPending == ch {
			s.catalogPending = nil
			close(ch)
		}
		s.mu.Unlock()

		return nil, cerr
	}
}

func (s *ZcodeSharedService) getOrCreateWorkspaceRuntime(ctx context.Context, cwd string) (*runtimeEntry, error) {
	ws, err := filepath.Abs(cwd)
	if err != nil {
		ws = cwd
	}
	key := "workspace:" + ws
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode service is shut down."}
		}
		if rt := s.workspaceRuntimes[key]; rt != nil {
			s.mu.Unlock()
			return rt, nil
		}
		if ch := s.workspacePending[key]; ch != nil {
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		s.workspacePending[key] = ch
		initParams := s.initParams
		s.mu.Unlock()

		rt, cerr := s.createRuntime(key, ws)
		if cerr == nil {
			if ierr := s.initRuntimeWithShutdownCancel(ctx, rt, initParams); ierr != nil {
				s.mu.Lock()
				rt.stopping = true
				s.mu.Unlock()
				_ = rt.transport.Stop()
				cerr = ierr
			}
		}
		if cerr == nil && s.afterCreateBeforeInstall != nil {
			s.afterCreateBeforeInstall(key)
		}

		s.mu.Lock()
		closedNow := s.closed
		if cerr == nil && !closedNow {
			s.workspaceRuntimes[key] = rt
			delete(s.workspacePending, key)
			close(ch)
			s.mu.Unlock()
			return rt, nil
		}
		if cerr == nil && closedNow {
			rt.stopping = true
		}
		s.mu.Unlock()

		if cerr == nil && closedNow {
			_, _ = rt.adapter.Handle(context.Background(), proxysdk.MethodShutdown, map[string]any{}, nil)
			_ = rt.transport.Stop()
			cerr = &ServiceError{DomainCode: string(proxysdk.DomainRuntimeUnavailable), Message: "ZCode service is shut down."}
		}

		s.mu.Lock()
		if s.workspacePending[key] == ch {
			delete(s.workspacePending, key)
			close(ch)
		}
		s.mu.Unlock()

		return nil, cerr
	}
}

func (s *ZcodeSharedService) createRuntime(key, workspace string) (*runtimeEntry, error) {
	var dataDir string
	if s.opts.DataDir != "" {
		sub := "workspaces"
		if key == "catalog" {
			sub = "catalog"
		}
		dataDir = filepath.Join(s.opts.DataDir, sub, runtimeHashID(key))
		_ = os.MkdirAll(dataDir, 0o700)
	}

	var adapter *ZcodeAdapter
	var rt *runtimeEntry
	var exitMu sync.RWMutex

	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: s.opts.RuntimeBin,
		NodeBin:    s.opts.NodeBin,
		ExtraArgs:  s.opts.ExtraArgs,
		CWD:        workspace,
		LaunchMode: "desktop-stdio",
		Env:        s.opts.Env,
		Getenv:     s.opts.Getenv,
		ExitFence:  &exitMu,
		OnNotification: func(n InnerNotification) {
			if adapter != nil {
				adapter.HandleInnerNotification(n)
			}
		},
		OnStderr: func(line string) {
			if s.opts.OnStderr != nil {
				s.opts.OnStderr(key, line)
			}
		},
		OnDiagnostic: func(info map[string]any) {
			if s.opts.OnDiagnostic != nil {
				s.opts.OnDiagnostic(key, info)
			}
		},
		OnRuntimeFail: func(failure InnerRuntimeFailure) {
			if adapter != nil {
				adapter.HandleInnerRuntimeFailure(failure)
			}
		},
		OnExitGen: func(gen uint64, code *int, signal *string) {
			// ExitFence (rt.exitMu.Lock) is ALREADY held by ZCodeTransport.handleExit
			// across setting t.exited=true, HandleInnerRuntimeExitForGeneration, and
			// handleRuntimeExited.
			if adapter != nil {
				adapter.HandleInnerRuntimeExitForGeneration(gen, code, signal)
			}
			s.handleRuntimeExited(key, rt, adapter, gen)
		},
	})

	wsGuard := s.workspaceGuardFor(key)

	adapter = NewZcodeAdapter(tr, AdapterOptions{
		DataDir:            dataDir,
		CatalogWorkspace:   workspace,
		InteractionEnabled: s.opts.InteractionEnabled,
		RuntimeBin:         s.opts.RuntimeBin,
		IsNativeSessionOwned: func(nativeSessionID string) bool {
			s.mu.Lock()
			_, owned := s.nativeOwners[nativeSessionID]
			_, reserved := s.reservedNativeOwners[nativeSessionID]
			s.mu.Unlock()
			return owned || reserved
		},
		CheckNativeSessionOwner: func(nativeSessionID, sessionID string) error {
			if nativeSessionID == "" {
				return nil
			}
			s.mu.Lock()
			owner := s.nativeOwners[nativeSessionID]
			rOwner := s.reservedNativeOwners[nativeSessionID]
			s.mu.Unlock()
			if owner != "" && owner != sessionID {
				return &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("Native session %s is already owned by another Gian session.", nativeSessionID),
				}
			}
			if rOwner != "" && rOwner != sessionID {
				return &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("Native session %s is already being attached by another Gian session.", nativeSessionID),
				}
			}
			return nil
		},
		ModelFacts: s.modelFacts,
		OnDiagnostic: func(info map[string]any) {
			if s.opts.OnDiagnostic != nil {
				s.opts.OnDiagnostic(key, info)
			}
		},
		InterruptDeadline: s.opts.InterruptDeadline,
		Getenv:            s.opts.Getenv,
		OwnershipGuard:    wsGuard,
	})
	adapter.SetEmitSink(func(n OuterNotification) {
		s.routeNotification(n)
	})
	rt = &runtimeEntry{
		key:        key,
		adapter:    adapter,
		transport:  tr,
		sessionIDs: make(map[string]bool),
		exitMu:     &exitMu,
		wsGuard:    wsGuard,
	}

	if err := tr.Start(); err != nil {
		return nil, err
	}
	return rt, nil
}

func (s *ZcodeSharedService) handleRuntimeExited(key string, rt *runtimeEntry, adapter *ZcodeAdapter, gen uint64) {
	if rt == nil || adapter == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt.stopping || adapter.IsParked() {
		return
	}
	if gen != 0 && rt.transport != nil && !rt.transport.IsGenerationExited(gen) {
		return
	}
	rt.exited = true
	if s.catalogRuntime == rt {
		s.catalogRuntime = nil
	}
	if s.workspaceRuntimes[key] == rt {
		delete(s.workspaceRuntimes, key)
	}
	for sid := range rt.sessionIDs {
		if route := s.sessionRoutes[sid]; route != nil && route.runtime == rt {
			if route.streamID != "" {
				s.markCrashedSessionStreamLocked(sid, route.streamID)
			}
			delete(s.sessionRoutes, sid)
			if route.nativeSessionID != "" && s.nativeOwners[route.nativeSessionID] == sid {
				delete(s.nativeOwners, route.nativeSessionID)
			}
		}
	}
}

func runtimeHashID(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:24]
}

func extractSessionIDFromResult(res any) string {
	m, ok := res.(map[string]any)
	if !ok {
		return ""
	}
	if sess, ok := m["session"].(proxysdk.Session); ok {
		return sess.ID
	}
	if sessMap, ok := m["session"].(map[string]any); ok {
		return strField(sessMap, "id")
	}
	return ""
}

func extractStreamIDFromResult(res any) string {
	m, ok := res.(map[string]any)
	if !ok {
		return ""
	}
	if sess, ok := m["session"].(proxysdk.Session); ok {
		return sess.StreamID
	}
	if sessMap, ok := m["session"].(map[string]any); ok {
		return strField(sessMap, "streamId")
	}
	return ""
}

func extractNativeIDFromResult(res any) string {
	m, ok := res.(map[string]any)
	if !ok {
		return ""
	}
	if sess, ok := m["session"].(proxysdk.Session); ok && sess.NativeSession != nil {
		return sess.NativeSession.ID
	}
	if sessMap, ok := m["session"].(map[string]any); ok {
		if nativeMap, ok := sessMap["nativeSession"].(map[string]any); ok {
			return strField(nativeMap, "id")
		}
	}
	return ""
}
