package zcode

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// OwnershipState represents the lifecycle state of a ZCode native session.
type OwnershipState string

const (
	StateDetached           OwnershipState = "detached"
	StateAttaching          OwnershipState = "attaching"
	StateIdleOwned          OwnershipState = "idle-owned"
	StateRunningOwned       OwnershipState = "running-owned"
	StateWaitingInteraction OwnershipState = "waiting-interaction"
	StateQuarantined        OwnershipState = "quarantined"
)

const maxPersistedSessions = 500

// ConfirmedModelRef stores the last confirmed model selection for rollback.
type ConfirmedModelRef struct {
	ProviderID     string
	ModelID        string
	ReasoningLevel string
}

// ConfirmedNativeSettings holds the last confirmed turn settings for a session.
type ConfirmedNativeSettings struct {
	Model        *ConfirmedModelRef
	ThoughtLevel string
	Mode         string
}

// Clone deep-copies ConfirmedNativeSettings.
func (c ConfirmedNativeSettings) Clone() ConfirmedNativeSettings {
	out := ConfirmedNativeSettings{
		ThoughtLevel: c.ThoughtLevel,
		Mode:         c.Mode,
	}
	if c.Model != nil {
		m := *c.Model
		out.Model = &m
	}
	return out
}

// SessionRecord tracks one Gian-to-ZCode session binding.
type SessionRecord struct {
	ToolProfile             proxysdk.ToolProfile
	SessionID               string
	StreamID                string
	NativeSessionID         string
	RuntimeKey              string
	State                   OwnershipState
	SessionConfig           proxysdk.ConfigMap
	CreatedAt               string
	UpdatedAt               string
	ConfirmedNativeSettings ConfirmedNativeSettings
	ActiveTurnID            string
	ActiveNativeTurnID      string
	HostMCPServers          []map[string]any
	TerminalFinalizing      bool
	ReplayHistory           bool // Applies only to the current attachment.
}

// Clone deep-copies a SessionRecord so callers never race on registry state.
func (rec *SessionRecord) Clone() *SessionRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if rec.SessionConfig != nil {
		cp.SessionConfig = make(proxysdk.ConfigMap, len(rec.SessionConfig))
		for k, v := range rec.SessionConfig {
			cp.SessionConfig[k] = v
		}
	}
	cp.ConfirmedNativeSettings = rec.ConfirmedNativeSettings.Clone()
	if rec.HostMCPServers != nil {
		cp.HostMCPServers = cloneMapSlice(rec.HostMCPServers)
	}
	return &cp
}

func cloneMapSlice(in []map[string]any) []map[string]any {
	if in == nil {
		return nil
	}
	out := make([]map[string]any, len(in))
	for i, m := range in {
		if m == nil {
			continue
		}
		raw, err := json.Marshal(m)
		if err != nil {
			cp := make(map[string]any, len(m))
			for k, v := range m {
				cp[k] = v
			}
			out[i] = cp
			continue
		}
		var cp map[string]any
		if err := json.Unmarshal(raw, &cp); err == nil {
			out[i] = cp
		}
	}
	return out
}

type persistedOwnershipFile struct {
	SchemaVersion int                     `json:"schemaVersion"`
	Sessions      []persistedSessionEntry `json:"sessions"`
}

type persistedSessionEntry struct {
	SessionID       string         `json:"sessionId"`
	NativeSessionID string         `json:"nativeSessionId"`
	RuntimeKey      string         `json:"runtimeKey"`
	State           OwnershipState `json:"state"`
	UpdatedAt       string         `json:"updatedAt"`
}

type pendingQuarantinedDetach struct {
	sessionID       string
	nativeSessionID string
}

// workspaceOwnershipGuard serializes ownership file loads and writes for one
// workspace directory across runtime generations so a stale/evicted/superseded
// runtime can NEVER overwrite a replacement runtime's ownership file on disk,
// and any failed-adoption / failed-publication cleanup during a single, double,
// or N-generation handoff is either applied directly to the current disk-owning
// generation or replayed atomically onto the newly claimed generation when it
// installs its registry.
type workspaceOwnershipGuard struct {
	mu                      sync.Mutex
	claimedGen              uint64
	activeGen               uint64
	activeRegistry          *SessionRegistry
	pendingDetaches         []pendingQuarantinedDetach
	afterClaimBeforeInstall func() // optional test hook for deterministic handoff race tests
}

func (g *workspaceOwnershipGuard) addPendingDetachLocked(sessionID, nativeSessionID string) {
	if g == nil || sessionID == "" {
		return
	}
	for _, existing := range g.pendingDetaches {
		if existing.sessionID == sessionID && existing.nativeSessionID == nativeSessionID {
			return
		}
	}
	g.pendingDetaches = append(g.pendingDetaches, pendingQuarantinedDetach{
		sessionID:       sessionID,
		nativeSessionID: nativeSessionID,
	})
}

func (g *workspaceOwnershipGuard) recordOrDetachQuarantined(owner *SessionRegistry, sessionID, nativeSessionID string) {
	if g == nil || sessionID == "" {
		return
	}
	for {
		g.mu.Lock()
		active := g.activeRegistry
		if active != nil && g.activeGen == g.claimedGen {
			if active == owner {
				// owner itself is still the active disk-owning generation;
				// its own persistLocked already wrote or will write disk.
				g.mu.Unlock()
				return
			}
			g.mu.Unlock()
			skippedStale := active.detachQuarantinedByNativeChecked(sessionID, nativeSessionID)
			if !skippedStale {
				return
			}
			// active lost disk ownership to a newer claimed generation before
			// persisting; loop to queue into pendingDetaches or apply to the
			// newly installed active generation.
			continue
		}
		// Handoff in progress (activeRegistry == nil OR activeGen != claimedGen):
		// a newer generation has been claimed (1st, 2nd, or Nth handoff) and has
		// not finished installing its registry yet. Queue the cleanup so the
		// installing generation replays and persists it atomically right after
		// loading disk.
		g.addPendingDetachLocked(sessionID, nativeSessionID)
		g.mu.Unlock()
		return
	}
}

// SessionRegistry owns exclusive Gian<->ZCode session mappings and persists
// identity metadata atomically under GIAN_PLUGIN_DATA_DIR.
type SessionRegistry struct {
	mu             sync.Mutex
	cond           *sync.Cond
	dataDir        string
	guard          *workspaceOwnershipGuard
	guardGen       uint64
	sessions       map[string]*SessionRecord
	order          []string
	byNative       map[string]string
	loadSucceeded  bool
	lastLoadErr    error
	lastPersistErr error
	onPersistError func(error)
}

func (r *SessionRegistry) applyPendingDetachesLocked(pending []pendingQuarantinedDetach) bool {
	cleaned := false
	for _, pd := range pending {
		cur := r.sessions[pd.sessionID]
		if cur == nil {
			continue
		}
		isStaleLoaded := cur.State == StateQuarantined || strings.HasPrefix(cur.StreamID, "stale-")
		if !isStaleLoaded {
			continue
		}
		if pd.nativeSessionID != "" && cur.NativeSessionID != pd.nativeSessionID {
			continue
		}
		delete(r.sessions, pd.sessionID)
		r.removeOrderLocked(pd.sessionID)
		if r.byNative[cur.NativeSessionID] == pd.sessionID {
			delete(r.byNative, cur.NativeSessionID)
		}
		cleaned = true
	}
	return cleaned
}

