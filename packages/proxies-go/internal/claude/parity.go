package claude

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	maxClaudeImageBytes           = 5 * 1024 * 1024
	maxClaudeDocumentBytes        = 8 * 1024 * 1024
	maxClaudeTotalMultimodalBytes = 10 * 1024 * 1024
	maxClaudeDiffBytes            = 4 * 1024 * 1024
)

var claudeSupportedImageMIMEs = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/gif":  true,
	"image/webp": true,
}

// ParseForwardSubagentTextFromHelp reports whether `claude --help` advertises
// the `--forward-subagent-text` stream-json flag.
func ParseForwardSubagentTextFromHelp(helpText string) bool {
	return strings.Contains(helpText, "--forward-subagent-text")
}

func isClaudePlanTool(toolName string) bool {
	switch toolName {
	case "TodoWrite", "update_plan":
		return true
	default:
		return false
	}
}

func normalizeClaudePlanStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "in_progress", "in-progress", "running", "active":
		return "in_progress"
	case "completed", "complete", "done":
		return "completed"
	case "failed", "error", "cancelled", "canceled":
		return "failed"
	default:
		return "pending"
	}
}

func extractClaudePlanUpdate(nativeSessionID, toolName string, input map[string]any) (proxysdk.PlanUpdatedData, bool) {
	if !isClaudePlanTool(toolName) || input == nil {
		return proxysdk.PlanUpdatedData{}, false
	}
	var rawList []any
	found := false
	for _, key := range []string{"todos", "plan", "steps"} {
		if arr, ok := input[key].([]any); ok {
			rawList = arr
			found = true
			break
		}
	}
	if !found {
		return proxysdk.PlanUpdatedData{}, false
	}
	steps := make([]proxysdk.PlanStep, 0, len(rawList))
	for i, item := range rawList {
		m, _ := item.(map[string]any)
		if m == nil {
			continue
		}
		text := firstNonEmptyString(m, "content", "title", "subject", "step", "activeForm")
		text = strings.TrimSpace(proxysdk.RedactToolText(text))
		if text == "" {
			continue
		}
		stepID := strings.TrimSpace(firstNonEmptyString(m, "id"))
		if stepID == "" {
			stepID = fmt.Sprintf("step-%d", i+1)
		}
		status := normalizeClaudePlanStatus(firstNonEmptyString(m, "status"))
		steps = append(steps, proxysdk.PlanStep{
			ID:     stepID,
			Text:   text,
			Status: status,
		})
	}
	steps = eventorder.BoundPlanSteps(steps, eventorder.MaxPlanPayloadJSONBytes)
	if steps == nil {
		steps = []proxysdk.PlanStep{}
	}
	planID := "claude:plan:" + nativeSessionID
	if nativeSessionID == "" {
		planID = "claude:plan"
	}
	return proxysdk.PlanUpdatedData{
		PlanID: planID,
		Title:  "Plan",
		Steps:  steps,
	}, true
}

func isClaudeFileEditTool(toolName string) bool {
	switch toolName {
	case "Edit", "Write", "MultiEdit":
		return true
	default:
		return false
	}
}

