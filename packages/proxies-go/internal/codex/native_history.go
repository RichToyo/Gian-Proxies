package codex

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	rolloutChunkBytes       = 64 * 1024
	rolloutMaxAncestryDepth = 32
	rolloutMaxLocations     = 4096
	rolloutMissTTL          = 5 * time.Second
	rolloutHintTTL          = 10 * time.Minute
	defaultHistoryPollEvery = time.Second
	fallbackRolloutTime     = "1970-01-01T00:00:00Z"
)

func stableReplayID(prefix string, payload any) string {
	raw, err := proxysdk.MarshalCompactJSON(payload)
	if err != nil {
		raw = []byte(fmt.Sprint(payload))
	}
	sum := sha256.Sum256(raw)
	return prefix + "-" + hex.EncodeToString(sum[:])[:24]
}

type codexRolloutFile struct {
	path        string
	id          string
	cwd         string
	displayName string
	modTime     time.Time
	size        int64
}

type rolloutLocation struct {
	path      string
	confirmed bool
	since     time.Time
}

// rolloutPathCache caches confirmed and hinted rollout JSONL paths per
// (codexHome, nativeSessionID), matching legacy commit 90b127c5.
type rolloutPathCache struct {
	mu        sync.Mutex
	locations map[string]*rolloutLocation
	order     []string
	misses    map[string]time.Time
	fullScans int64
	now       func() time.Time
}

func newRolloutPathCache() *rolloutPathCache {
	return &rolloutPathCache{
		locations: make(map[string]*rolloutLocation),
		misses:    make(map[string]time.Time),
		now:       time.Now,
	}
}

func rolloutLocationKey(codexHome, nativeSessionID string) string {
	return filepath.Clean(codexHome) + "\x00" + nativeSessionID
}

func (c *rolloutPathCache) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *rolloutPathCache) rememberLocked(key string, loc *rolloutLocation) {
	if _, exists := c.locations[key]; exists {
		for i, k := range c.order {
			if k == key {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
	}
	c.locations[key] = loc
	c.order = append(c.order, key)
	delete(c.misses, key)
	for len(c.locations) > rolloutMaxLocations && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.locations, oldest)
	}
}

// Remember records an app-server thread.path hint for a thread's rollout file.
func (c *rolloutPathCache) Remember(codexHome, nativeSessionID, path string) {
	if c == nil || strings.TrimSpace(codexHome) == "" || nativeSessionID == "" {
		return
	}
	if !filepath.IsAbs(path) || !strings.HasSuffix(path, "-"+nativeSessionID+".jsonl") {
		return
	}
	key := rolloutLocationKey(codexHome, nativeSessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.locations[key]; ok && existing.confirmed && existing.path == path {
		return
	}
	c.rememberLocked(key, &rolloutLocation{
		path:      path,
		confirmed: false,
		since:     c.nowTime(),
	})
}

// Forget drops cached location state for a thread (e.g. after archiving).
func (c *rolloutPathCache) Forget(codexHome, nativeSessionID string) {
	if c == nil || strings.TrimSpace(codexHome) == "" || nativeSessionID == "" {
		return
	}
	key := rolloutLocationKey(codexHome, nativeSessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.locations, key)
	delete(c.misses, key)
}

// FullScans returns how many full rollout-tree scans were performed.
func (c *rolloutPathCache) FullScans() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fullScans
}

func describeCodexRollout(path string) *codexRolloutFile {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	summary := describeRolloutFile(path)
	if summary == nil {
		return nil
	}
	return &codexRolloutFile{
		path:        path,
		id:          summary.summary.ID,
		cwd:         summary.summary.CWD,
		displayName: summary.summary.DisplayName,
		modTime:     info.ModTime().UTC(),
		size:        info.Size(),
	}
}