// NewSessionRegistry creates and loads a SessionRegistry from dataDir.
func NewSessionRegistry(dataDir string) *SessionRegistry {
	r, _ := NewSessionRegistryForWorkspace(dataDir, nil)
	return r
}

// NewSessionRegistryForWorkspace atomically claims the next workspace
// generation on guard, loads zcode-ownership.json, applies any pending
// orphaned-session cleanups queued during the handoff, persists if cleaned,
// and installs the new registry as activeRegistry.
func NewSessionRegistryForWorkspace(dataDir string, guard *workspaceOwnershipGuard) (*SessionRegistry, uint64) {
	r := &SessionRegistry{
		dataDir:  dataDir,
		guard:    guard,
		sessions: make(map[string]*SessionRecord),
		byNative: make(map[string]string),
	}
	r.cond = sync.NewCond(&r.mu)
	if guard == nil {
		r.load()
		return r, 0
	}

	guard.mu.Lock()
	guard.claimedGen++
	gen := guard.claimedGen
	r.guardGen = gen
	hook := guard.afterClaimBeforeInstall
	guard.mu.Unlock()

	if hook != nil {
		hook()
	}

	r.mu.Lock()
	guard.mu.Lock()
	r.load()
	cleaned := false
	if len(guard.pendingDetaches) > 0 && r.loadSucceeded {
		cleaned = r.applyPendingDetachesLocked(guard.pendingDetaches)
	}
	if guard.claimedGen == gen {
		var perr error
		if cleaned {
			perr = r.persistUnderGuardLocked()
		}
		// Clear pendingDetaches ONLY after a verified readable load and
		// verified clean disk persistence; NEVER discard pending cleanups when
		// load failed (lastLoadErr != nil) or persistence failed (perr != nil).
		if r.loadSucceeded && perr == nil {
			guard.pendingDetaches = nil
		}
		guard.activeRegistry = r
		guard.activeGen = gen
	}
	guard.mu.Unlock()
	r.mu.Unlock()
	return r, gen
}

// SetPersistErrorHandler registers a callback notified whenever atomic persistence fails.
func (r *SessionRegistry) SetPersistErrorHandler(fn func(error)) {
	r.mu.Lock()
	r.onPersistError = fn
	r.mu.Unlock()
}

// LastPersistError returns the most recent persistence error, if any.
func (r *SessionRegistry) LastPersistError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastPersistErr
}

// LastLoadError returns any error encountered while loading persisted state on startup.
func (r *SessionRegistry) LastLoadError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastLoadErr
}

// EnsureReady verifies that the ownership baseline has been cleanly loaded
// from disk (attempting locked reconciliation if an earlier load failed) AND
// that the ownership directory is currently writable via an exclusive probe
// temp file (immediately unlinked). Callers must invoke EnsureReady BEFORE
// triggering side-effecting native commands (such as createSession or
// forkAssistant) so persistent load failures or read-only directories fail
// closed with RUNTIME_ERROR and zero orphan native sessions.
func (r *SessionRegistry) EnsureReady() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLoadedLocked(); err != nil {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("Failed to load ZCode session ownership: %v", err),
		}
	}
	if err := r.probeWritableLocked(); err != nil {
		return &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("ZCode session ownership directory is not writable: %v", err),
		}
	}
	return nil
}

func (r *SessionRegistry) probeWritableLocked() error {
	fp := r.filePath()
	if fp == "" {
		return nil
	}
	if r.guard != nil {
		r.guard.mu.Lock()
		defer r.guard.mu.Unlock()
		if r.guard.claimedGen != r.guardGen {
			return fmt.Errorf("stale ownership generation cannot write")
		}
	}
	dir := filepath.Dir(fp)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.lastPersistErr = fmt.Errorf("mkdir ownership dir: %w", err)
		return r.lastPersistErr
	}
	probe := filepath.Join(dir, fmt.Sprintf(".zcode-ownership.%s.probe", RandomID()))
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		r.lastPersistErr = fmt.Errorf("probe ownership dir writability: %w", err)
		return r.lastPersistErr
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(probe)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		r.lastPersistErr = fmt.Errorf("chmod ownership probe file: %w", err)
		return r.lastPersistErr
	}
	if _, err := f.Write([]byte("{}")); err != nil {
		cleanup()
		r.lastPersistErr = fmt.Errorf("write ownership probe file: %w", err)
		return r.lastPersistErr
	}
	if err := f.Sync(); err != nil {
		cleanup()
		r.lastPersistErr = fmt.Errorf("sync ownership probe file: %w", err)
		return r.lastPersistErr
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(probe)
		r.lastPersistErr = fmt.Errorf("close ownership probe file: %w", err)
		return r.lastPersistErr
	}
	if err := os.Remove(probe); err != nil {
		r.lastPersistErr = fmt.Errorf("remove ownership probe file: %w", err)
		return r.lastPersistErr
	}
	return nil
}

// Persist forces an atomic write of the current registry state and returns any error.
func (r *SessionRegistry) Persist() error {
	r.mu.Lock()
	err := r.persistLocked()
	cb := r.onPersistError
	r.mu.Unlock()
	if err != nil && cb != nil {
		cb(err)
	}
	return err
}

func (r *SessionRegistry) filePath() string {
	if r.dataDir == "" {
		return ""
	}
	return filepath.Join(r.dataDir, "zcode-ownership.json")
}

func isValidOwnershipState(st OwnershipState) bool {
	switch st {
	case StateDetached, StateAttaching, StateIdleOwned, StateRunningOwned, StateWaitingInteraction, StateQuarantined:
		return true
	default:
		return false
	}
}

