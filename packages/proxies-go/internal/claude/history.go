package claude

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

var (
	projectSlugRe    = regexp.MustCompile(`[^A-Za-z0-9-]`)
	localCmdTagRe    = regexp.MustCompile(`^<local-command-(?:caveat|stdout|stderr)>`)
	stripCmdTagRe    = regexp.MustCompile(`(?s)<command-(?:name|message|args)>.*?</command-(?:name|message|args)>`)
	stripLocalOutRe  = regexp.MustCompile(`(?s)<local-command-stdout>.*?</local-command-stdout>`)
	stripSysRemRe    = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	claudeTurnIDRe   = regexp.MustCompile(`^claude-turn-[a-f0-9]+$`)
	collapseSpacesRe = regexp.MustCompile(`\s+`)
)

func stableHistoryID(prefix string, v any) string {
	raw, _ := proxysdk.MarshalCompactJSON(v)
	sum := sha256.Sum256(raw)
	return prefix + "-" + hex.EncodeToString(sum[:])[:24]
}

// NormalizeNativePrompt strips Claude CLI injected system/command wrapper tags.
func NormalizeNativePrompt(text string) string {
	s := stripCmdTagRe.ReplaceAllString(text, "")
	s = stripLocalOutRe.ReplaceAllString(s, "")
	s = stripSysRemRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func isSystemNoise(text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	return strings.HasPrefix(trimmed, "<system-reminder>") ||
		strings.HasPrefix(trimmed, "Caveat: The messages below") ||
		strings.HasPrefix(trimmed, "<command-name>") ||
		localCmdTagRe.MatchString(trimmed)
}

// NativeTurnSourceID computes the deterministic provider-side turn identity
// shared across live turn.start and native JSONL replay.
func NativeTurnSourceID(nativeSessionID, normalizedPrompt string, index int) string {
	return stableHistoryID("claude-turn", map[string]any{
		"nativeSessionId": nativeSessionID,
		"input":           normalizedPrompt,
		"index":           index,
	})
}

// HistoryProjectDir returns Claude's JSONL transcript directory for cwd.
func HistoryProjectDir(cwd string, getenv func(string) string) string {
	canonical := cwd
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		canonical = resolved
	}
	slug := projectSlugRe.ReplaceAllString(canonical, "-")
	return filepath.Join(ConfigDir(getenv), "projects", slug)
}

func sessionTranscriptPath(nativeSessionID, cwd string, getenv func(string) string) string {
	return filepath.Join(HistoryProjectDir(cwd, getenv), nativeSessionID+".jsonl")
}

func readInheritedTurnIDs(transcriptPath string) ([]string, error) {
	sidecar := transcriptPath + ".gian-turn-ids.json"
	info, err := os.Stat(sidecar)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if info.Size() > 4*1024*1024 {
		return nil, errors.New("Claude fork identity metadata exceeds its read limit.")
	}
	raw, err := os.ReadFile(sidecar)
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, errors.New("Invalid Claude fork identity metadata.")
	}
	for _, id := range ids {
		if !claudeTurnIDRe.MatchString(id) {
			return nil, errors.New("Invalid Claude fork identity metadata.")
		}
	}
	return ids, nil
}

func extractUserPromptContent(msg map[string]any) (string, bool) {
	if msg == nil {
		return "", false
	}
	if content, ok := msg["content"].(string); ok {
		if isSystemNoise(content) {
			return "", false
		}
		return content, true
	}
	blocks, ok := msg["content"].([]any)
	if !ok || len(blocks) == 0 {
		return "", false
	}
	var parts []string
	hasAttachment := false
	for _, rb := range blocks {
		b, _ := rb.(map[string]any)
		if b == nil {
			continue
		}
		btype, _ := b["type"].(string)
		if btype == "tool_result" {
			return "", false
		}
		switch btype {
		case "text":
			if s, ok := b["text"].(string); ok && !isSystemNoise(s) {
				parts = append(parts, s)
			}
		case "image":
			hasAttachment = true
			parts = append(parts, "[Attached image]")
		case "document":
			hasAttachment = true
			if title, ok := b["title"].(string); ok && strings.TrimSpace(title) != "" {
				parts = append(parts, fmt.Sprintf("[Attached document: %s]", title))
			} else {
				parts = append(parts, "[Attached document]")
			}
		}
	}
	if len(parts) == 0 && !hasAttachment {
		return "", false
	}
	return strings.Join(parts, "\n\n"), true
}