func collectRolloutPaths(codexHome string, includeArchived bool) []string {
	if strings.TrimSpace(codexHome) == "" {
		return nil
	}
	roots := []string{filepath.Join(codexHome, "sessions")}
	if includeArchived {
		roots = append(roots, filepath.Join(codexHome, "archived_sessions"))
	}
	var files []string
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > 4 {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			fullPath := filepath.Join(dir, entry.Name())
			if entry.IsDir() {
				walk(fullPath, depth+1)
				continue
			}
			name := entry.Name()
			if strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") {
				info, err := os.Stat(fullPath)
				if err == nil && info.Mode().IsRegular() {
					files = append(files, fullPath)
				}
			}
		}
	}
	for _, root := range roots {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			walk(root, 0)
		}
	}
	return files
}

// FindSession locates a thread's rollout JSONL file using the per-thread path
// cache, falling back to a full scan of sessions/ and archived_sessions/ on a
// miss (with poll-mode hint and miss-window throttling matching commit 90b127c5).
func (c *rolloutPathCache) FindSession(codexHome, nativeSessionID string, poll bool) (*codexRolloutFile, error) {
	if c == nil || strings.TrimSpace(codexHome) == "" || nativeSessionID == "" {
		return nil, nil
	}
	key := rolloutLocationKey(codexHome, nativeSessionID)
	now := c.nowTime()

	c.mu.Lock()
	var knownCopy *rolloutLocation
	if known, ok := c.locations[key]; ok {
		cp := *known
		knownCopy = &cp
	}
	c.mu.Unlock()

	if knownCopy != nil {
		_, statErr := os.Stat(knownCopy.path)
		exists := statErr == nil
		var file *codexRolloutFile
		if exists {
			file = describeCodexRollout(knownCopy.path)
		}
		if file != nil && file.id == nativeSessionID {
			if !knownCopy.confirmed {
				c.mu.Lock()
				c.rememberLocked(key, &rolloutLocation{
					path:      knownCopy.path,
					confirmed: true,
					since:     c.nowTime(),
				})
				c.mu.Unlock()
			}
			return file, nil
		}
		if poll && !knownCopy.confirmed && !exists && now.Sub(knownCopy.since) < rolloutHintTTL {
			return nil, nil
		}
		if knownCopy.confirmed || exists || now.Sub(knownCopy.since) >= rolloutHintTTL {
			c.mu.Lock()
			if cur, ok := c.locations[key]; ok && cur.path == knownCopy.path {
				delete(c.locations, key)
			}
			c.mu.Unlock()
		}
	}

	c.mu.Lock()
	missedAt, hasMiss := c.misses[key]
	if poll && hasMiss && now.Sub(missedAt) < rolloutMissTTL {
		c.mu.Unlock()
		return nil, nil
	}
	c.fullScans++
	c.mu.Unlock()

	all := collectRolloutPaths(codexHome, true)
	suffix := "-" + nativeSessionID + ".jsonl"
	var candidates []string
	for _, p := range all {
		if strings.HasSuffix(p, suffix) {
			candidates = append(candidates, p)
		}
	}
	var matches []*codexRolloutFile
	for _, cand := range candidates {
		file := describeCodexRollout(cand)
		if file != nil && file.id == nativeSessionID {
			matches = append(matches, file)
		}
	}
	if len(candidates) > 0 && len(matches) == 0 {
		return nil, errors.New("Codex native history metadata is unavailable or invalid.")
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].modTime.Equal(matches[j].modTime) {
			return matches[i].modTime.After(matches[j].modTime)
		}
		return matches[i].path < matches[j].path
	})
	if len(matches) == 0 {
		c.mu.Lock()
		c.misses[key] = c.nowTime()
		c.mu.Unlock()
		return nil, nil
	}
	found := matches[0]
	c.mu.Lock()
	c.rememberLocked(key, &rolloutLocation{
		path:      found.path,
		confirmed: true,
		since:     c.nowTime(),
	})
	c.mu.Unlock()
	return found, nil
}

type rolloutSegment struct {
	file *codexRolloutFile
	end  int64
}

