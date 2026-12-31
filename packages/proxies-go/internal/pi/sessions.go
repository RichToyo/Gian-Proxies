package pi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type session struct {
	mu            sync.Mutex
	info          sdk.Session
	client        *rpc
	clientIgnored *atomic.Bool
	bin           string
	launchArgs    []string
	cwd           string
	notify        *sdk.Notifier
	active        *turn
	head          string
	boundaries    map[string]boundary
	replay        sdk.SessionReplayResult
	initial       state
	hasModel      bool
	legacyEnd     bool
	contextWindow int64
	mcpDir        string
	mcpCleanup    sync.Once
	closeCtx      context.Context
	closeCancel   context.CancelFunc
	statsWg       sync.WaitGroup
}

type boundary struct {
	count int
	last  string
}
type model struct {
	Provider, ID, Name string
	ContextWindow      int64 `json:"contextWindow"`
}
type state struct {
	SessionFile, SessionID, ThinkingLevel string
	Model                                 model
}

// A Pi filename alone is not a workspace identity: different cwd strings
// can map to the same Pi sessions directory. Keep both in the opaque ID.
type nativeRef struct{ CWD, Path, ID string }

func (s *session) native(st state) *sdk.NativeSessionID {
	if !filepath.IsAbs(st.SessionFile) || st.SessionID == "" {
		return nil
	}
	// Pi reserves a path at startup but does not necessarily persist an
	// empty session. Never give Host a resume handle for a missing file.
	if info, err := os.Lstat(st.SessionFile); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	raw, _ := json.Marshal(nativeRef{s.cwd, st.SessionFile, st.SessionID})
	return &sdk.NativeSessionID{ID: base64.RawURLEncoding.EncodeToString(raw)}
}

func (s *session) validate(ctx context.Context, id string) (nativeRef, error) {
	var ref nativeRef
	bad := sdk.ErrNativeSessionNotFound("Pi session is not available in this workspace.")
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || json.Unmarshal(raw, &ref) != nil || ref.CWD != s.cwd || ref.ID == "" || !filepath.IsAbs(ref.Path) || filepath.Clean(ref.Path) != ref.Path || filepath.Ext(ref.Path) != ".jsonl" {
		return ref, bad
	}
	var initial state
	if err := s.client.call(ctx, "get_state", nil, &initial); err != nil {
		return ref, err
	}
	if filepath.Dir(ref.Path) != filepath.Dir(initial.SessionFile) {
		return ref, bad
	}
	info, err := os.Lstat(ref.Path)
	if err != nil || !info.Mode().IsRegular() {
		return ref, bad
	}
	return ref, nil
}

func (s *session) snapshot() sdk.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

func (s *session) cleanupMCP() {
	s.mcpCleanup.Do(func() {
		if s.mcpDir != "" {
			_ = os.RemoveAll(s.mcpDir)
		}
	})
}

func modelConfirmed(m model) bool {
	return strings.TrimSpace(m.Provider) != "" && strings.TrimSpace(m.ID) != ""
}

func (s *session) hasConfirmedModel() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasModel
}

func (s *session) startClient() (*rpc, *atomic.Bool, error) {
	ignored := &atomic.Bool{}
	client, err := launchWithArgs(s.bin, s.cwd, slices.Clone(s.launchArgs), s.event, func() {
		if ignored.Load() {
			return
		}
		s.exited()
	})
	if err != nil {
		return nil, nil, err
	}
	return client, ignored, nil
}