// isValidISO8601Timestamp validates strict RFC3339 / RFC3339Nano ISO-8601
// timestamps with valid calendar date, time, and timezone offset (Z or
// ±00:00..±23:59), matching @gian/proxy-protocol Zod timestamp checks.
func isValidISO8601Timestamp(s string) bool {
	if s == "" || strings.TrimSpace(s) != s {
		return false
	}
	tIdx := strings.IndexByte(s, 'T')
	if tIdx != 10 {
		return false
	}
	tzStart := -1
	if strings.HasSuffix(s, "Z") {
		tzStart = len(s) - 1
	} else if len(s) >= 25 {
		sign := s[len(s)-6]
		if (sign == '+' || sign == '-') && s[len(s)-3] == ':' {
			hh := s[len(s)-5 : len(s)-3]
			mm := s[len(s)-2:]
			if hh[0] < '0' || hh[0] > '9' || hh[1] < '0' || hh[1] > '9' ||
				mm[0] < '0' || mm[0] > '9' || mm[1] < '0' || mm[1] > '9' {
				return false
			}
			hVal := int(hh[0]-'0')*10 + int(hh[1]-'0')
			mVal := int(mm[0]-'0')*10 + int(mm[1]-'0')
			if hVal > 23 || mVal > 59 {
				return false
			}
			tzStart = len(s) - 6
		}
	}
	if tzStart < 19 {
		return false
	}
	// Handle arbitrary fractional digit counts (>9 digits) safely before time.Parse.
	toParse := s
	if tzStart > 19 {
		if s[19] != '.' || tzStart == 20 {
			return false
		}
		frac := s[20:tzStart]
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return false
			}
		}
		if len(frac) > 9 {
			toParse = s[:20] + frac[:9] + s[tzStart:]
		}
	}
	_, err := time.Parse(time.RFC3339Nano, toParse)
	return err == nil
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var val uint16
	for i := 0; i < 4; i++ {
		c := b[i]
		val <<= 4
		switch {
		case c >= '0' && c <= '9':
			val |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			val |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			val |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return val, true
}

// validateStrictUTF8AndJSONStrings rejects invalid UTF-8 bytes and unpaired
// UTF-16 surrogate escapes (\uD800..\uDFFF) in raw JSON string literals before
// Go's encoding/json can silently substitute U+FFFD.
func validateStrictUTF8AndJSONStrings(raw []byte) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("parse ownership file: invalid UTF-8 byte sequence")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		i++
		closed := false
		for i < len(raw) {
			ch := raw[i]
			if ch == '"' {
				closed = true
				break
			}
			if ch == '\\' {
				i++
				if i >= len(raw) {
					return fmt.Errorf("parse ownership file: unterminated string escape")
				}
				if raw[i] == 'u' {
					if i+4 >= len(raw) {
						return fmt.Errorf("parse ownership file: truncated unicode escape")
					}
					u1, ok := parseHex4(raw[i+1 : i+5])
					if !ok {
						return fmt.Errorf("parse ownership file: invalid unicode escape")
					}
					if u1 >= 0xD800 && u1 <= 0xDBFF {
						// High surrogate MUST be immediately followed by \uXXXX low surrogate.
						if i+10 >= len(raw) || raw[i+5] != '\\' || raw[i+6] != 'u' {
							return fmt.Errorf("parse ownership file: unpaired high UTF-16 surrogate \\u%04X", u1)
						}
						u2, ok2 := parseHex4(raw[i+7 : i+11])
						if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
							return fmt.Errorf("parse ownership file: unpaired high UTF-16 surrogate \\u%04X", u1)
						}
						i += 10
					} else if u1 >= 0xDC00 && u1 <= 0xDFFF {
						return fmt.Errorf("parse ownership file: unpaired low UTF-16 surrogate \\u%04X", u1)
					} else {
						i += 4
					}
				}
			}
			i++
		}
		if !closed {
			return fmt.Errorf("parse ownership file: unterminated JSON string")
		}
	}
	return nil
}

// validateNoDuplicateJSONKeys recursively scans raw JSON tokens and rejects
// invalid UTF-8, unpaired UTF-16 surrogates, duplicate object keys at every
// nesting level (including Unicode-escaped equivalents such as \u0073essions
// vs sessions), and trailing tokens.
func validateNoDuplicateJSONKeys(raw []byte) error {
	if err := validateStrictUTF8AndJSONStrings(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := checkNoDupJSONValue(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("parse ownership file: unexpected trailing JSON token")
		}
		return fmt.Errorf("parse ownership file: trailing content: %w", err)
	}
	return nil
}

func checkNoDupJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("parse ownership file: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("parse ownership file: %w", err)
			}
			key, ok := kTok.(string)
			if !ok {
				return fmt.Errorf("parse ownership file: expected string object key")
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("parse ownership file: duplicate JSON key %q", key)
			}
			seen[key] = struct{}{}
			if err := checkNoDupJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("parse ownership file: %w", err)
		}
		if endTok != json.Delim('}') {
			return fmt.Errorf("parse ownership file: expected closing object delimiter")
		}
	case '[':
		for dec.More() {
			if err := checkNoDupJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("parse ownership file: %w", err)
		}
		if endTok != json.Delim(']') {
			return fmt.Errorf("parse ownership file: expected closing array delimiter")
		}
	}
	return nil
}