type rolloutHeaderMeta struct {
	Type    string `json:"type"`
	Payload struct {
		ID          string `json:"id"`
		CWD         string `json:"cwd"`
		HistoryBase *struct {
			ThreadID      string `json:"thread_id"`
			EndByteOffset *int64 `json:"end_byte_offset"`
		} `json:"history_base"`
	} `json:"payload"`
}

func readRolloutHeader(path string) (*rolloutHeaderMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, rolloutChunkBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	chunk := buf[:n]
	nl := -1
	for i, b := range chunk {
		if b == '\n' {
			nl = i
			break
		}
	}
	if nl < 0 && n == len(buf) {
		return nil, errors.New("Codex history metadata record is too large.")
	}
	line := chunk
	if nl >= 0 {
		line = chunk[:nl]
	}
	var meta rolloutHeaderMeta
	if err := json.Unmarshal(line, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func (c *rolloutPathCache) segmentsFor(codexHome string, file *codexRolloutFile, end *int64, seen map[string]bool) ([]rolloutSegment, error) {
	if seen[file.id] || len(seen) >= rolloutMaxAncestryDepth {
		return nil, errors.New("Cyclic or excessively deep Codex history ancestry.")
	}
	seen[file.id] = true
	info, err := os.Stat(file.path)
	if err != nil {
		return nil, err
	}
	length := info.Size()
	if end != nil {
		length = *end
	}
	if length < 0 || length > info.Size() {
		return nil, errors.New("Codex history prefix is unavailable: its byte boundary is outside the file.")
	}
	if end != nil && length > 0 {
		f, err := os.Open(file.path)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 1)
		n, rerr := f.ReadAt(b, length-1)
		_ = f.Close()
		if rerr != nil || n != 1 || b[0] != '\n' {
			return nil, errors.New("Codex history prefix does not end at a record boundary.")
		}
	}
	if length == 0 {
		return nil, nil
	}
	seg := rolloutSegment{file: file, end: length}
	hdr, err := readRolloutHeader(file.path)
	if err != nil {
		return nil, err
	}
	if hdr.Payload.HistoryBase == nil {
		return []rolloutSegment{seg}, nil
	}
	base := hdr.Payload.HistoryBase
	if base.ThreadID == "" || base.EndByteOffset == nil {
		return nil, errors.New("Codex history ancestry is missing its exact prefix identity.")
	}
	parent, err := c.FindSession(codexHome, base.ThreadID, false)
	if err != nil {
		return nil, err
	}
	if parent == nil {
		return nil, errors.New("Codex inherited history is unavailable in the selected Home.")
	}
	ancestors, err := c.segmentsFor(codexHome, parent, base.EndByteOffset, seen)
	if err != nil {
		return nil, err
	}
	return append(ancestors, seg), nil
}

type rolloutMessage struct {
	id        string
	timestamp string
	text      string
}

type rolloutParsedTurn struct {
	lineID           string
	timestamp        string
	input            string
	nativeTurnID     string
	hasCompletedFlag bool
	completed        bool
	messages         []rolloutMessage
}

type rolloutTurnSnapshot struct {
	sourceTurnID string
	fingerprint  string
	events       []proxysdk.ReplayEvent
}

type rolloutSnapshot struct {
	streamID string
	turns    []rolloutTurnSnapshot
}

func (s *rolloutSnapshot) eventCount() int {
	if s == nil {
		return 0
	}
	total := 0
	for _, t := range s.turns {
		total += len(t.events)
	}
	return total
}

func parseRolloutRecordTimestamp(raw json.RawMessage) string {
	ts, err := normalizeCodexTimestamp(raw, fallbackRolloutTime)
	if err != nil || ts == "" {
		return fallbackRolloutTime
	}
	return ts
}

func buildTurnSnapshotFromRollout(sessionID, nativeSessionID, replayStreamID string, turn rolloutParsedTurn, turnIndex int) rolloutTurnSnapshot {
	sourceTurnID := turn.nativeTurnID
	if sourceTurnID == "" {
		sourceTurnID = stableReplayID("replay-turn", map[string]any{
			"nativeSessionId": nativeSessionID,
			"inputId":         turn.lineID,
			"index":           turnIndex,
		})
	}
	eventID := func(method, identity string) string {
		return stableReplayID("provider-event", map[string]any{
			"nativeSessionId": nativeSessionID,
			"sourceTurnId":    sourceTurnID,
			"method":          method,
			"identity":        identity,
		})
	}

	var events []proxysdk.ReplayEvent
	fpParts := make([]map[string]any, 0, 4+len(turn.messages))
	appendEvent := func(method, emittedAt, evID string, data any) {
		events = append(events, proxysdk.ReplayEvent{
			Method:         method,
			EventID:        evID,
			SessionID:      sessionID,
			ReplayStreamID: replayStreamID,
			SourceTurnID:   sourceTurnID,
			EmittedAt:      emittedAt,
			Data:           data,
		})
		fpParts = append(fpParts, map[string]any{
			"method":       method,
			"sourceTurnId": sourceTurnID,
			"data":         data,
		})
	}

	appendEvent(proxysdk.NotifyTurnStarted, turn.timestamp, eventID(proxysdk.NotifyTurnStarted, "lifecycle"), map[string]any{})
	appendEvent(proxysdk.NotifyInputRecorded, turn.timestamp, stableReplayID("input", turn.lineID), proxysdk.InputRecordedData{
		Input: []proxysdk.InputItem{{Type: "text", Text: turn.input}},
	})
	lastTS := turn.timestamp
	for i, msg := range turn.messages {
		lastTS = msg.timestamp
		contentID := fmt.Sprintf("text:%d", i+1)
		appendEvent(proxysdk.NotifyContentCompleted, msg.timestamp, eventID(proxysdk.NotifyContentCompleted, contentID), proxysdk.ContentCompletedData{
			ContentID: contentID,
			Kind:      "text",
			Format:    "plain",
			Content:   msg.text,
		})
	}
	if !turn.hasCompletedFlag || turn.completed {
		appendEvent(proxysdk.NotifyTurnCompleted, lastTS, eventID(proxysdk.NotifyTurnCompleted, "lifecycle"), proxysdk.TurnCompletedData{
			StopReason: "completed",
		})
	}
	fpRaw, _ := proxysdk.MarshalCompactJSON(fpParts)
	sum := sha256.Sum256(fpRaw)
	return rolloutTurnSnapshot{
		sourceTurnID: sourceTurnID,
		fingerprint:  hex.EncodeToString(sum[:]),
		events:       events,
	}
}

func (c *rolloutPathCache) readRolloutSnapshot(codexHome, sessionID, nativeSessionID string) (*rolloutSnapshot, bool, error) {
	file, err := c.FindSession(codexHome, nativeSessionID, false)
	if err != nil {
		return nil, false, err
	}
	streamID := stableReplayID("replay", map[string]any{"nativeSessionId": nativeSessionID})
	if file == nil {
		return &rolloutSnapshot{streamID: streamID}, false, nil
	}
	segs, err := c.segmentsFor(codexHome, file, nil, make(map[string]bool))
	if err != nil {
		return nil, true, err
	}

	var (
		parsedTurns []rolloutParsedTurn
		current     *rolloutParsedTurn
		lineIndex   int
	)
	finishCurrent := func() {
		if current != nil {
			parsedTurns = append(parsedTurns, *current)
			current = nil
		}
	}
	consumeLine := func(line string, hasNewline bool) error {
		idx := lineIndex
		lineIndex++
		if line == "" {
			return nil
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			if !hasNewline {
				// Partial final line without terminating newline: skip until complete.
				return nil
			}
			return fmt.Errorf("Malformed Codex history record at line %d.", idx+1)
		}
		if record == nil {
			return errors.New("Malformed Codex history record.")
		}
		recType, _ := record["type"].(string)
		payload, _ := record["payload"].(map[string]any)
		var tsRaw json.RawMessage
		if rawTS, ok := record["timestamp"]; ok {
			tsRaw, _ = json.Marshal(rawTS)
		}
		ts := parseRolloutRecordTimestamp(tsRaw)
		lineID := stableReplayID("codex-line", map[string]any{
			"nativeSessionId": nativeSessionID,
			"lineIndex":       idx,
			"line":            line,
		})

		if recType == "event_msg" && payload != nil {
			pType, _ := payload["type"].(string)
			if pType == "task_started" {
				if tid, ok := payload["turn_id"].(string); ok && tid != "" {
					finishCurrent()
					current = &rolloutParsedTurn{
						lineID:           lineID,
						timestamp:        ts,
						nativeTurnID:     tid,
						hasCompletedFlag: true,
						completed:        false,
					}
					return nil
				}
			}
			if pType == "task_complete" && current != nil && current.nativeTurnID != "" {
				if tid, ok := payload["turn_id"].(string); ok && tid == current.nativeTurnID {
					current.completed = true
				}
				return nil
			}
		}

		if recType == "response_item" && payload != nil && current != nil && current.nativeTurnID != "" {
			if pType, _ := payload["type"].(string); pType == "message" {
				meta, _ := payload["internal_chat_message_metadata_passthrough"].(map[string]any)
				if meta != nil {
					if mtid, ok := meta["turn_id"].(string); ok && mtid != "" && mtid != current.nativeTurnID {
						return nil
					}
					if role, _ := payload["role"].(string); role == "user" {
						if kinds, ok := meta["content_item_kinds"].([]any); ok && len(kinds) > 0 {
							hasUserKind := false
							for _, k := range kinds {
								if ks, ok := k.(string); ok && strings.HasPrefix(ks, "user.") {
									hasUserKind = true
									break
								}
							}
							if !hasUserKind {
								return nil
							}
						}
					}
				}
				var sb strings.Builder
				if blocks, ok := payload["content"].([]any); ok {
					for _, rawBlock := range blocks {
						if bm, ok := rawBlock.(map[string]any); ok {
							if txt, ok := bm["text"].(string); ok {
								sb.WriteString(txt)
							}
						}
					}
				}
				text := sb.String()
				role, _ := payload["role"].(string)
				if role == "user" {
					current.input += text
				} else if role == "assistant" && text != "" {
					current.messages = append(current.messages, rolloutMessage{
						id:        lineID,
						timestamp: ts,
						text:      text,
					})
				}
				return nil
			}
		}

		if recType != "event_msg" || payload == nil {
			return nil
		}
		pType, _ := payload["type"].(string)
		switch pType {
		case "user_message":
			if msg, ok := payload["message"].(string); ok {
				if current != nil && current.nativeTurnID != "" {
					current.input = msg
					return nil
				}
				finishCurrent()
				current = &rolloutParsedTurn{
					lineID:    lineID,
					timestamp: ts,
					input:     msg,
				}
			}
		case "agent_message":
			if msg, ok := payload["message"].(string); ok && current != nil {
				if current.nativeTurnID != "" && len(current.messages) > 0 {
					return nil
				}
				current.messages = append(current.messages, rolloutMessage{
					id:        lineID,
					timestamp: ts,
					text:      msg,
				})
			}
		}
		return nil
	}

	for _, seg := range segs {
		f, err := os.Open(seg.file.path)
		if err != nil {
			return nil, true, err
		}
		reader := bufio.NewReaderSize(io.LimitReader(f, seg.end), rolloutChunkBytes)
		for {
			lineBytes, rerr := reader.ReadBytes('\n')
			hasNL := len(lineBytes) > 0 && lineBytes[len(lineBytes)-1] == '\n'
			if hasNL {
				lineBytes = lineBytes[:len(lineBytes)-1]
			}
			if len(lineBytes) > 0 && lineBytes[len(lineBytes)-1] == '\r' {
				lineBytes = lineBytes[:len(lineBytes)-1]
			}
			if len(lineBytes) > proxysdk.MaxNDJSONLineBytes {
				_ = f.Close()
				return nil, true, errors.New("Codex history record exceeds the per-record read limit.")
			}
			if len(lineBytes) > 0 {
				if cerr := consumeLine(string(lineBytes), hasNL); cerr != nil {
					_ = f.Close()
					return nil, true, cerr
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				_ = f.Close()
				return nil, true, rerr
			}
		}
		_ = f.Close()
	}
	finishCurrent()

	turns := make([]rolloutTurnSnapshot, 0, len(parsedTurns))
	for i, pt := range parsedTurns {
		turns = append(turns, buildTurnSnapshotFromRollout(sessionID, nativeSessionID, streamID, pt, i))
	}
	return &rolloutSnapshot{
		streamID: streamID,
		turns:    turns,
	}, true, nil
}

// incrementalReplayTracker mirrors TS IncrementalReplayTracker: it tracks which
// turns were already observed on attach so nativeSession.history="none" skips
// pre-existing history while surfacing subsequent external rollout changes.
type incrementalReplayTracker struct {
	mu       sync.Mutex
	observed map[string]string
	included map[string]bool
	latest   *rolloutSnapshot
	streamID string
	attached bool
}

func newIncrementalReplayTracker() *incrementalReplayTracker {
	return &incrementalReplayTracker{
		observed: make(map[string]string),
		included: make(map[string]bool),
		streamID: "replay-empty",
	}
}

func (t *incrementalReplayTracker) Attach(snap *rolloutSnapshot, includeHistory bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.attached = true
	t.latest = snap
	t.observed = make(map[string]string, len(snap.turns))
	t.included = make(map[string]bool, len(snap.turns))
	for _, turn := range snap.turns {
		t.observed[turn.sourceTurnID] = turn.fingerprint
		if includeHistory {
			t.included[turn.sourceTurnID] = true
		}
	}
	t.streamID = snap.streamID
}

func (t *incrementalReplayTracker) Observe(snap *rolloutSnapshot) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.attached {
		t.attached = true
		t.latest = snap
		t.observed = make(map[string]string, len(snap.turns))
		t.included = make(map[string]bool, len(snap.turns))
		for _, turn := range snap.turns {
			t.observed[turn.sourceTurnID] = turn.fingerprint
			t.included[turn.sourceTurnID] = true
		}
		t.streamID = snap.streamID
		return len(snap.turns) > 0
	}
	next := make(map[string]string, len(snap.turns))
	order := make(map[string]int, len(snap.turns))
	for i, turn := range snap.turns {
		next[turn.sourceTurnID] = turn.fingerprint
		order[turn.sourceTurnID] = i
	}
	lastPrevious := -1
	for id := range t.included {
		if idx, ok := order[id]; ok && idx > lastPrevious {
			lastPrevious = idx
		}
	}
	changed := false
	rewritten := t.latest == nil || snap.streamID != t.latest.streamID
	for _, turn := range snap.turns {
		before, existed := t.observed[turn.sourceTurnID]
		if existed && before == turn.fingerprint {
			continue
		}
		changed = true
		if existed || order[turn.sourceTurnID] < lastPrevious {
			rewritten = true
		}
		t.included[turn.sourceTurnID] = true
	}
	for id := range t.included {
		if _, ok := next[id]; !ok {
			delete(t.included, id)
			changed = true
			rewritten = true
		}
	}
	t.latest = snap
	t.observed = next
	if rewritten {
		pairs := make([][2]string, 0, len(snap.turns))
		for _, turn := range snap.turns {
			pairs = append(pairs, [2]string{turn.sourceTurnID, turn.fingerprint})
		}
		raw, _ := proxysdk.MarshalCompactJSON(pairs)
		sum := sha256.Sum256(raw)
		t.streamID = snap.streamID + "-revision-" + hex.EncodeToString(sum[:])[:24]
	}
	return changed
}

func (t *incrementalReplayTracker) Rebase(snap *rolloutSnapshot) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.latest = snap
	t.observed = make(map[string]string, len(snap.turns))
	for _, turn := range snap.turns {
		t.observed[turn.sourceTurnID] = turn.fingerprint
	}
	for id := range t.included {
		if _, ok := t.observed[id]; !ok {
			delete(t.included, id)
		}
	}
}