func buildClaudeDiffUpdate(callID, toolName string, input map[string]any, toolUseResult any) (proxysdk.DiffUpdatedData, bool) {
	if !isClaudeFileEditTool(toolName) {
		return proxysdk.DiffUpdatedData{}, false
	}
	resMap, _ := toolUseResult.(map[string]any)
	filePath := firstNonEmptyString(resMap, "filePath", "file_path", "path")
	if filePath == "" {
		filePath = firstNonEmptyString(input, "file_path", "path", "filePath")
	}
	if filePath == "" {
		return proxysdk.DiffUpdatedData{}, false
	}

	var rawDiff string
	status := "modified"
	if resMap != nil {
		if patch, ok := resMap["structuredPatch"].([]any); ok && len(patch) > 0 {
			rawDiff = renderClaudeStructuredPatch(filePath, patch)
		}
		if t, _ := resMap["type"].(string); strings.EqualFold(t, "create") {
			status = "added"
		} else if toolName == "Write" {
			if orig, ok := resMap["originalFile"].(string); ok && orig == "" {
				status = "added"
			}
		}
	}

	if rawDiff == "" {
		switch toolName {
		case "Edit":
			oldStr, _ := input["old_string"].(string)
			newStr, _ := input["new_string"].(string)
			if oldStr != "" || newStr != "" {
				rawDiff = renderClaudeReplacementDiff(filePath, [][2]string{{oldStr, newStr}})
			}
		case "MultiEdit":
			rawEdits, _ := input["edits"].([]any)
			pairs := make([][2]string, 0, len(rawEdits))
			for _, re := range rawEdits {
				em, _ := re.(map[string]any)
				if em == nil {
					continue
				}
				oldStr, _ := em["old_string"].(string)
				newStr, _ := em["new_string"].(string)
				if oldStr != "" || newStr != "" {
					pairs = append(pairs, [2]string{oldStr, newStr})
				}
			}
			if len(pairs) > 0 {
				rawDiff = renderClaudeReplacementDiff(filePath, pairs)
			}
		case "Write":
			content, hasContent := input["content"].(string)
			if hasContent {
				if resMap == nil || resMap["type"] == nil {
					status = "added"
				}
				rawDiff = renderClaudeWriteDiff(filePath, content, status == "added")
			}
		}
	}

	if strings.TrimSpace(rawDiff) == "" {
		return proxysdk.DiffUpdatedData{}, false
	}

	safePath := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(filePath), eventorder.MaxWireLabelBytes)
	safeDiff := proxysdk.RedactToolText(rawDiff)
	truncated := false
	if len(safeDiff) > maxClaudeDiffBytes {
		safeDiff = proxysdk.TruncateUTF8Bytes(safeDiff, maxClaudeDiffBytes)
		truncated = true
	}
	if eventorder.JsonEncodedStringLen(safeDiff) > maxClaudeDiffBytes*2 {
		safeDiff = eventorder.BoundWireStringJSON(safeDiff, maxClaudeDiffBytes*2)
		truncated = true
	}

	diffID := eventorder.EncodeDisjointWireID("cc-diff", callID)
	var files []proxysdk.DiffFileEntry
	if strings.TrimSpace(safePath) != "" {
		files = []proxysdk.DiffFileEntry{{Path: safePath, Status: status}}
	}
	return proxysdk.DiffUpdatedData{
		DiffID:    diffID,
		Diff:      safeDiff,
		Truncated: truncated,
		Files:     files,
	}, true
}

func renderClaudeStructuredPatch(filePath string, hunks []any) string {
	var b strings.Builder
	b.WriteString("--- a/" + filePath + "\n")
	b.WriteString("+++ b/" + filePath + "\n")
	wroteHunk := false
	for _, rh := range hunks {
		h, _ := rh.(map[string]any)
		if h == nil {
			continue
		}
		oldStart, _ := nonNegInt64(h["oldStart"])
		oldLines, _ := nonNegInt64(h["oldLines"])
		newStart, _ := nonNegInt64(h["newStart"])
		newLines, _ := nonNegInt64(h["newLines"])
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldLines, newStart, newLines)
		lines, _ := h["lines"].([]any)
		for _, rl := range lines {
			if s, ok := rl.(string); ok {
				b.WriteString(s)
				if !strings.HasSuffix(s, "\n") {
					b.WriteByte('\n')
				}
			}
		}
		wroteHunk = true
	}
	if !wroteHunk {
		return ""
	}
	return b.String()
}