// restartForLogin restarts the Pi RPC subprocess when a session was opened
// without a confirmed model (e.g., while signed out). A long-lived Pi RPC
// process retains its startup model/auth state and rejects set_model even
// after the user signs in externally.
func (s *session) restartForLogin(ctx context.Context) error {
	s.mu.Lock()
	if s.hasModel || s.info.State != "idle" || s.active != nil {
		s.mu.Unlock()
		return nil
	}
	oldClient := s.client
	oldIgnored := s.clientIgnored
	prevInitial := s.initial
	s.mu.Unlock()

	if oldClient == nil || oldClient.exited() {
		return sdk.ErrSessionStale("Pi RPC exited.")
	}

	if oldIgnored != nil {
		oldIgnored.Store(true)
	}
	_ = oldClient.close()

	newClient, newIgnored, err := s.startClient()
	if err != nil {
		s.mu.Lock()
		if s.info.State != "closed" {
			s.info.State = "error"
		}
		s.mu.Unlock()
		s.cleanupMCP()
		return err
	}

	cleanupNew := true
	defer func() {
		if cleanupNew {
			newIgnored.Store(true)
			_ = newClient.close()
			s.mu.Lock()
			if s.info.State != "closed" {
				s.info.State = "error"
			}
			s.mu.Unlock()
			s.cleanupMCP()
		}
	}()

	reattached := false
	if filepath.IsAbs(prevInitial.SessionFile) {
		if info, statErr := os.Lstat(prevInitial.SessionFile); statErr == nil && info.Mode().IsRegular() {
			var data struct{ Cancelled bool }
			if err := newClient.call(ctx, "switch_session", object{"sessionPath": prevInitial.SessionFile}, &data); err != nil {
				return err
			}
			if data.Cancelled {
				return sdk.ErrCancelled("Pi cancelled switch_session.")
			}
			reattached = true
		}
	}
	if !reattached {
		var data struct{ Cancelled bool }
		if err := newClient.call(ctx, "new_session", object{}, &data); err != nil {
			return err
		}
		if data.Cancelled {
			return sdk.ErrCancelled("Pi cancelled new_session.")
		}
	}

	var current state
	if err := newClient.call(ctx, "get_state", nil, &current); err != nil {
		return err
	}
	cat, catErr := readCatalog(ctx, newClient, current)

	var updatedNative *sdk.NativeSessionID
	var scope sdk.SessionScope
	s.mu.Lock()
	if s.info.State != "idle" {
		s.mu.Unlock()
		return sdk.ErrRuntimeUnavailable("Pi exited during restart.", true)
	}
	s.client = newClient
	s.clientIgnored = newIgnored
	s.initial = current
	s.hasModel = modelConfirmed(current.Model)
	if current.Model.ContextWindow > 0 {
		s.contextWindow = current.Model.ContextWindow
	}
	if id := s.native(current); id != nil {
		if s.info.NativeSession == nil || s.info.NativeSession.ID != id.ID {
			s.info.NativeSession = id
			updatedNative = id
			scope = sdk.SessionScope{SessionID: s.info.ID, StreamID: s.info.StreamID}
		}
	}
	if catErr == nil && len(cat.ConfigOptions) > 0 {
		s.info.TurnConfigOptions = cat.ConfigOptions
		s.info.TurnConfigRevision = cat.CatalogRevision
	}
	s.mu.Unlock()

	cleanupNew = false
	if updatedNative != nil {
		s.notify.SessionUpdated(scope, sdk.SessionUpdatedData{NativeSession: updatedNative})
	}
	return nil
}

func (s *session) close() error {
	s.mu.Lock()
	if s.active != nil {
		s.finish("cancelled", "")
	}
	s.info.State = "closed"
	cancel := s.closeCancel
	client := s.client
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var err error
	if client != nil {
		err = client.close()
	}
	s.statsWg.Wait()
	s.cleanupMCP()
	return err
}

func (s *session) rename(ctx context.Context, name string) (any, error) {
	clean := sanitizeSessionName(name)
	if clean == "" {
		return nil, invalid()
	}
	if err := s.client.call(ctx, "set_session_name", object{"name": clean}, nil); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.info.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	s.mu.Unlock()
	return sdk.OKResult{OK: true}, nil
}

func (s *session) exited() {
	s.mu.Lock()
	if s.info.State == "closed" {
		s.mu.Unlock()
		s.cleanupMCP()
		return
	}
	if s.active != nil {
		s.finish("", "Pi RPC exited during the turn.")
	}
	s.info.State = "error"
	s.mu.Unlock()
	s.cleanupMCP()
}

func (s *session) change(ctx context.Context, command string, fields object) error {
	var data struct{ Cancelled bool }
	if err := s.client.call(ctx, command, fields, &data); err != nil {
		return err
	}
	if data.Cancelled {
		return sdk.ErrCancelled("Pi cancelled " + command + ".")
	}
	return nil
}

type openParams struct {
	id, cwd, native, parent string
	branch, entry           string
	config                  sdk.ConfigMap
	replay                  bool
	toolProfile             sdk.ToolProfile
	hostServices            []sdk.HostServiceDescriptor
}