// parseOwnershipDocument strictly validates zcode-ownership.json structure:
// top-level JSON object with no duplicate keys at any level and no trailing
// tokens, exact integer schemaVersion 1, required non-null sessions array,
// strict 1-to-1 bijection between sessionId and nativeSessionId, valid state,
// and valid required ISO-8601 updatedAt timestamp.
func parseOwnershipDocument(raw []byte) (*persistedOwnershipFile, error) {
	if err := validateNoDuplicateJSONKeys(raw); err != nil {
		return nil, err
	}
	trimmedTop := bytes.TrimSpace(raw)
	if len(trimmedTop) == 0 || trimmedTop[0] != '{' {
		return nil, fmt.Errorf("parse ownership file: root must be a JSON object")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmedTop, &top); err != nil {
		return nil, fmt.Errorf("parse ownership file: %w", err)
	}

	schemaRaw, hasSchema := top["schemaVersion"]
	if !hasSchema {
		return nil, fmt.Errorf("parse ownership file: missing required schemaVersion")
	}
	trimmedSchema := bytes.TrimSpace(schemaRaw)
	if len(trimmedSchema) == 0 || trimmedSchema[0] == '"' || bytes.Equal(trimmedSchema, []byte("null")) {
		return nil, fmt.Errorf("parse ownership file: invalid schemaVersion")
	}
	var schemaNum json.Number
	sDec := json.NewDecoder(bytes.NewReader(trimmedSchema))
	sDec.UseNumber()
	if err := sDec.Decode(&schemaNum); err != nil {
		return nil, fmt.Errorf("parse ownership file: invalid schemaVersion: %w", err)
	}
	schemaInt, err := schemaNum.Int64()
	if err != nil {
		return nil, fmt.Errorf("parse ownership file: schemaVersion must be an integer: %w", err)
	}
	if schemaInt != 1 {
		return nil, fmt.Errorf("unsupported ownership schemaVersion %d", schemaInt)
	}

	sessionsRaw, hasSessions := top["sessions"]
	if !hasSessions {
		return nil, fmt.Errorf("parse ownership file: missing required sessions array")
	}
	trimmedSessions := bytes.TrimSpace(sessionsRaw)
	if len(trimmedSessions) == 0 || trimmedSessions[0] != '[' {
		return nil, fmt.Errorf("parse ownership file: sessions must be a JSON array")
	}
	var elemRaws []json.RawMessage
	if err := json.Unmarshal(trimmedSessions, &elemRaws); err != nil {
		return nil, fmt.Errorf("parse ownership file: invalid sessions array: %w", err)
	}
	if len(elemRaws) > maxPersistedSessions {
		return nil, fmt.Errorf("parse ownership file: sessions count %d exceeds maximum %d", len(elemRaws), maxPersistedSessions)
	}

	parseReqStr := func(fields map[string]json.RawMessage, key string) (string, error) {
		v, ok := fields[key]
		if !ok {
			return "", fmt.Errorf("missing required %s", key)
		}
		tv := bytes.TrimSpace(v)
		if len(tv) == 0 || tv[0] != '"' {
			return "", fmt.Errorf("%s must be a JSON string", key)
		}
		var out string
		if err := json.Unmarshal(tv, &out); err != nil {
			return "", fmt.Errorf("invalid %s: %w", key, err)
		}
		if strings.TrimSpace(out) == "" {
			return "", fmt.Errorf("%s must be non-empty", key)
		}
		return out, nil
	}
	parseOptStr := func(fields map[string]json.RawMessage, key string) (string, error) {
		v, ok := fields[key]
		if !ok {
			return "", nil
		}
		tv := bytes.TrimSpace(v)
		if len(tv) == 0 || tv[0] != '"' {
			return "", fmt.Errorf("%s must be a JSON string", key)
		}
		var out string
		if err := json.Unmarshal(tv, &out); err != nil {
			return "", fmt.Errorf("invalid %s: %w", key, err)
		}
		return out, nil
	}

	seenSessions := make(map[string]int, len(elemRaws))
	seenNatives := make(map[string]int, len(elemRaws))
	entries := make([]persistedSessionEntry, 0, len(elemRaws))
	for i, eraw := range elemRaws {
		te := bytes.TrimSpace(eraw)
		if len(te) == 0 || te[0] != '{' {
			return nil, fmt.Errorf("parse ownership file: sessions[%d] must be a JSON object", i)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(te, &fields); err != nil {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
		}
		sid, err := parseReqStr(fields, "sessionId")
		if err != nil {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
		}
		nid, err := parseReqStr(fields, "nativeSessionId")
		if err != nil {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
		}
		if prevIdx, dup := seenSessions[sid]; dup {
			return nil, fmt.Errorf("parse ownership file: duplicate sessionId %q at sessions[%d] (first at sessions[%d])", sid, i, prevIdx)
		}
		if prevIdx, dup := seenNatives[nid]; dup {
			return nil, fmt.Errorf("parse ownership file: duplicate nativeSessionId %q at sessions[%d] (first at sessions[%d])", nid, i, prevIdx)
		}
		seenSessions[sid] = i
		seenNatives[nid] = i

		rk, err := parseOptStr(fields, "runtimeKey")
		if err != nil {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
		}
		upd, err := parseReqStr(fields, "updatedAt")
		if err != nil {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
		}
		if !isValidISO8601Timestamp(upd) {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: invalid updatedAt timestamp %q", i, upd)
		}
		if _, hasCreated := fields["createdAt"]; hasCreated {
			cr, err := parseReqStr(fields, "createdAt")
			if err != nil {
				return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
			}
			if !isValidISO8601Timestamp(cr) {
				return nil, fmt.Errorf("parse ownership file: sessions[%d]: invalid createdAt timestamp %q", i, cr)
			}
		}
		stStr, err := parseOptStr(fields, "state")
		if err != nil {
			return nil, fmt.Errorf("parse ownership file: sessions[%d]: %w", i, err)
		}
		var st OwnershipState
		if _, hasState := fields["state"]; hasState {
			st = OwnershipState(stStr)
			if !isValidOwnershipState(st) {
				return nil, fmt.Errorf("parse ownership file: sessions[%d]: invalid state %q", i, stStr)
			}
		} else {
			st = StateQuarantined
		}
		entries = append(entries, persistedSessionEntry{
			SessionID:       sid,
			NativeSessionID: nid,
			RuntimeKey:      rk,
			State:           st,
			UpdatedAt:       upd,
		})
	}
	return &persistedOwnershipFile{
		SchemaVersion: 1,
		Sessions:      entries,
	}, nil
}

func (r *SessionRegistry) load() {
	_ = r.loadFromDiskLocked(false)
}

func (r *SessionRegistry) loadFromDiskLocked(merge bool) error {
	r.lastLoadErr = nil
	r.loadSucceeded = false
	fp := r.filePath()
	if fp == "" {
		r.loadSucceeded = true
		return nil
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		if !os.IsNotExist(err) {
			r.lastLoadErr = fmt.Errorf("read ownership file: %w", err)
			return r.lastLoadErr
		}
		r.loadSucceeded = true
		return nil
	}
	doc, err := parseOwnershipDocument(raw)
	if err != nil {
		r.lastLoadErr = err
		return r.lastLoadErr
	}
	toLoad := doc.Sessions

	// When reconciling/merging against an existing in-memory registry, validate
	// strict 1-to-1 bijection across ALL entries BEFORE mutating r so a merge
	// conflict fails closed cleanly instead of silently dropping records.
	if merge {
		for _, entry := range toLoad {
			if existing := r.sessions[entry.SessionID]; existing != nil {
				if existing.NativeSessionID != entry.NativeSessionID {
					r.lastLoadErr = fmt.Errorf("ownership merge conflict: sessionId %q maps to %q in memory and %q on disk",
						entry.SessionID, existing.NativeSessionID, entry.NativeSessionID)
					return r.lastLoadErr
				}
			}
			if owner, owned := r.byNative[entry.NativeSessionID]; owned && owner != entry.SessionID {
				r.lastLoadErr = fmt.Errorf("ownership merge conflict: nativeSessionId %q owned by %q in memory and %q on disk",
					entry.NativeSessionID, owner, entry.SessionID)
				return r.lastLoadErr
			}
		}
	}

	var mergedOrder []string
	for _, entry := range toLoad {
		state := entry.State
		if state == StateRunningOwned || state == StateAttaching {
			state = StateQuarantined
		}
		if merge {
			if _, exists := r.sessions[entry.SessionID]; exists {
				// Identical binding already present in memory; keep live state.
				continue
			}
		}
		rec := &SessionRecord{
			SessionID:       entry.SessionID,
			StreamID:        "stale-" + entry.SessionID,
			NativeSessionID: entry.NativeSessionID,
			RuntimeKey:      entry.RuntimeKey,
			State:           state,
			SessionConfig:   proxysdk.ConfigMap{},
			CreatedAt:       entry.UpdatedAt,
			UpdatedAt:       entry.UpdatedAt,
		}
		r.sessions[entry.SessionID] = rec
		if merge {
			mergedOrder = append(mergedOrder, entry.SessionID)
		} else {
			r.order = append(r.order, entry.SessionID)
		}
		r.byNative[entry.NativeSessionID] = entry.SessionID
	}
	if merge && len(mergedOrder) > 0 {
		r.order = append(mergedOrder, r.order...)
	}
	r.loadSucceeded = true
	return nil
}

// reconcileFromDiskUnderGuardLocked attempts to reload and merge valid on-disk
// ownership entries after an earlier failed load, applying any pending detaches.
// Callers must hold r.mu (and r.guard.mu when r.guard != nil).
func (r *SessionRegistry) reconcileFromDiskUnderGuardLocked() (bool, error) {
	if r.loadSucceeded {
		return false, nil
	}
	if err := r.loadFromDiskLocked(true); err != nil {
		return false, err
	}
	cleaned := false
	if r.guard != nil && len(r.guard.pendingDetaches) > 0 {
		cleaned = r.applyPendingDetachesLocked(r.guard.pendingDetaches)
	}
	return cleaned, nil
}

// ensureLoadedLocked ensures r has a verified disk baseline before reading or
// mutating ownership state. Caller must hold r.mu (and MUST NOT hold guard.mu).
func (r *SessionRegistry) ensureLoadedLocked() error {
	if r.loadSucceeded {
		return nil
	}
	if r.guard != nil {
		r.guard.mu.Lock()
		defer r.guard.mu.Unlock()
		if r.guard.claimedGen != r.guardGen {
			// Stale generation: do not reconcile or touch shared pendingDetaches.
			if r.lastLoadErr != nil {
				return r.lastLoadErr
			}
			return fmt.Errorf("stale ownership generation cannot reconcile")
		}
		cleaned, err := r.reconcileFromDiskUnderGuardLocked()
		if err != nil {
			return err
		}
		if cleaned {
			_ = r.persistUnderGuardLocked()
		} else if r.guard.activeRegistry == r && r.guard.activeGen == r.guard.claimedGen {
			// Verified readable disk state has no matching pendingDetaches left.
			r.guard.pendingDetaches = nil
		}
		return nil
	}
	_, err := r.reconcileFromDiskUnderGuardLocked()
	return err
}

func (r *SessionRegistry) persistLocked() error {
	_, err := r.persistLockedWithPendingOnFail(nil)
	return err
}

// persistLockedWithPendingOnFail persists atomically under guard.mu. If
// pending != nil and either a newer generation has claimed ownership or disk
// persistence fails, pending is registered atomically under the SAME guard.mu
// critical section so no generation handoff can interleave between failure and
// pending-detach registration.
func (r *SessionRegistry) persistLockedWithPendingOnFail(pending *pendingQuarantinedDetach) (bool, error) {
	fp := r.filePath()
	if fp == "" {
		r.lastPersistErr = nil
		return false, nil
	}
	if r.guard != nil {
		r.guard.mu.Lock()
		defer r.guard.mu.Unlock()
		if r.guard.claimedGen != r.guardGen {
			// A newer runtime generation has claimed ownership of this workspace's
			// ownership file; never overwrite it with stale state, and register
			// any pending cleanup atomically under guard.mu.
			if pending != nil {
				r.guard.addPendingDetachLocked(pending.sessionID, pending.nativeSessionID)
			}
			r.lastPersistErr = nil
			return true, nil
		}
		err := r.persistUnderGuardLocked()
		if err != nil && pending != nil {
			r.guard.addPendingDetachLocked(pending.sessionID, pending.nativeSessionID)
		}
		return false, err
	}
	return false, r.persistUnderGuardLocked()
}

// persistUnderGuardLocked writes zcode-ownership.json atomically. Callers must
// hold r.mu (and r.guard.mu when r.guard != nil, with r.guard.claimedGen == r.guardGen).
// A failed-load registry (loadSucceeded == false) is NEVER allowed to overwrite
// disk blindly: it must first reconcile a valid readable disk baseline (or
// os.ErrNotExist) and fails closed if disk remains unreadable/malformed.
func (r *SessionRegistry) persistUnderGuardLocked() error {
	fp := r.filePath()
	if fp == "" {
		r.lastPersistErr = nil
		return nil
	}
	if !r.loadSucceeded {
		if _, err := r.reconcileFromDiskUnderGuardLocked(); err != nil {
			r.lastPersistErr = fmt.Errorf("refusing to overwrite ownership file after failed load: %w", err)
			return r.lastPersistErr
		}
	}
	// Reconcile any pending quarantined detaches onto r.sessions BEFORE
	// serializing to disk so a newly installed registry can never write a
	// stale quarantined entry back to disk and then clear pendingDetaches.
	if r.guard != nil && len(r.guard.pendingDetaches) > 0 {
		r.applyPendingDetachesLocked(r.guard.pendingDetaches)
	}
	dir := filepath.Dir(fp)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.lastPersistErr = fmt.Errorf("mkdir ownership dir: %w", err)
		return r.lastPersistErr
	}
	entries := make([]persistedSessionEntry, 0, len(r.order))
	for _, sid := range r.order {
		// Never restore an isolated attachment into a normal workspace runtime.
		if rec := r.sessions[sid]; rec != nil && rec.ToolProfile != proxysdk.HostOnly {
			upd := rec.UpdatedAt
			if !isValidISO8601Timestamp(upd) {
				upd = NowISO()
				rec.UpdatedAt = upd
			}
			entries = append(entries, persistedSessionEntry{
				SessionID:       rec.SessionID,
				NativeSessionID: rec.NativeSessionID,
				RuntimeKey:      rec.RuntimeKey,
				State:           rec.State,
				UpdatedAt:       upd,
			})
		}
	}
	if len(entries) > maxPersistedSessions {
		entries = entries[len(entries)-maxPersistedSessions:]
	}
	raw, err := proxysdk.MarshalCompactJSON(persistedOwnershipFile{
		SchemaVersion: 1,
		Sessions:      entries,
	})
	if err != nil {
		r.lastPersistErr = fmt.Errorf("marshal ownership state: %w", err)
		return r.lastPersistErr
	}

	tmp := filepath.Join(dir, fmt.Sprintf(".zcode-ownership.%s.tmp", RandomID()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		r.lastPersistErr = fmt.Errorf("create exclusive ownership temp file: %w", err)
		return r.lastPersistErr
	}
	cleanupTmp := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanupTmp()
		r.lastPersistErr = fmt.Errorf("chmod ownership temp file: %w", err)
		return r.lastPersistErr
	}
	if _, err := f.Write(raw); err != nil {
		cleanupTmp()
		r.lastPersistErr = fmt.Errorf("write ownership temp file: %w", err)
		return r.lastPersistErr
	}
	if err := f.Sync(); err != nil {
		cleanupTmp()
		r.lastPersistErr = fmt.Errorf("sync ownership temp file: %w", err)
		return r.lastPersistErr
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		r.lastPersistErr = fmt.Errorf("close ownership temp file: %w", err)
		return r.lastPersistErr
	}
	info, err := os.Stat(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		r.lastPersistErr = fmt.Errorf("stat ownership temp file: %w", err)
		return r.lastPersistErr
	}
	if info.Mode().Perm() != 0o600 {
		_ = os.Remove(tmp)
		r.lastPersistErr = fmt.Errorf("ownership temp file permissions %o != 0600", info.Mode().Perm())
		return r.lastPersistErr
	}
	if err := os.Rename(tmp, fp); err != nil {
		_ = os.Remove(tmp)
		r.lastPersistErr = fmt.Errorf("rename ownership file: %w", err)
		return r.lastPersistErr
	}
	r.lastPersistErr = nil
	if r.guard != nil && r.loadSucceeded && r.guard.activeRegistry == r && r.guard.activeGen == r.guard.claimedGen {
		r.guard.pendingDetaches = nil
	}
	return nil
}