// CountReplayableNativeTurns counts replayable user turns currently on disk.
func CountReplayableNativeTurns(nativeSessionID, cwd string, getenv func(string) string) int {
	p := sessionTranscriptPath(nativeSessionID, cwd, getenv)
	raw, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["type"] != "user" {
			continue
		}
		msg, _ := rec["message"].(map[string]any)
		if _, ok := extractUserPromptContent(msg); ok {
			count++
		}
	}
	return count
}

// ForkNativeSession clones Claude's JSONL transcript up through throughSourceTurnID
// (or all turns if empty) without starting a paid `claude -p` process.
func ForkNativeSession(sourceNativeID, targetNativeID, cwd, throughSourceTurnID string, getenv func(string) string) (int, error) {
	sourcePath := sessionTranscriptPath(sourceNativeID, cwd, getenv)
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		if os.IsNotExist(err) {
			if throughSourceTurnID != "" {
				return 0, proxysdk.ErrForkBoundaryUnavailable("Claude fork source history is unavailable.")
			}
			return 0, nil
		}
		return 0, err
	}
	inherited, err := readInheritedTurnIDs(sourcePath)
	if err != nil {
		return 0, err
	}

	var outLines []string
	var copiedIdentities []string
	replayIdx := 0
	copiedTurns := 0
	foundBoundary := throughSourceTurnID == ""

	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["type"] == "user" {
			msg, _ := rec["message"].(map[string]any)
			if content, ok := extractUserPromptContent(msg); ok {
				prompt := NormalizeNativePrompt(content)
				srcID := ""
				if replayIdx < len(inherited) {
					srcID = inherited[replayIdx]
				} else {
					srcID = NativeTurnSourceID(sourceNativeID, prompt, replayIdx)
				}
				replayIdx++
				if throughSourceTurnID != "" && foundBoundary {
					break
				}
				copiedTurns++
				copiedIdentities = append(copiedIdentities, srcID)
				if srcID == throughSourceTurnID {
					foundBoundary = true
				}
			}
		}
		rec["sessionId"] = targetNativeID
		encoded, err := proxysdk.MarshalCompactJSON(rec)
		if err != nil {
			continue
		}
		outLines = append(outLines, string(encoded))
	}

	if !foundBoundary {
		return 0, proxysdk.ErrForkBoundaryUnavailable("Claude fork turn boundary is unavailable.")
	}

	targetPath := sessionTranscriptPath(targetNativeID, cwd, getenv)
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return 0, err
	}
	content := ""
	if len(outLines) > 0 {
		content = strings.Join(outLines, "\n") + "\n"
	}
	f, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	if _, werr := f.WriteString(content); werr != nil {
		_ = f.Close()
		_ = os.Remove(targetPath)
		return 0, werr
	}
	_ = f.Close()

	sidecarBytes, _ := proxysdk.MarshalCompactJSON(copiedIdentities)
	sf, err := os.OpenFile(targetPath+".gian-turn-ids.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.Remove(targetPath)
		return 0, err
	}
	if _, werr := sf.Write(sidecarBytes); werr != nil {
		_ = sf.Close()
		_ = os.Remove(targetPath)
		_ = os.Remove(targetPath + ".gian-turn-ids.json")
		return 0, werr
	}
	_ = sf.Close()
	return copiedTurns, nil
}

// RenameNativeSession appends a `custom-title` entry to Claude's JSONL transcript.
func RenameNativeSession(nativeSessionID, cwd, name string, getenv func(string) string) bool {
	p := sessionTranscriptPath(nativeSessionID, cwd, getenv)
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return false
	}
	clean := SanitizeDisplayName(name)
	if clean == "" {
		return false
	}
	prefix := ""
	if info.Size() > 0 {
		if rf, err := os.Open(p); err == nil {
			buf := make([]byte, 1)
			if n, rerr := rf.ReadAt(buf, info.Size()-1); rerr == nil && n == 1 && buf[0] != '\n' {
				prefix = "\n"
			}
			_ = rf.Close()
		}
	}
	entry, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"type":        "custom-title",
		"customTitle": clean,
		"sessionId":   nativeSessionID,
	})
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.WriteString(prefix + string(entry) + "\n")
	return err == nil
}