func splitDiffLines(text string) []string {
	if text == "" {
		return nil
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
}

func renderClaudeReplacementDiff(filePath string, pairs [][2]string) string {
	var b strings.Builder
	b.WriteString("--- a/" + filePath + "\n")
	b.WriteString("+++ b/" + filePath + "\n")
	for _, pair := range pairs {
		oldLines := splitDiffLines(pair[0])
		newLines := splitDiffLines(pair[1])
		oldStart := 1
		if len(oldLines) == 0 {
			oldStart = 0
		}
		newStart := 1
		if len(newLines) == 0 {
			newStart = 0
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, len(oldLines), newStart, len(newLines))
		for _, line := range oldLines {
			b.WriteByte('-')
			b.WriteString(line)
			b.WriteByte('\n')
		}
		for _, line := range newLines {
			b.WriteByte('+')
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func renderClaudeWriteDiff(filePath, content string, created bool) string {
	var b strings.Builder
	if created {
		b.WriteString("--- /dev/null\n")
	} else {
		b.WriteString("--- a/" + filePath + "\n")
	}
	b.WriteString("+++ b/" + filePath + "\n")
	newLines := splitDiffLines(content)
	newStart := 1
	if len(newLines) == 0 {
		newStart = 0
	}
	fmt.Fprintf(&b, "@@ -0,0 +%d,%d @@\n", newStart, len(newLines))
	for _, line := range newLines {
		b.WriteByte('+')
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func cloneAnyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			out[k] = cloneAnyValue(elem)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = cloneAnyValue(elem)
		}
		return out
	default:
		return v
	}
}

// buildClaudeSessionPermissions constructs session-scoped `updatedPermissions`
// entries for a Claude `can_use_tool` allow response so session approvals
// persist inside the live Claude process without mutating persistent settings.
func buildClaudeSessionPermissions(toolName string, suggestions []any) []any {
	var out []any
	for _, raw := range suggestions {
		m, ok := raw.(map[string]any)
		if !ok || m == nil {
			continue
		}
		if t, _ := m["type"].(string); t == "" {
			continue
		}
		cloned, _ := cloneAnyValue(m).(map[string]any)
		cloned["destination"] = "session"
		out = append(out, cloned)
	}
	if len(out) > 0 {
		return out
	}
	if strings.TrimSpace(toolName) == "" {
		return nil
	}
	return []any{
		map[string]any{
			"type": "addRules",
			"rules": []any{
				map[string]any{"toolName": toolName},
			},
			"behavior":    "allow",
			"destination": "session",
		},
	}
}

type builtClaudePrompt struct {
	TextSummary   string
	WireContent   any
	HasMultimodal bool
}

func detectClaudeMediaType(data []byte, declaredMIME, path string) string {
	if len(data) >= 5 && bytes.HasPrefix(data, []byte("%PDF-")) {
		return "application/pdf"
	}
	if len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	detected := strings.ToLower(strings.TrimSpace(strings.Split(http.DetectContentType(data), ";")[0]))
	if claudeSupportedImageMIMEs[detected] || detected == "application/pdf" {
		return detected
	}
	// Do not trust declared MIME or file extension over magic bytes for images/PDFs.
	_ = declaredMIME
	_ = path
	return ""
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, bool) {
	if maxBytes <= 0 {
		return nil, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) == 0 || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func buildClaudePrompt(items []proxysdk.InputItem, cwd string) (builtClaudePrompt, error) {
	if len(items) == 0 {
		return builtClaudePrompt{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "input must be a non-empty array."}
	}
	summaryParts := make([]string, 0, len(items))
	blocks := make([]any, 0, len(items))
	remainingBudget := int64(maxClaudeTotalMultimodalBytes)
	hasMultimodal := false

	for _, item := range items {
		switch item.Type {
		case "text":
			if strings.TrimSpace(item.Text) == "" {
				return builtClaudePrompt{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "text input items require non-empty text."}
			}
			summaryParts = append(summaryParts, item.Text)
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": item.Text,
			})

		case "localImage":
			if strings.TrimSpace(item.Path) == "" {
				return builtClaudePrompt{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "localImage items require a path."}
			}
			abs := item.Path
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(cwd, abs)
			}
			fallbackText := fmt.Sprintf("[Attached image: %s]", abs)
			summaryParts = append(summaryParts, fallbackText)

			limit := int64(maxClaudeImageBytes)
			if remainingBudget < limit {
				limit = remainingBudget
			}
			if data, ok := readBoundedRegularFile(abs, limit); ok {
				mime := detectClaudeMediaType(data, item.Mime, abs)
				if claudeSupportedImageMIMEs[mime] {
					remainingBudget -= int64(len(data))
					hasMultimodal = true
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mime,
							"data":       base64.StdEncoding.EncodeToString(data),
						},
					})
					continue
				}
			}
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": fallbackText,
			})

		case "localFile":
			if strings.TrimSpace(item.Path) == "" {
				return builtClaudePrompt{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "localFile items require a path."}
			}
			abs := item.Path
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(cwd, abs)
			}
			fallbackText := fmt.Sprintf("[Attached file: %s]", abs)
			summaryParts = append(summaryParts, fallbackText)

			limit := int64(maxClaudeDocumentBytes)
			if remainingBudget < limit {
				limit = remainingBudget
			}
			if data, ok := readBoundedRegularFile(abs, limit); ok {
				mime := detectClaudeMediaType(data, item.Mime, abs)
				if mime == "application/pdf" {
					remainingBudget -= int64(len(data))
					hasMultimodal = true
					title := strings.TrimSpace(item.Name)
					if title == "" {
						title = filepath.Base(abs)
					}
					docBlock := map[string]any{
						"type": "document",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mime,
							"data":       base64.StdEncoding.EncodeToString(data),
						},
					}
					if title != "" {
						docBlock["title"] = title
					}
					blocks = append(blocks, docBlock)
					continue
				}
				if claudeSupportedImageMIMEs[mime] && int64(len(data)) <= maxClaudeImageBytes {
					remainingBudget -= int64(len(data))
					hasMultimodal = true
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mime,
							"data":       base64.StdEncoding.EncodeToString(data),
						},
					})
					continue
				}
			}
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": fallbackText,
			})

		default:
			return builtClaudePrompt{}, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Unsupported input item type %q.", item.Type)}
		}
	}

	summary := strings.Join(summaryParts, "\n\n")
	var wire any = summary
	if hasMultimodal {
		wire = blocks
	}
	return builtClaudePrompt{
		TextSummary:   summary,
		WireContent:   wire,
		HasMultimodal: hasMultimodal,
	}, nil
}