func (r *SessionRegistry) touchLocked(rec *SessionRecord) error {
	rec.UpdatedAt = NowISO()
	return r.persistLocked()
}

func (r *SessionRegistry) notifyPersistErr(err error, cb func(error)) {
	if err != nil && cb != nil {
		cb(err)
	}
}

// Get returns a cloned snapshot of a session record if present.
func (r *SessionRegistry) Get(sessionID string) *SessionRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.loadSucceeded {
		_ = r.ensureLoadedLocked()
	}
	return r.sessions[sessionID].Clone()
}

// RequireSession returns a cloned snapshot of the session or SESSION_NOT_FOUND.
func (r *SessionRegistry) RequireSession(sessionID string) (*SessionRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.loadSucceeded {
		_ = r.ensureLoadedLocked()
	}
	rec := r.sessions[sessionID]
	if rec == nil {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	return rec.Clone(), nil
}

// RequireStream validates session existence and current streamId and returns a snapshot.
func (r *SessionRegistry) RequireStream(sessionID, streamID string) (*SessionRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.loadSucceeded {
		_ = r.ensureLoadedLocked()
	}
	rec := r.sessions[sessionID]
	if rec == nil {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	if rec.StreamID != streamID {
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionStale),
			Message:    fmt.Sprintf("Stream %s is no longer active.", streamID),
		}
	}
	return rec.Clone(), nil
}

// ByNativeSession finds a cloned snapshot of the owner record for nativeSessionID.
func (r *SessionRegistry) ByNativeSession(nativeSessionID string) *SessionRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.loadSucceeded {
		_ = r.ensureLoadedLocked()
	}
	sid := r.byNative[nativeSessionID]
	if sid == "" {
		return nil
	}
	return r.sessions[sid].Clone()
}