// ListNativeSessions lists native Claude JSONL sessions under cwd's project dir.
func ListNativeSessions(cwd string, getenv func(string) string) []proxysdk.NativeSessionSummary {
	if cwd == "" {
		return []proxysdk.NativeSessionSummary{}
	}
	dir := HistoryProjectDir(cwd, getenv)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []proxysdk.NativeSessionSummary{}
	}
	type item struct {
		summary proxysdk.NativeSessionSummary
		mtime   time.Time
	}
	var list []item
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		full := filepath.Join(dir, e.Name())
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		first := ""
		customTitle := ""
		if raw, err := os.ReadFile(full); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				var rec map[string]any
				if json.Unmarshal([]byte(line), &rec) != nil {
					continue
				}
				if rec["type"] == "custom-title" {
					if ct, ok := rec["customTitle"].(string); ok && strings.TrimSpace(ct) != "" {
						customTitle = strings.TrimSpace(ct)
					}
				}
				if first == "" && rec["type"] == "user" {
					msg, _ := rec["message"].(map[string]any)
					if content, ok := extractUserPromptContent(msg); ok {
						p := collapseSpacesRe.ReplaceAllString(strings.TrimSpace(NormalizeNativePrompt(content)), " ")
						if len(p) > 120 {
							p = p[:117] + "..."
						}
						first = p
					}
				}
			}
		}
		display := customTitle
		if display == "" {
			display = first
		}
		list = append(list, item{
			summary: proxysdk.NativeSessionSummary{
				ID:          strings.TrimSuffix(e.Name(), ".jsonl"),
				DisplayName: display,
				CWD:         cwd,
				UpdatedAt:   info.ModTime().UTC().Format(time.RFC3339Nano),
			},
			mtime: info.ModTime(),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].mtime.After(list[j].mtime)
	})
	out := make([]proxysdk.NativeSessionSummary, len(list))
	for i, it := range list {
		out[i] = it.summary
	}
	return out
}