func (p *Proxy) open(ctx context.Context, params openParams) (*session, error) {
	id, cwd, native, parent := params.id, params.cwd, params.native, params.parent
	branch := params.branch
	if p.sessions[id] != nil {
		return nil, sdk.ErrConflict("Pi session already exists.")
	}
	if !filepath.IsAbs(cwd) || native != "" && parent != "" {
		return nil, invalid()
	}
	if err := validatePiHostServices(params.hostServices); err != nil {
		return nil, err
	}
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, invalid()
	}
	mcpDir, mcpExtPath, err := writePiMCPExtension(params.hostServices)
	if err != nil {
		return nil, err
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	now := time.Now().UTC().Format(time.RFC3339Nano)
	launchArgs := buildPiLaunchArgs(params.toolProfile, params.hostServices, mcpExtPath)
	s := &session{
		legacyEnd:   p.legacyEnd,
		info:        sdk.Session{ToolProfile: params.toolProfile, ID: id, StreamID: sdk.NewUUID(), State: "idle", SessionConfig: sdk.ConfigMap{}, CreatedAt: now, UpdatedAt: now},
		bin:         p.bin,
		launchArgs:  launchArgs,
		cwd:         cwd,
		notify:      p.notify,
		boundaries:  map[string]boundary{},
		replay:      sdk.SessionReplayResult{ReplayStreamID: sdk.NewUUID(), Events: []sdk.ReplayEvent{}},
		mcpDir:      mcpDir,
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}
	s.client, s.clientIgnored, err = s.startClient()
	if err != nil {
		closeCancel()
		s.cleanupMCP()
		return nil, err
	}
	defer func() {
		if p.sessions[id] != s {
			_ = s.close()
		}
	}()
	var source nativeRef
	if native != "" {
		source, err = s.validate(ctx, native)
		if err != nil {
			return nil, err
		}
		if err := s.change(ctx, "switch_session", object{"sessionPath": source.Path}); err != nil {
			return nil, err
		}
		var current state
		if err := s.client.call(ctx, "get_state", nil, &current); err != nil {
			return nil, err
		}
		if current.SessionID != source.ID || current.SessionFile != source.Path {
			return nil, sdk.ErrNativeSessionNotFound("Pi switched to a different session.")
		}
		if branch != "" {
			fields := object{}
			if branch == "fork" {
				fields["entryId"] = params.entry
			}
			if err := s.change(ctx, branch, fields); err != nil {
				return nil, err
			}
		}
	} else {
		fields := object{}
		if parent != "" {
			ref, err := s.validate(ctx, parent)
			if err != nil {
				return nil, err
			}
			fields["parentSession"] = ref.Path
		}
		if err := s.change(ctx, "new_session", fields); err != nil {
			return nil, err
		}
	}
	if _, err := configure(ctx, s.client, params.config); err != nil {
		return nil, err
	}
	var current state
	if err := s.client.call(ctx, "get_state", nil, &current); err != nil {
		return nil, err
	}
	if branch != "" && (current.SessionFile == source.Path || current.SessionID == source.ID) {
		return nil, sdk.ErrForkBoundaryUnavailable("Pi did not create an independent session.")
	}
	var initialStats piSessionStats
	var hasInitialStats bool
	if native != "" {
		// Read history through Pi only. Do not duplicate a persisted Host log.
		var history struct{ Messages []historyMessage }
		if params.replay || branch != "" {
			if err := s.client.call(ctx, "get_messages", nil, &history); err != nil {
				return nil, err
			}
			s.captureHistory(history.Messages)
		}
		if err := s.client.call(ctx, "get_session_stats", nil, &initialStats); err != nil {
			return nil, err
		}
		hasInitialStats = true
		if initialStats.SessionID != "" && initialStats.SessionID != current.SessionID {
			return nil, sdk.ErrSessionStale("Pi history belongs to a different session.")
		}
		if branch != "" && (len(history.Messages) == 0 || initialStats.TotalMessages == 0) {
			return nil, sdk.ErrForkBoundaryUnavailable("Pi fork has no history.")
		}
	}
	cat, err := readCatalog(ctx, s.client, current)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.info.State != "idle" {
		s.mu.Unlock()
		return nil, sdk.ErrRuntimeUnavailable("Pi exited during startup.", true)
	}
	s.initial = current
	s.hasModel = modelConfirmed(current.Model)
	if current.Model.ContextWindow > 0 {
		s.contextWindow = current.Model.ContextWindow
	}
	s.info.NativeSession = s.native(current)
	if native != "" && s.info.NativeSession == nil {
		s.mu.Unlock()
		return nil, sdk.ErrSessionError("Pi did not persist the session file.")
	}
	if len(cat.ConfigOptions) > 0 {
		s.info.TurnConfigOptions = cat.ConfigOptions
		s.info.TurnConfigRevision = cat.CatalogRevision
	}
	scope := sdk.SessionScope{SessionID: s.info.ID, StreamID: s.info.StreamID}
	p.sessions[id] = s
	s.mu.Unlock()
	if hasInitialStats {
		if usageData, ok := buildPiSessionStatsUsage(initialStats); ok {
			s.notify.SessionUsageUpdated(scope, usageData)
		}
	}
	return s, nil
}