func (t *incrementalReplayTracker) ReplayEvents(sessionID string) (string, []proxysdk.ReplayEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.latest == nil {
		return t.streamID, []proxysdk.ReplayEvent{}
	}
	var out []proxysdk.ReplayEvent
	seq := 0
	for _, turn := range t.latest.turns {
		if !t.included[turn.sourceTurnID] {
			continue
		}
		for _, ev := range turn.events {
			seq++
			cp := ev
			cp.SessionID = sessionID
			cp.ReplayStreamID = t.streamID
			cp.Sequence = seq
			out = append(out, cp)
		}
	}
	if out == nil {
		out = []proxysdk.ReplayEvent{}
	}
	return t.streamID, out
}

func (t *incrementalReplayTracker) EventCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.latest == nil {
		return 0
	}
	total := 0
	for _, turn := range t.latest.turns {
		if t.included[turn.sourceTurnID] {
			total += len(turn.events)
		}
	}
	return total
}

func (t *incrementalReplayTracker) StreamID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.streamID
}

// nativeHistoryWatcher polls a session's rollout file for external edits and
// triggers onChange so the Proxy can emit history.changed notifications.
type nativeHistoryWatcher struct {
	mu        sync.Mutex
	codexHome string
	threadID  string
	cache     *rolloutPathCache
	interval  time.Duration
	onChange  func()

	paused    bool
	signature string
	filePath  string
	started   bool
	stopped   bool
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func newNativeHistoryWatcher(codexHome, threadID string, cache *rolloutPathCache, interval time.Duration, onChange func()) *nativeHistoryWatcher {
	if interval <= 0 {
		interval = defaultHistoryPollEvery
	}
	return &nativeHistoryWatcher{
		codexHome: codexHome,
		threadID:  threadID,
		cache:     cache,
		interval:  interval,
		onChange:  onChange,
	}
}

func (w *nativeHistoryWatcher) readSignatureLocked() string {
	if w.filePath == "" {
		found, err := w.cache.FindSession(w.codexHome, w.threadID, true)
		if err == nil && found != nil {
			w.filePath = found.path
		}
	}
	if w.filePath == "" {
		return ""
	}
	info, err := os.Stat(w.filePath)
	if err != nil {
		w.filePath = ""
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", w.filePath, info.Size(), info.ModTime().UnixNano())
}

func (w *nativeHistoryWatcher) Start() {
	w.mu.Lock()
	if w.started || w.stopped {
		w.mu.Unlock()
		return
	}
	w.started = true
	w.signature = w.readSignatureLocked()
	w.stopCh = make(chan struct{})
	w.doneCh = make(chan struct{})
	stopCh := w.stopCh
	doneCh := w.doneCh
	interval := w.interval
	w.mu.Unlock()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				w.poll()
			}
		}
	}()
}

func (w *nativeHistoryWatcher) Pause() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.paused = true
	w.mu.Unlock()
}

func (w *nativeHistoryWatcher) Resume() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.signature = w.readSignatureLocked()
	w.paused = false
	w.mu.Unlock()
}

func (w *nativeHistoryWatcher) Retarget(newThreadID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.threadID = newThreadID
	w.filePath = ""
	w.signature = w.readSignatureLocked()
	w.paused = false
	w.mu.Unlock()
}

func (w *nativeHistoryWatcher) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.stopped {
		doneCh := w.doneCh
		w.mu.Unlock()
		if doneCh != nil {
			<-doneCh
		}
		return
	}
	w.stopped = true
	stopCh := w.stopCh
	doneCh := w.doneCh
	w.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
}

func (w *nativeHistoryWatcher) poll() {
	w.mu.Lock()
	if w.paused || w.stopped {
		w.mu.Unlock()
		return
	}
	next := w.readSignatureLocked()
	if next == w.signature {
		w.mu.Unlock()
		return
	}
	w.signature = next
	cb := w.onChange
	w.mu.Unlock()
	if cb != nil {
		cb()
	}
}