// ReplayNativeSession parses Claude's JSONL transcript into canonical gian.proxy ReplayEvents.
func ReplayNativeSession(hostSessionID, nativeSessionID, cwd string, getenv func(string) string) (string, []proxysdk.ReplayEvent) {
	p := sessionTranscriptPath(nativeSessionID, cwd, getenv)
	raw, err := os.ReadFile(p)
	if err != nil {
		return stableHistoryID("replay", map[string]any{"nativeSessionId": nativeSessionID, "empty": true}), []proxysdk.ReplayEvent{}
	}
	inherited, _ := readInheritedTurnIDs(p)
	streamID := stableHistoryID("replay", map[string]any{"nativeSessionId": nativeSessionID})

	var events []proxysdk.ReplayEvent
	seq := 0
	turnIdx := 0
	currentSourceTurnID := ""
	currentTurnOpen := false
	fallbackTS := time.Unix(0, 0).UTC().Format(time.RFC3339Nano)

	emit := func(method, eventID, sourceTurnID, ts string, data any) {
		seq++
		if ts == "" {
			ts = fallbackTS
		}
		events = append(events, proxysdk.ReplayEvent{
			Method:         method,
			EventID:        eventID,
			SessionID:      hostSessionID,
			ReplayStreamID: streamID,
			Sequence:       seq,
			SourceTurnID:   sourceTurnID,
			EmittedAt:      ts,
			Data:           data,
		})
	}

	closeTurn := func(ts string) {
		if !currentTurnOpen || currentSourceTurnID == "" {
			return
		}
		emit(proxysdk.NotifyTurnCompleted, stableHistoryID("turn-completed", currentSourceTurnID), currentSourceTurnID, ts, proxysdk.TurnCompletedData{StopReason: "completed"})
		currentTurnOpen = false
	}

	openTools := make(map[string]string)
	openToolEdits := make(map[string]claudePendingEdit)

	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		ts := fallbackTS
		if rawTS, ok := rec["timestamp"].(string); ok && rawTS != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, rawTS); perr == nil {
				ts = parsed.UTC().Format(time.RFC3339Nano)
			}
		}

		recType, _ := rec["type"].(string)
		switch recType {
		case "user":
			msg, _ := rec["message"].(map[string]any)
			if msg == nil {
				continue
			}
			if contentStr, ok := extractUserPromptContent(msg); ok {
				closeTurn(ts)
				prompt := NormalizeNativePrompt(contentStr)
				srcID := ""
				if turnIdx < len(inherited) {
					srcID = inherited[turnIdx]
				} else {
					srcID = NativeTurnSourceID(nativeSessionID, prompt, turnIdx)
				}
				turnIdx++
				currentSourceTurnID = srcID
				currentTurnOpen = true
				emit(proxysdk.NotifyTurnStarted, stableHistoryID("turn-started", srcID), srcID, ts, map[string]any{})
				emit(proxysdk.NotifyInputRecorded, stableHistoryID("input-recorded", srcID), srcID, ts, proxysdk.InputRecordedData{
					Input: []proxysdk.InputItem{{Type: "text", Text: prompt}},
				})
				continue
			}
			if blocks, ok := msg["content"].([]any); ok && currentTurnOpen {
				toolUseResult := rec["toolUseResult"]
				if toolUseResult == nil {
					toolUseResult = rec["tool_use_result"]
				}
				for _, rb := range blocks {
					b, _ := rb.(map[string]any)
					if b == nil || b["type"] != "tool_result" {
						continue
					}
					callID, _ := b["tool_use_id"].(string)
					if callID == "" {
						continue
					}
					name := openTools[callID]
					if name == "" {
						name = "tool"
					}
					delete(openTools, callID)
					pendingEdit, hasEdit := openToolEdits[callID]
					delete(openToolEdits, callID)
					status := "succeeded"
					isErr, _ := b["is_error"].(bool)
					if isErr {
						status = "failed"
					}
					emit(proxysdk.NotifyActivityUpdated,
						stableHistoryID("activity", map[string]any{"sourceTurnId": currentSourceTurnID, "activityId": callID, "status": status}),
						currentSourceTurnID, ts,
						proxysdk.ActivityUpdatedData{
							ActivityID: callID,
							Kind:       "tool",
							Title:      name,
							Status:     status,
							Presentation: proxysdk.ActivityPresentation{
								Type: "tool",
								Data: proxysdk.BoundPresentationData("tool", map[string]any{"name": name, "output": proxysdk.RedactToolValue(b["content"])}, proxysdk.MaxActivityJSONBytes),
							},
						})
					if !isErr && hasEdit {
						if diffData, ok := buildClaudeDiffUpdate(callID, pendingEdit.toolName, pendingEdit.input, toolUseResult); ok {
							emit(proxysdk.NotifyDiffUpdated,
								stableHistoryID("diff", map[string]any{"sourceTurnId": currentSourceTurnID, "diffId": diffData.DiffID}),
								currentSourceTurnID, ts, diffData)
						}
					}
				}
			}

		case "assistant":
			if !currentTurnOpen {
				continue
			}
			msg, _ := rec["message"].(map[string]any)
			if msg == nil {
				continue
			}
			msgID, _ := msg["id"].(string)
			if msgID == "" {
				msgID = "msg"
			}
			blocks, _ := msg["content"].([]any)
			for idx, rb := range blocks {
				b, _ := rb.(map[string]any)
				if b == nil {
					continue
				}
				btype, _ := b["type"].(string)
				cid := msgID + "_" + itoa(idx)
				if explicitID, ok := b["id"].(string); ok && explicitID != "" {
					cid = explicitID
				}
				switch btype {
				case "text":
					if text, ok := b["text"].(string); ok && text != "" {
						emit(proxysdk.NotifyContentCompleted,
							stableHistoryID("content-completed", map[string]any{"sourceTurnId": currentSourceTurnID, "contentId": cid}),
							currentSourceTurnID, ts,
							proxysdk.ContentCompletedData{ContentID: cid, Kind: "text", Format: "markdown", Content: text})
					}
				case "thinking", "reasoning":
					text, _ := b["thinking"].(string)
					if text == "" {
						text, _ = b["text"].(string)
					}
					if text != "" {
						emit(proxysdk.NotifyContentCompleted,
							stableHistoryID("content-completed", map[string]any{"sourceTurnId": currentSourceTurnID, "contentId": cid}),
							currentSourceTurnID, ts,
							proxysdk.ContentCompletedData{ContentID: cid, Kind: "reasoning", Content: text})
					}
				case "tool_use":
					name, _ := b["name"].(string)
					if name == "" || name == "AskUserQuestion" || name == "ExitPlanMode" {
						continue
					}
					openTools[cid] = name
					inputMap, _ := b["input"].(map[string]any)
					if isClaudeFileEditTool(name) && inputMap != nil {
						openToolEdits[cid] = claudePendingEdit{toolName: name, input: inputMap}
					}
					emit(proxysdk.NotifyActivityUpdated,
						stableHistoryID("activity", map[string]any{"sourceTurnId": currentSourceTurnID, "activityId": cid, "status": "running"}),
						currentSourceTurnID, ts,
						proxysdk.ActivityUpdatedData{
							ActivityID: cid,
							Kind:       "tool",
							Title:      name,
							Status:     "running",
							Presentation: proxysdk.ActivityPresentation{
								Type: "tool",
								Data: proxysdk.BoundPresentationData("tool", map[string]any{"name": name, "input": proxysdk.RedactToolValue(b["input"])}, proxysdk.MaxActivityJSONBytes),
							},
						})
					if planData, ok := extractClaudePlanUpdate(nativeSessionID, name, inputMap); ok {
						emit(proxysdk.NotifyPlanUpdated,
							stableHistoryID("plan", map[string]any{"sourceTurnId": currentSourceTurnID, "toolUseId": cid}),
							currentSourceTurnID, ts, planData)
					}
				}
			}
		}
	}

	closeTurn(fallbackTS)
	if events == nil {
		events = []proxysdk.ReplayEvent{}
	}
	return streamID, events
}