// ActiveRecords returns cloned snapshots of all records currently executing a turn.
func (r *SessionRegistry) ActiveRecords() []*SessionRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*SessionRecord
	for _, sid := range r.order {
		if rec := r.sessions[sid]; rec != nil && rec.ActiveTurnID != "" {
			out = append(out, rec.Clone())
		}
	}
	return out
}

// Records returns cloned snapshots of all tracked records in insertion order.
func (r *SessionRegistry) Records() []*SessionRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.loadSucceeded {
		_ = r.ensureLoadedLocked()
	}
	out := make([]*SessionRecord, 0, len(r.order))
	for _, sid := range r.order {
		if rec := r.sessions[sid]; rec != nil {
			out = append(out, rec.Clone())
		}
	}
	return out
}

// BeginAttach claims an exclusive attach slot for nativeSessionID.
func (r *SessionRegistry) BeginAttach(sessionID, nativeSessionID, runtimeKey string) (*SessionRecord, error) {
	return r.beginAttach(sessionID, nativeSessionID, runtimeKey, "")
}

func (r *SessionRegistry) beginAttach(sessionID, nativeSessionID, runtimeKey string, profile proxysdk.ToolProfile) (*SessionRecord, error) {
	r.mu.Lock()
	if !r.loadSucceeded {
		if err := r.ensureLoadedLocked(); err != nil {
			perr := fmt.Errorf("refusing to overwrite ownership file after failed load: %w", err)
			r.lastPersistErr = perr
			cb := r.onPersistError
			r.mu.Unlock()
			r.notifyPersistErr(perr, cb)
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeError),
				Message:    fmt.Sprintf("Failed to load ZCode session ownership: %v", err),
			}
		}
	}
	if owner, ok := r.byNative[nativeSessionID]; ok && owner != sessionID {
		r.mu.Unlock()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionBusy),
			Message:    "Native session is already owned by another Gian session.",
		}
	}
	existing := r.sessions[sessionID]
	if existing != nil && (existing.NativeSessionID != nativeSessionID || existing.ToolProfile != profile) {
		r.mu.Unlock()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainConflict),
			Message:    "Session id was reused for a different native session.",
		}
	}
	now := NowISO()
	rec := existing
	created := false
	prevState := OwnershipState("")
	prevUpdated := ""
	if rec == nil {
		created = true
		rec = &SessionRecord{
			ToolProfile:     profile,
			SessionID:       sessionID,
			StreamID:        "stream-" + RandomID(),
			NativeSessionID: nativeSessionID,
			RuntimeKey:      runtimeKey,
			State:           StateAttaching,
			SessionConfig:   proxysdk.ConfigMap{},
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		r.sessions[sessionID] = rec
		r.order = append(r.order, sessionID)
	} else {
		prevState = rec.State
		prevUpdated = rec.UpdatedAt
	}
	rec.State = StateAttaching
	r.byNative[nativeSessionID] = sessionID
	perr := r.touchLocked(rec)
	cb := r.onPersistError
	if perr != nil {
		if created {
			delete(r.sessions, sessionID)
			r.removeOrderLocked(sessionID)
			if r.byNative[nativeSessionID] == sessionID {
				delete(r.byNative, nativeSessionID)
			}
		} else {
			rec.State = prevState
			rec.UpdatedAt = prevUpdated
		}
		r.mu.Unlock()
		r.notifyPersistErr(perr, cb)
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("Failed to persist ZCode session ownership: %v", perr),
		}
	}
	snap := rec.Clone()
	r.cond.Broadcast()
	r.mu.Unlock()
	return snap, nil
}

// SetHostMCPServers updates the persisted/runtime Host MCP server list for sessionID.
func (r *SessionRegistry) SetHostMCPServers(sessionID string, servers []map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec := r.sessions[sessionID]; rec != nil {
		rec.HostMCPServers = cloneMapSlice(servers)
	}
}

// SetConfirmedSettings updates the last confirmed native turn settings for sessionID.
func (r *SessionRegistry) SetConfirmedSettings(sessionID string, settings ConfirmedNativeSettings) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec := r.sessions[sessionID]; rec != nil {
		rec.ConfirmedNativeSettings = settings.Clone()
	}
}

// SetRuntimeKey updates the runtime key on an existing session record.
func (r *SessionRegistry) SetRuntimeKey(sessionID, runtimeKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec := r.sessions[sessionID]; rec != nil {
		rec.RuntimeKey = runtimeKey
	}
}

