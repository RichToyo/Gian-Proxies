package kimi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func formatUnifiedDiffBlock(path, oldText, newText string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		path = "file"
	}
	var b strings.Builder
	if oldText == "" {
		fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n", path)
	} else {
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
		for _, line := range strings.Split(oldText, "\n") {
			b.WriteString("-" + line + "\n")
		}
	}
	if newText != "" {
		for _, line := range strings.Split(newText, "\n") {
			b.WriteString("+" + line + "\n")
		}
	}
	return b.String()
}

func redactAndBoundKimiDiff(raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	redacted := proxysdk.RedactToolText(raw)
	bounded := eventorder.BoundWireStringJSON(redacted, eventorder.MaxWireDiffBytes)
	return bounded, bounded != redacted
}

func decodeKimiToolInputMap(raw any, rawText any) map[string]any {
	if m, ok := raw.(map[string]any); ok && len(m) > 0 {
		return m
	}
	if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil && len(m) > 0 {
			return m
		}
	}
	if s, ok := rawText.(string); ok && strings.TrimSpace(s) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil && len(m) > 0 {
			return m
		}
	}
	return nil
}

func extractDiffBlocksFromSlice(blocks []any) string {
	var b strings.Builder
	for _, rb := range blocks {
		m, _ := rb.(map[string]any)
		if m == nil {
			continue
		}
		if t, _ := m["type"].(string); t != "diff" {
			continue
		}
		path, _ := m["path"].(string)
		oldText, _ := m["oldText"].(string)
		if oldText == "" {
			oldText, _ = m["old_text"].(string)
		}
		newText, _ := m["newText"].(string)
		if newText == "" {
			newText, _ = m["new_text"].(string)
		}
		if path == "" && oldText == "" && newText == "" {
			continue
		}
		b.WriteString(formatUnifiedDiffBlock(path, oldText, newText))
	}
	return b.String()
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func synthesizeEditToolDiff(toolName string, input map[string]any) string {
	if input == nil {
		return ""
	}
	if rawDiff := firstNonEmptyString(input, "diff", "patch"); rawDiff != "" {
		return rawDiff
	}
	norm := strings.ToLower(strings.TrimSpace(toolName))
	path := firstNonEmptyString(input, "path", "file_path", "filePath", "target_file")
	switch norm {
	case "writefile", "write_file", "write":
		content := firstNonEmptyString(input, "content", "new_content", "text")
		if path == "" && content == "" {
			return ""
		}
		return formatUnifiedDiffBlock(path, "", content)
	case "strreplacefile", "str_replace_file", "editfile", "edit_file", "replacefile", "replace_file", "edit":
		var b strings.Builder
		appendEdit := func(em map[string]any) {
			if em == nil {
				return
			}
			oldText := firstNonEmptyString(em, "old", "old_str", "old_string", "old_text", "oldText")
			newText := firstNonEmptyString(em, "new", "new_str", "new_string", "new_text", "newText")
			if oldText == "" && newText == "" {
				return
			}
			epath := firstNonEmptyString(em, "path", "file_path", "filePath")
			if epath == "" {
				epath = path
			}
			b.WriteString(formatUnifiedDiffBlock(epath, oldText, newText))
		}
		if edits, ok := input["edit"].([]any); ok {
			for _, re := range edits {
				if em, ok := re.(map[string]any); ok {
					appendEdit(em)
				}
			}
		} else if em, ok := input["edit"].(map[string]any); ok {
			appendEdit(em)
		}
		if edits, ok := input["edits"].([]any); ok {
			for _, re := range edits {
				if em, ok := re.(map[string]any); ok {
					appendEdit(em)
				}
			}
		}
		if b.Len() == 0 {
			appendEdit(input)
		}
		return b.String()
	default:
		return ""
	}
}

// extractKimiWebToolDiff extracts a redacted, bounded unified diff from a
// succeeded Kimi Web tool_call item (WriteFile, StrReplaceFile, or explicit
// diff/display blocks). Callers MUST only invoke this for succeeded tool calls.
func extractKimiWebToolDiff(item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	if rawDiff, ok := item["diff"].(string); ok && strings.TrimSpace(rawDiff) != "" {
		return redactAndBoundKimiDiff(rawDiff)
	}
	if display, ok := item["display"].([]any); ok {
		if d := extractDiffBlocksFromSlice(display); d != "" {
			return redactAndBoundKimiDiff(d)
		}
	}
	if content, ok := item["content"].([]any); ok {
		if d := extractDiffBlocksFromSlice(content); d != "" {
			return redactAndBoundKimiDiff(d)
		}
	}
	name, _ := item["name"].(string)
	inMap := decodeKimiToolInputMap(item["input"], item["input_text"])
	if d := synthesizeEditToolDiff(name, inMap); d != "" {
		return redactAndBoundKimiDiff(d)
	}
	return "", false
}

// extractKimiACPToolDiff extracts a redacted, bounded unified diff from a
// succeeded Kimi ACP tool_call/tool_call_update payload (ACP diff content
// blocks or WriteFile/StrReplaceFile rawInput fallback).
func extractKimiACPToolDiff(upd map[string]any) (string, bool) {
	if upd == nil {
		return "", false
	}
	if content, ok := upd["content"].([]any); ok {
		if d := extractDiffBlocksFromSlice(content); d != "" {
			return redactAndBoundKimiDiff(d)
		}
	}
	name, _ := upd["name"].(string)
	if name == "" {
		name, _ = upd["title"].(string)
	}
	inMap := decodeKimiToolInputMap(upd["rawInput"], upd["input"])
	if d := synthesizeEditToolDiff(name, inMap); d != "" {
		return redactAndBoundKimiDiff(d)
	}
	return "", false
}