// ReadSavedModelUsage returns the modelUsage map from the last `cost-state`
// record in a Claude JSONL transcript, or nil when absent.
func ReadSavedModelUsage(nativeSessionID, cwd string, getenv func(string) string) map[string]any {
	p := sessionTranscriptPath(nativeSessionID, cwd, getenv)
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	lines := strings.Split(string(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if line == "" || !strings.Contains(line, `"cost-state"`) {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["type"] != "cost-state" {
			continue
		}
		if mu, ok := rec["modelUsage"].(map[string]any); ok {
			return mu
		}
		return nil
	}
	return nil
}

// NativeReplay holds a canonical replay stream snapshot for a Claude session.
type NativeReplay struct {
	StreamID string
	Events   []proxysdk.ReplayEvent
}

// ClaudeNativeHistoryWatcher polls Claude's native JSONL transcript file for
// external changes (e.g. autonomous background task follow-up runs) and invokes
// onChange whenever the file size or mtime changes while not paused.
type ClaudeNativeHistoryWatcher struct {
	mu              sync.Mutex
	nativeSessionID string
	cwd             string
	getenv          func(string) string
	onChange        func()
	interval        time.Duration
	paused          bool
	hasSig          bool
	signature       string
	started         bool
	stopped         bool
	stopCh          chan struct{}
	wg              sync.WaitGroup
}

// NewClaudeNativeHistoryWatcher creates a new watcher for one native Claude transcript.
func NewClaudeNativeHistoryWatcher(
	nativeSessionID, cwd string,
	getenv func(string) string,
	onChange func(),
	interval time.Duration,
) *ClaudeNativeHistoryWatcher {
	if interval <= 0 {
		interval = time.Second
	}
	return &ClaudeNativeHistoryWatcher{
		nativeSessionID: nativeSessionID,
		cwd:             cwd,
		getenv:          getenv,
		onChange:        onChange,
		interval:        interval,
		stopCh:          make(chan struct{}),
	}
}

// Start begins polling the transcript file until Stop is called.
func (w *ClaudeNativeHistoryWatcher) Start() {
	w.mu.Lock()
	if w.started || w.stopped {
		w.mu.Unlock()
		return
	}
	w.started = true
	w.signature, w.hasSig = w.readSignatureLocked()
	interval := w.interval
	stopCh := w.stopCh
	w.wg.Add(1)
	w.mu.Unlock()

	go func() {
		defer w.wg.Done()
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

// Pause suppresses change callbacks while Gian owns a live turn.
func (w *ClaudeNativeHistoryWatcher) Pause() {
	w.mu.Lock()
	w.paused = true
	w.mu.Unlock()
}

// Resume refreshes the observed file signature and resumes polling.
func (w *ClaudeNativeHistoryWatcher) Resume() {
	w.mu.Lock()
	w.signature, w.hasSig = w.readSignatureLocked()
	w.paused = false
	w.mu.Unlock()
}

// Retarget switches the watched native session (e.g. after /clear) and resumes.
func (w *ClaudeNativeHistoryWatcher) Retarget(nativeSessionID, cwd string) {
	w.mu.Lock()
	w.nativeSessionID = nativeSessionID
	if cwd != "" {
		w.cwd = cwd
	}
	w.signature, w.hasSig = w.readSignatureLocked()
	w.paused = false
	w.mu.Unlock()
}

// Stop stops the background polling goroutine and waits for it to exit.
func (w *ClaudeNativeHistoryWatcher) Stop() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	w.stopped = true
	close(w.stopCh)
	w.mu.Unlock()
	w.wg.Wait()
}

func (w *ClaudeNativeHistoryWatcher) poll() {
	w.mu.Lock()
	if w.paused || w.stopped {
		w.mu.Unlock()
		return
	}
	nextSig, nextHas := w.readSignatureLocked()
	if nextHas == w.hasSig && nextSig == w.signature {
		w.mu.Unlock()
		return
	}
	w.signature = nextSig
	w.hasSig = nextHas
	cb := w.onChange
	w.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (w *ClaudeNativeHistoryWatcher) readSignatureLocked() (string, bool) {
	p := sessionTranscriptPath(w.nativeSessionID, w.cwd, w.getenv)
	info, err := os.Stat(p)
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), true
}

type replayTurnGroup struct {
	turnID string
	events []proxysdk.ReplayEvent
}

func groupReplayTurns(snapshot NativeReplay) ([]replayTurnGroup, map[string][]proxysdk.ReplayEvent) {
	order := make([]string, 0)
	byTurn := make(map[string][]proxysdk.ReplayEvent)
	for _, ev := range snapshot.Events {
		if _, exists := byTurn[ev.SourceTurnID]; !exists {
			order = append(order, ev.SourceTurnID)
		}
		byTurn[ev.SourceTurnID] = append(byTurn[ev.SourceTurnID], ev)
	}
	groups := make([]replayTurnGroup, 0, len(order))
	for _, id := range order {
		groups = append(groups, replayTurnGroup{turnID: id, events: byTurn[id]})
	}
	return groups, byTurn
}

func replayGroupFingerprint(events []proxysdk.ReplayEvent) string {
	type fpItem struct {
		Method       string `json:"method"`
		SourceTurnID string `json:"sourceTurnId"`
		Data         any    `json:"data"`
	}
	items := make([]fpItem, len(events))
	for i, ev := range events {
		items[i] = fpItem{
			Method:       ev.Method,
			SourceTurnID: ev.SourceTurnID,
			Data:         ev.Data,
		}
	}
	raw, _ := proxysdk.MarshalCompactJSON(items)
	return string(raw)
}

func revisionStreamID(snapshot NativeReplay, order []string, fingerprints map[string]string) string {
	pairs := make([][2]string, len(order))
	for i, id := range order {
		pairs[i] = [2]string{id, fingerprints[id]}
	}
	raw, _ := proxysdk.MarshalCompactJSON(pairs)
	sum := sha256.Sum256(raw)
	return snapshot.StreamID + "-revision-" + hex.EncodeToString(sum[:])[:24]
}

// IncrementalReplayTracker tracks complete replay turns rather than raw file
// bytes. Changed or newly appended external turns are replayed as complete
// units while turns observed from Gian's own runtime writes stay excluded.
type IncrementalReplayTracker struct {
	observed       map[string]string
	includedTurns  map[string]bool
	latest         NativeReplay
	replayStreamID string
}

// NewIncrementalReplayTracker creates an empty replay tracker.
func NewIncrementalReplayTracker() *IncrementalReplayTracker {
	return &IncrementalReplayTracker{
		observed:       make(map[string]string),
		includedTurns:  make(map[string]bool),
		latest:         NativeReplay{StreamID: "replay-empty", Events: []proxysdk.ReplayEvent{}},
		replayStreamID: "replay-empty",
	}
}

// Attach initializes the tracker from an initial transcript snapshot.
func (t *IncrementalReplayTracker) Attach(snapshot NativeReplay, includeHistory bool) {
	t.latest = snapshot
	groups, _ := groupReplayTurns(snapshot)
	t.observed = make(map[string]string, len(groups))
	t.includedTurns = make(map[string]bool)
	for _, g := range groups {
		t.observed[g.turnID] = replayGroupFingerprint(g.events)
		if includeHistory {
			t.includedTurns[g.turnID] = true
		}
	}
	t.replayStreamID = snapshot.StreamID
}

// Observe compares a fresh transcript snapshot against previously observed
// turns and returns true if any turn was added, modified, or removed.
func (t *IncrementalReplayTracker) Observe(snapshot NativeReplay) bool {
	groups, byTurn := groupReplayTurns(snapshot)
	order := make([]string, len(groups))
	indexOf := make(map[string]int, len(groups))
	nextFingerprints := make(map[string]string, len(groups))
	for i, g := range groups {
		order[i] = g.turnID
		indexOf[g.turnID] = i
		nextFingerprints[g.turnID] = replayGroupFingerprint(g.events)
	}

	lastPreviousIndex := -1
	for turnID := range t.includedTurns {
		if idx, ok := indexOf[turnID]; ok && idx > lastPreviousIndex {
			lastPreviousIndex = idx
		}
	}

	changed := false
	rewritten := snapshot.StreamID != t.latest.StreamID

	for i, g := range groups {
		fp := nextFingerprints[g.turnID]
		prev, existed := t.observed[g.turnID]
		if existed && prev == fp {
			continue
		}
		changed = true
		if existed || i < lastPreviousIndex {
			rewritten = true
		}
		t.includedTurns[g.turnID] = true
	}
	for turnID := range t.includedTurns {
		if _, ok := byTurn[turnID]; ok {
			continue
		}
		delete(t.includedTurns, turnID)
		changed = true
		rewritten = true
	}

	t.observed = nextFingerprints
	t.latest = snapshot
	if rewritten {
		t.replayStreamID = revisionStreamID(snapshot, order, nextFingerprints)
	}
	return changed
}

// Rebase updates observed fingerprints after Gian's own runtime writes without
// adding those turns to includedTurns.
func (t *IncrementalReplayTracker) Rebase(snapshot NativeReplay) {
	groups, byTurn := groupReplayTurns(snapshot)
	t.latest = snapshot
	t.observed = make(map[string]string, len(groups))
	for _, g := range groups {
		t.observed[g.turnID] = replayGroupFingerprint(g.events)
	}
	for turnID := range t.includedTurns {
		if _, ok := byTurn[turnID]; !ok {
			delete(t.includedTurns, turnID)
		}
	}
}

// Replay returns the currently included replay events stamped with the active
// replayStreamId and monotonic 1-based sequence numbers.
func (t *IncrementalReplayTracker) Replay() NativeReplay {
	selected := make([]proxysdk.ReplayEvent, 0, len(t.latest.Events))
	for _, ev := range t.latest.Events {
		if !t.includedTurns[ev.SourceTurnID] {
			continue
		}
		ev.ReplayStreamID = t.replayStreamID
		ev.Sequence = len(selected) + 1
		selected = append(selected, ev)
	}
	return NativeReplay{
		StreamID: t.replayStreamID,
		Events:   selected,
	}
}

// Acknowledge ends the current paging pass while preserving sequence numbers.
func (t *IncrementalReplayTracker) Acknowledge() {}