// MarkOwned transitions a session to idle-owned (or running-owned if active).
func (r *SessionRegistry) MarkOwned(rec *SessionRecord) {
	if rec == nil {
		return
	}
	r.mu.Lock()
	cur := r.sessions[rec.SessionID]
	if cur == nil {
		r.mu.Unlock()
		return
	}
	cur.ReplayHistory = rec.ReplayHistory
	if cur.ActiveTurnID != "" {
		cur.State = StateRunningOwned
	} else {
		cur.State = StateIdleOwned
	}
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// MarkRunning marks a session as running a Gian turn.
func (r *SessionRegistry) MarkRunning(rec *SessionRecord, turnID, nativeTurnID string) {
	if rec == nil {
		return
	}
	r.mu.Lock()
	cur := r.sessions[rec.SessionID]
	if cur == nil {
		r.mu.Unlock()
		return
	}
	cur.ActiveTurnID = turnID
	cur.ActiveNativeTurnID = nativeTurnID
	cur.State = StateRunningOwned
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// MarkWaitingInteraction marks a running session as awaiting interaction.
func (r *SessionRegistry) MarkWaitingInteraction(rec *SessionRecord) {
	if rec == nil {
		return
	}
	r.mu.Lock()
	cur := r.sessions[rec.SessionID]
	if cur == nil {
		r.mu.Unlock()
		return
	}
	if cur.State == StateRunningOwned {
		cur.State = StateWaitingInteraction
	}
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// ResumeFromWaitingInteraction atomically transitions a waiting-interaction
// session back to running-owned without clobbering active native turn state.
func (r *SessionRegistry) ResumeFromWaitingInteraction(sessionID, fallbackTurnID string) {
	r.mu.Lock()
	cur := r.sessions[sessionID]
	if cur == nil || cur.State != StateWaitingInteraction {
		r.mu.Unlock()
		return
	}
	if cur.ActiveTurnID == "" {
		cur.ActiveTurnID = fallbackTurnID
	}
	cur.State = StateRunningOwned
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// MarkIdle clears active turn state and marks the session idle-owned.
func (r *SessionRegistry) MarkIdle(rec *SessionRecord) {
	if rec == nil {
		return
	}
	r.mu.Lock()
	cur := r.sessions[rec.SessionID]
	if cur == nil {
		r.mu.Unlock()
		return
	}
	cur.ActiveTurnID = ""
	cur.ActiveNativeTurnID = ""
	cur.State = StateIdleOwned
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// SetTerminalFinalizingIfActive marks sessionID as finalizing its terminal
// notification ONLY while sessionID is still actively running gianTurnID (i.e.,
// OnTerminal has not already transitioned it to idle or quarantined it). This
// works identically for both direct and buffered-drain emissions without risking
// a hang when OnTerminal runs before drainHoldLocked.
func (r *SessionRegistry) SetTerminalFinalizingIfActive(sessionID, gianTurnID string) {
	r.mu.Lock()
	if cur := r.sessions[sessionID]; cur != nil &&
		cur.State != StateIdleOwned &&
		cur.State != StateQuarantined &&
		cur.ActiveTurnID != "" &&
		(gianTurnID == "" || cur.ActiveTurnID == gianTurnID) {
		cur.TerminalFinalizing = true
	}
	r.mu.Unlock()
}

// ClearAllTerminalFinalizing clears TerminalFinalizing across all records and
// wakes all waiters (used on shutdown/teardown to guarantee hang-free exit).
func (r *SessionRegistry) ClearAllTerminalFinalizing() {
	r.mu.Lock()
	for _, cur := range r.sessions {
		if cur != nil {
			cur.TerminalFinalizing = false
		}
	}
	r.cond.Broadcast()
	r.mu.Unlock()
}

// WaitIfTerminalFinalizing waits while sessionID's terminal notification is
// finishing wire emission + idle transition, eliminating spurious SESSION_BUSY
// when the Host reacts immediately upon reading turn.completed / turn.failed.
func (r *SessionRegistry) WaitIfTerminalFinalizing(sessionID string) {
	r.mu.Lock()
	for {
		cur := r.sessions[sessionID]
		if cur == nil || !cur.TerminalFinalizing {
			break
		}
		r.cond.Wait()
	}
	r.mu.Unlock()
}

// MarkIdleIfActive transitions an active non-quarantined session to idle-owned
// and clears TerminalFinalizing, waking any waiters.
func (r *SessionRegistry) MarkIdleIfActive(sessionID string) {
	r.mu.Lock()
	cur := r.sessions[sessionID]
	if cur == nil {
		r.cond.Broadcast()
		r.mu.Unlock()
		return
	}
	wasFinalizing := cur.TerminalFinalizing
	cur.TerminalFinalizing = false
	if cur.ActiveTurnID == "" || cur.State == StateQuarantined {
		if wasFinalizing {
			r.cond.Broadcast()
		}
		r.mu.Unlock()
		return
	}
	cur.ActiveTurnID = ""
	cur.ActiveNativeTurnID = ""
	cur.State = StateIdleOwned
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.cond.Broadcast()
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// Detach removes an idle session mapping without calling inner close.
func (r *SessionRegistry) Detach(sessionID, streamID string) (*SessionRecord, error) {
	r.mu.Lock()
	rec := r.sessions[sessionID]
	if rec == nil {
		r.mu.Unlock()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionNotFound),
			Message:    fmt.Sprintf("Session %s is not attached.", sessionID),
		}
	}
	if rec.StreamID != streamID {
		r.mu.Unlock()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionStale),
			Message:    fmt.Sprintf("Stream %s is no longer active.", streamID),
		}
	}
	if rec.State == StateRunningOwned || rec.State == StateWaitingInteraction {
		r.mu.Unlock()
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainSessionBusy),
			Message:    "Cannot detach while a turn is active.",
		}
	}
	snap := rec.Clone()
	delete(r.sessions, sessionID)
	origIdx := r.removeOrderLocked(sessionID)
	if r.byNative[rec.NativeSessionID] == sessionID {
		delete(r.byNative, rec.NativeSessionID)
	}
	perr := r.persistLocked()
	cb := r.onPersistError
	if perr != nil {
		r.sessions[sessionID] = rec
		r.insertOrderLocked(origIdx, sessionID)
		r.byNative[rec.NativeSessionID] = sessionID
		r.mu.Unlock()
		r.notifyPersistErr(perr, cb)
		return nil, &ServiceError{
			DomainCode: string(proxysdk.DomainRuntimeError),
			Message:    fmt.Sprintf("Failed to persist ZCode session detach: %v", perr),
		}
	}
	r.cond.Broadcast()
	r.mu.Unlock()
	return snap, nil
}

// DetachForce rolls back a failed attach regardless of state.
func (r *SessionRegistry) DetachForce(rec *SessionRecord) {
	if rec == nil {
		return
	}
	r.mu.Lock()
	delete(r.sessions, rec.SessionID)
	r.removeOrderLocked(rec.SessionID)
	if r.byNative[rec.NativeSessionID] == rec.SessionID {
		delete(r.byNative, rec.NativeSessionID)
	}
	_, perr := r.persistLockedWithPendingOnFail(&pendingQuarantinedDetach{
		sessionID:       rec.SessionID,
		nativeSessionID: rec.NativeSessionID,
	})
	cb := r.onPersistError
	r.cond.Broadcast()
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
	if r.guard != nil {
		r.guard.recordOrDetachQuarantined(r, rec.SessionID, rec.NativeSessionID)
	}
}

// DetachIfStream atomically detaches sessionID ONLY if the currently stored
// record matches streamID, ensuring a newer replacement stream is never touched.
func (r *SessionRegistry) DetachIfStream(sessionID, streamID string) *SessionRecord {
	return r.detachIfStream(sessionID, streamID, true)
}

// DetachIfStreamNoPersist detaches sessionID in memory only if streamID matches,
// without rewriting sessions.json on disk (used when a dead evicted runtime
// cleans up after a replacement runtime has already taken over the workspace dir).
func (r *SessionRegistry) DetachIfStreamNoPersist(sessionID, streamID string) *SessionRecord {
	return r.detachIfStream(sessionID, streamID, false)
}

func (r *SessionRegistry) detachIfStream(sessionID, streamID string, persist bool) *SessionRecord {
	if sessionID == "" || streamID == "" {
		return nil
	}
	r.mu.Lock()
	cur := r.sessions[sessionID]
	if cur == nil || cur.StreamID != streamID {
		r.mu.Unlock()
		return nil
	}
	snap := cur.Clone()
	delete(r.sessions, sessionID)
	r.removeOrderLocked(sessionID)
	if r.byNative[cur.NativeSessionID] == sessionID {
		delete(r.byNative, cur.NativeSessionID)
	}
	var perr error
	var cb func(error)
	if persist {
		_, perr = r.persistLockedWithPendingOnFail(&pendingQuarantinedDetach{
			sessionID:       sessionID,
			nativeSessionID: snap.NativeSessionID,
		})
		cb = r.onPersistError
	}
	r.cond.Broadcast()
	r.mu.Unlock()
	if persist {
		r.notifyPersistErr(perr, cb)
	}
	return snap
}

// DetachQuarantinedByNative atomically removes a lingering quarantined or
// stale disk-loaded entry matching (sessionID, nativeSessionID) and persists
// the cleaned registry.
func (r *SessionRegistry) DetachQuarantinedByNative(sessionID, nativeSessionID string) *SessionRecord {
	snap, _ := r.detachQuarantinedByNative(sessionID, nativeSessionID)
	return snap
}

func (r *SessionRegistry) detachQuarantinedByNativeChecked(sessionID, nativeSessionID string) bool {
	_, skippedStale := r.detachQuarantinedByNative(sessionID, nativeSessionID)
	return skippedStale
}

func (r *SessionRegistry) detachQuarantinedByNative(sessionID, nativeSessionID string) (*SessionRecord, bool) {
	if sessionID == "" {
		return nil, false
	}
	r.mu.Lock()
	cur := r.sessions[sessionID]
	if cur == nil {
		r.mu.Unlock()
		return nil, false
	}
	isStaleLoaded := cur.State == StateQuarantined || strings.HasPrefix(cur.StreamID, "stale-")
	if !isStaleLoaded || (nativeSessionID != "" && cur.NativeSessionID != nativeSessionID) {
		r.mu.Unlock()
		return nil, false
	}
	snap := cur.Clone()
	delete(r.sessions, sessionID)
	r.removeOrderLocked(sessionID)
	if r.byNative[cur.NativeSessionID] == sessionID {
		delete(r.byNative, cur.NativeSessionID)
	}
	skippedStale, perr := r.persistLockedWithPendingOnFail(&pendingQuarantinedDetach{
		sessionID:       sessionID,
		nativeSessionID: snap.NativeSessionID,
	})
	cb := r.onPersistError
	r.cond.Broadcast()
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
	return snap, skippedStale
}