func (p *Proxy) create(ctx context.Context, args sdk.SessionCreateParams, parent string) (any, error) {
	params := openParams{
		id:           args.SessionID,
		cwd:          args.Workspace.CWD,
		parent:       parent,
		config:       args.Config,
		toolProfile:  args.ToolProfile,
		hostServices: args.HostServices,
	}
	if args.NativeSession != nil {
		params.replay = args.NativeSession.History == "replay"
		params.native = args.NativeSession.ID
		if params.native == "" {
			return nil, invalid()
		}
	}
	s, err := p.open(ctx, params)
	if err != nil {
		return nil, err
	}
	return sdk.SessionResult{Session: s.snapshot()}, nil
}

type userEntries struct{ Messages []struct{ EntryID string } }

// Pi forks BEFORE the target prompt; Gian forks AFTER the selected turn.
// Remember the user-entry prefix before the next turn, including any steering.
func (s *session) recordBoundary(ctx context.Context) {
	s.mu.Lock()
	head := s.head
	s.mu.Unlock()
	if head == "" {
		return
	}
	var entries userEntries
	if s.client.call(ctx, "get_fork_messages", nil, &entries) == nil && len(entries.Messages) > 0 {
		n := len(entries.Messages)
		s.boundaries[head] = boundary{n, entries.Messages[n-1].EntryID}
	}
}

func (p *Proxy) fork(ctx context.Context, args sdk.SessionForkParams) (any, error) {
	src := p.sessions[args.SourceSessionID]
	if src == nil {
		return nil, sdk.ErrSessionNotFound("Pi source not found.")
	}
	info := src.snapshot()
	if info.StreamID != args.SourceStreamID {
		return nil, sdk.ErrSessionStale("Stale Pi source stream.")
	}
	if info.State != "idle" {
		return nil, sdk.ErrSessionBusy("Pi source is not idle.", true)
	}
	src.mu.Lock()
	head := src.head
	src.mu.Unlock()
	command, entry := "clone", ""
	anchor := args.Anchor
	if anchor.Type == "turn" {
		if anchor.TurnID == "" || anchor.TurnID != anchor.SourceTurnID {
			return nil, sdk.ErrForkBoundaryUnavailable("No matching Pi turn.")
		}
		if anchor.TurnID != head {
			b, ok := src.boundaries[anchor.TurnID]
			var entries userEntries
			if !ok || src.client.call(ctx, "get_fork_messages", nil, &entries) != nil || len(entries.Messages) <= b.count || entries.Messages[b.count-1].EntryID != b.last {
				return nil, sdk.ErrForkBoundaryUnavailable("Pi branch has no verified next prompt.")
			}
			command, entry = "fork", entries.Messages[b.count].EntryID
			if entry == "" {
				return nil, sdk.ErrForkBoundaryUnavailable("Missing Pi entry ID.")
			}
		}
		head = anchor.TurnID
	} else if anchor.Type != "head" {
		return nil, invalid()
	}
	if head == "" || info.NativeSession == nil {
		return nil, sdk.ErrForkBoundaryUnavailable("No live Pi turn to fork.")
	}
	child, err := p.open(ctx, openParams{
		id:           args.SessionID,
		cwd:          src.cwd,
		native:       info.NativeSession.ID,
		branch:       command,
		entry:        entry,
		hostServices: args.HostServices,
	})
	if err != nil {
		return nil, err
	}
	return sdk.SessionForkResult{Session: child.snapshot(), Origin: sdk.ForkOrigin{Kind: "fork", SessionID: info.ID, TurnID: head, SourceTurnID: head}}, nil
}