// Quarantine marks a session stale after crash/exit.
func (r *SessionRegistry) Quarantine(rec *SessionRecord) {
	if rec == nil {
		return
	}
	r.mu.Lock()
	cur := r.sessions[rec.SessionID]
	if cur == nil {
		r.mu.Unlock()
		return
	}
	cur.State = StateQuarantined
	cur.ActiveTurnID = ""
	cur.ActiveNativeTurnID = ""
	cur.TerminalFinalizing = false
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.cond.Broadcast()
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
}

// NewStreamID rotates a session's streamId.
func (r *SessionRegistry) NewStreamID(rec *SessionRecord) string {
	if rec == nil {
		return ""
	}
	r.mu.Lock()
	cur := r.sessions[rec.SessionID]
	if cur == nil {
		r.mu.Unlock()
		return ""
	}
	cur.StreamID = "stream-" + RandomID()
	newID := cur.StreamID
	perr := r.touchLocked(cur)
	cb := r.onPersistError
	r.mu.Unlock()
	r.notifyPersistErr(perr, cb)
	rec.StreamID = newID
	return newID
}

func (r *SessionRegistry) removeOrderLocked(sessionID string) int {
	for i, sid := range r.order {
		if sid == sessionID {
			r.order = append(r.order[:i], r.order[i+1:]...)
			return i
		}
	}
	return -1
}

func (r *SessionRegistry) insertOrderLocked(idx int, sessionID string) {
	if idx < 0 || idx >= len(r.order) {
		r.order = append(r.order, sessionID)
		return
	}
	r.order = append(r.order, "")
	copy(r.order[idx+1:], r.order[idx:])
	r.order[idx] = sessionID
}

// RandomID returns a 24-character URL-safe random token.
func RandomID() string {
	var b [18]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// NowISO returns an RFC3339 millisecond UTC timestamp.
func NowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// TurnLedger tracks per-stream turn idempotency and conflict detection.
type TurnLedger struct {
	mu      sync.Mutex
	entries map[string]*turnLedgerEntry
}

type turnLedgerEntry struct {
	turnID      string
	fingerprint string
	accepted    bool
}

// NewTurnLedger creates a TurnLedger.
func NewTurnLedger() *TurnLedger {
	return &TurnLedger{entries: make(map[string]*turnLedgerEntry)}
}

// FingerprintTurn hashes input and config deterministically.
func FingerprintTurn(input any, config any) string {
	raw, _ := proxysdk.MarshalCompactJSON(map[string]any{"input": input, "config": config})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func turnLedgerKey(sessionID, streamID, turnID string) string {
	return sessionID + "\x00" + streamID + "\x00" + turnID
}

// Observe returns "new", "duplicate", or CONFLICT error if reused with different params.
func (l *TurnLedger) Observe(sessionID, streamID, turnID, fp string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := turnLedgerKey(sessionID, streamID, turnID)
	if existing, ok := l.entries[key]; ok {
		if existing.fingerprint != fp {
			return "", &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    fmt.Sprintf("Turn %s was reused with different input.", turnID),
			}
		}
		return "duplicate", nil
	}
	l.entries[key] = &turnLedgerEntry{turnID: turnID, fingerprint: fp}
	return "new", nil
}

// MarkAccepted records that the turn was accepted by ZCode.
func (l *TurnLedger) MarkAccepted(sessionID, streamID, turnID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.entries[turnLedgerKey(sessionID, streamID, turnID)]; e != nil {
		e.accepted = true
	}
}

// Forget removes a turn entry so a corrected retry can proceed.
func (l *TurnLedger) Forget(sessionID, streamID, turnID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, turnLedgerKey(sessionID, streamID, turnID))
}

// ForgetStream drops all entries for one attach generation.
func (l *TurnLedger) ForgetStream(sessionID, streamID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	prefix := sessionID + "\x00" + streamID + "\x00"
	for k := range l.entries {
		if strings.HasPrefix(k, prefix) {
			delete(l.entries, k)
		}
	}
}

type interactionResponseEntry struct {
	fingerprint string
	committed   bool
	done        chan struct{}
	result      proxysdk.InteractionRespondResult
	err         error
}

// InteractionResponseLedger tracks responseId idempotency and conflict detection,
// separating in-flight attempts from committed responses so failed validations
// or deliveries are never returned as accepted:true to concurrent retries.
type InteractionResponseLedger struct {
	mu      sync.Mutex
	entries map[string]*interactionResponseEntry
}

// NewInteractionResponseLedger creates an InteractionResponseLedger.
func NewInteractionResponseLedger() *InteractionResponseLedger {
	return &InteractionResponseLedger{entries: make(map[string]*interactionResponseEntry)}
}

// Begin claims a response key or waits on an identical in-flight attempt.
// Returns:
//   - "new" when the caller owns the attempt and must call Commit or Abort.
//   - "duplicate" when an identical attempt has already committed (with its result).
//   - "joined" when an identical in-flight attempt finished while waiting (sharing its result/error).
//   - error (CONFLICT) when the same key was used with a different fingerprint.
func (l *InteractionResponseLedger) Begin(key, fp string) (string, proxysdk.InteractionRespondResult, error) {
	l.mu.Lock()
	if existing, ok := l.entries[key]; ok {
		if existing.fingerprint != fp {
			l.mu.Unlock()
			return "", proxysdk.InteractionRespondResult{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConflict),
				Message:    "Response id was reused with different content.",
			}
		}
		if existing.committed {
			res := existing.result
			l.mu.Unlock()
			return "duplicate", res, nil
		}
		doneCh := existing.done
		l.mu.Unlock()
		<-doneCh
		return "joined", existing.result, existing.err
	}
	l.entries[key] = &interactionResponseEntry{
		fingerprint: fp,
		done:        make(chan struct{}),
	}
	l.mu.Unlock()
	return "new", proxysdk.InteractionRespondResult{}, nil
}

// Commit marks an in-flight response attempt as succeeded and wakes waiters.
func (l *InteractionResponseLedger) Commit(key string, res proxysdk.InteractionRespondResult) {
	l.mu.Lock()
	e := l.entries[key]
	if e != nil && !e.committed {
		e.committed = true
		e.result = res
		close(e.done)
	}
	l.mu.Unlock()
}

// Abort removes an in-flight failed response attempt and wakes waiters with err.
func (l *InteractionResponseLedger) Abort(key string, err error) {
	l.mu.Lock()
	e := l.entries[key]
	if e != nil && !e.committed {
		e.err = err
		delete(l.entries, key)
		close(e.done)
	}
	l.mu.Unlock()
}

// ForgetStream drops all committed entries for one session/stream generation.
func (l *InteractionResponseLedger) ForgetStream(sessionID, streamID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	prefix := sessionID + "\x00" + streamID + "\x00"
	for k, e := range l.entries {
		if strings.HasPrefix(k, prefix) && e.committed {
			delete(l.entries, k)
		}
	}
}