type historyMessage struct {
	message
	Timestamp int64
	Content   json.RawMessage
}

// Pi user content can be a string or a list of typed blocks. Images and
// tool results are never materialized as local files during replay.
func (s *session) captureHistory(messages []historyMessage) {
	var source, at string
	var last message
	emit := func(method string, data any) {
		n := len(s.replay.Events) + 1
		s.replay.Events = append(s.replay.Events, sdk.ReplayEvent{
			Method: method, EventID: source + ":" + strconv.Itoa(n), SessionID: s.info.ID, Sequence: n,
			ReplayStreamID: s.replay.ReplayStreamID, SourceTurnID: source, EmittedAt: at, Data: data,
		})
	}
	end := func() {
		if source == "" {
			return
		}
		if last.StopReason == "error" {
			emit(sdk.NotifyTurnFailed, sdk.TurnFailedData{Error: sdk.RuntimeErrorData{DomainCode: sdk.DomainRuntimeError, Message: "Pi reported a model error.", Details: object{}}})
			return
		}
		reason := "completed"
		switch last.StopReason {
		case "aborted":
			reason = "interrupted"
		case "length":
			reason = "limit_reached"
		}
		emit(sdk.NotifyTurnCompleted, sdk.TurnCompletedData{StopReason: reason})
	}
	for i, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if m.Role == "user" || source == "" {
			end()
			last = message{}
			source = "pi:" + strconv.FormatInt(m.Timestamp, 10) + ":" + strconv.Itoa(i)
			at = time.UnixMilli(m.Timestamp).UTC().Format(time.RFC3339Nano)
			emit(sdk.NotifyTurnStarted, object{})
		}
		at = time.UnixMilli(m.Timestamp).UTC().Format(time.RFC3339Nano)
		var parts []struct{ Type, Text, Thinking string }
		var text string
		if json.Unmarshal(m.Content, &text) != nil {
			_ = json.Unmarshal(m.Content, &parts)
		}
		if m.Role == "user" {
			lines := []string{}
			if text != "" {
				lines = append(lines, text)
			}
			for _, b := range parts {
				if b.Type == "text" {
					lines = append(lines, b.Text)
				}
			}
			if len(lines) > 0 {
				emit(sdk.NotifyInputRecorded, sdk.InputRecordedData{Input: []sdk.InputItem{{Type: "text", Text: strings.Join(lines, "\n")}}})
			}
			continue
		}
		last = m.message
		for _, b := range parts {
			kind, value := b.Type, b.Text
			if kind == "thinking" {
				kind, value = "reasoning", b.Thinking
			}
			if (kind == "text" || kind == "reasoning") && value != "" {
				emit(sdk.NotifyContentCompleted, sdk.ContentCompletedData{ContentID: source + ":" + strconv.Itoa(len(s.replay.Events)), Kind: kind, Content: value})
			}
		}
	}
	end()
}

func (s *session) page(params sdk.SessionReplayParams) (sdk.SessionReplayResult, error) {
	page := s.replay
	offset := 0
	if params.Cursor != nil {
		var err error
		offset, err = strconv.Atoi(*params.Cursor)
		if err != nil || offset < 0 || offset > len(page.Events) {
			return sdk.SessionReplayResult{}, invalid()
		}
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 200
	}
	end := offset
	size := 0
	for end < len(page.Events) && end-offset < limit {
		raw, _ := json.Marshal(page.Events[end])
		size += len(raw) + 1
		if size > sdk.MaxNDJSONLineBytes-4096 {
			if end == offset {
				return sdk.SessionReplayResult{}, sdk.ErrSessionError("Pi history item exceeds frame size.")
			}
			break
		}
		end++
	}
	if end < len(page.Events) {
		page.NextCursor = sdk.StrPtr(strconv.Itoa(end))
	}
	page.Events = page.Events[offset:end]
	return page, nil
}
