package pi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const maxPiDiffBytes = 4 * 1024 * 1024

var (
	piServerNameRe   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	piControlCharsRe = regexp.MustCompile(`[\x00-\x1F\x7F]`)
)

func sanitizeSessionName(raw string) string {
	clean := strings.TrimSpace(piControlCharsRe.ReplaceAllString(raw, " "))
	if clean == "" {
		return ""
	}
	if utf8.RuneCountInString(clean) > sdk.MaxSessionNameCodePoints {
		runes := []rune(clean)
		clean = strings.TrimSpace(string(runes[:sdk.MaxSessionNameCodePoints]))
	}
	return clean
}

func validatePiHostServices(services []sdk.HostServiceDescriptor) error {
	if len(services) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(services))
	for _, svc := range services {
		if !piServerNameRe.MatchString(svc.ID) {
			return invalid()
		}
		norm := strings.ReplaceAll(svc.ID, "-", "_")
		if seen[norm] {
			return invalid()
		}
		if svc.Protocol != "mcp" || svc.Transport.Type != "streamable-http" || strings.TrimSpace(svc.Transport.URL) == "" {
			return invalid()
		}
		parsed, err := url.Parse(svc.Transport.URL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return invalid()
		}
		seen[norm] = true
	}
	return nil
}

// writePiMCPExtension writes a private 0700/0600 temporary Pi extension module
// registering Host Streamable HTTP MCP services via pi.registerMcpServer(...).
// Errors never include header values or bearer credentials.
func writePiMCPExtension(services []sdk.HostServiceDescriptor) (string, string, error) {
	if len(services) == 0 {
		return "", "", nil
	}
	dir, err := os.MkdirTemp("", "gian-pi-mcp-*")
	if err != nil {
		return "", "", sdk.ErrRuntimeError("Failed to prepare temporary Pi MCP directory.", true)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", sdk.ErrRuntimeError("Failed to secure temporary Pi MCP directory.", true)
	}

	var script strings.Builder
	script.WriteString("export default function(pi) {\n")
	for _, svc := range services {
		cfg := map[string]any{
			"url":      svc.Transport.URL,
			"exposure": "direct",
		}
		if len(svc.Transport.Headers) > 0 {
			hdrs := make(map[string]string, len(svc.Transport.Headers))
			for k, v := range svc.Transport.Headers {
				hdrs[k] = v
			}
			cfg["headers"] = hdrs
		}
		nameJSON, err1 := json.Marshal(svc.ID)
		cfgJSON, err2 := json.Marshal(cfg)
		if err1 != nil || err2 != nil {
			_ = os.RemoveAll(dir)
			return "", "", sdk.ErrRuntimeError("Failed to encode Pi MCP server registration.", false)
		}
		fmt.Fprintf(&script, "  pi.registerMcpServer(%s, %s);\n", string(nameJSON), string(cfgJSON))
	}
	script.WriteString("}\n")

	extPath := filepath.Join(dir, "register-mcp.js")
	f, err := os.OpenFile(extPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", sdk.ErrRuntimeError("Failed to create temporary Pi MCP extension.", true)
	}
	_, writeErr := f.WriteString(script.String())
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", sdk.ErrRuntimeError("Failed to write temporary Pi MCP extension.", true)
	}
	return dir, extPath, nil
}

func buildPiLaunchArgs(profile sdk.ToolProfile, services []sdk.HostServiceDescriptor, mcpExtPath string) []string {
	args := []string{"--mode", "rpc"}
	if profile == sdk.HostOnly {
		args = append(args,
			"--no-extensions",
			"--no-skills",
			"--no-prompt-templates",
			"--no-context-files",
		)
		if len(services) == 0 || mcpExtPath == "" {
			args = append(args, "--no-tools", "--no-mcp")
			return args
		}
		patterns := make([]string, 0, len(services))
		for _, svc := range services {
			safeServer := strings.ReplaceAll(svc.ID, "-", "_")
			patterns = append(patterns, "mcp__"+safeServer+"__*")
		}
		args = append(args,
			"--no-builtin-tools",
			"-e", "builtin:mcp",
			"-e", mcpExtPath,
			"--tools", strings.Join(patterns, ","),
		)
		return args
	}
	if mcpExtPath != "" {
		args = append(args, "-e", mcpExtPath)
	}
	return args
}

type piUsage struct {
	Input       *int64 `json:"input"`
	Output      *int64 `json:"output"`
	CacheRead   *int64 `json:"cacheRead"`
	CacheWrite  *int64 `json:"cacheWrite"`
	Reasoning   *int64 `json:"reasoning"`
	TotalTokens *int64 `json:"totalTokens"`
}

type piUsageTotals struct {
	input      int64
	output     int64
	cacheRead  int64
	cacheWrite int64
	reasoning  int64
	total      int64
}

type piSessionStats struct {
	SessionID     string `json:"sessionId"`
	TotalMessages int    `json:"totalMessages"`
	Tokens        *struct {
		Input      *int64 `json:"input"`
		Output     *int64 `json:"output"`
		CacheRead  *int64 `json:"cacheRead"`
		CacheWrite *int64 `json:"cacheWrite"`
		Total      *int64 `json:"total"`
	} `json:"tokens"`
	ContextUsage *struct {
		Tokens        *int64 `json:"tokens"`
		ContextWindow *int64 `json:"contextWindow"`
	} `json:"contextUsage"`
}

func nonNegValue(p *int64) int64 {
	if p == nil || *p < 0 {
		return 0
	}
	return *p
}

func positiveWindowPtr(window int64) *int64 {
	if window <= 0 {
		return nil
	}
	v := window
	return &v
}

func buildPiSessionStatsUsage(stats piSessionStats) (sdk.UsageUpdatedData, bool) {
	var data sdk.UsageUpdatedData
	hasAny := false

	if stats.ContextUsage != nil {
		data.HasContext = true
		hasAny = true
		if stats.ContextUsage.Tokens != nil && *stats.ContextUsage.Tokens >= 0 {
			var window *int64
			if stats.ContextUsage.ContextWindow != nil && *stats.ContextUsage.ContextWindow > 0 {
				w := *stats.ContextUsage.ContextWindow
				window = &w
			}
			data.Context = &sdk.ContextUsage{
				Used:   *stats.ContextUsage.Tokens,
				Window: window,
			}
		}
	}

	if t := stats.Tokens; t != nil && (t.Input != nil || t.Output != nil || t.CacheRead != nil || t.CacheWrite != nil || t.Total != nil) {
		rawIn := nonNegValue(t.Input)
		out := nonNegValue(t.Output)
		cacheRead := nonNegValue(t.CacheRead)
		cacheWrite := nonNegValue(t.CacheWrite)
		inTotal := rawIn + cacheRead + cacheWrite
		total := nonNegValue(t.Total)
		if t.Total == nil {
			total = inTotal + out
		}
		if total < inTotal+out {
			total = inTotal + out
		}
		conv := &sdk.ConversationUsage{
			Mode:              "absolute",
			InputTokens:       sdk.Int64Ptr(inTotal),
			OutputTokens:      sdk.Int64Ptr(out),
			CachedInputTokens: sdk.Int64Ptr(cacheRead),
			TotalTokens:       sdk.Int64Ptr(total),
		}
		if cacheWrite > 0 {
			conv.CacheWriteTokens = sdk.Int64Ptr(cacheWrite)
		}
		data.Conversation = conv
		hasAny = true
	}

	return data, hasAny
}

func buildPiDiffUpdate(toolCallID, toolName string, rawArgs, rawResult json.RawMessage) (sdk.DiffUpdatedData, bool) {
	kind := strings.ToLower(strings.TrimSpace(toolName))
	if kind != "edit" && kind != "write" {
		return sdk.DiffUpdatedData{}, false
	}

	var args map[string]any
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &args)
	}
	filePath, _ := args["path"].(string)

	var resultObj struct {
		Details struct {
			Patch string `json:"patch"`
			Diff  string `json:"diff"`
		} `json:"details"`
	}
	if len(rawResult) > 0 {
		_ = json.Unmarshal(rawResult, &resultObj)
	}

	rawDiff := resultObj.Details.Patch
	if strings.TrimSpace(rawDiff) == "" {
		rawDiff = resultObj.Details.Diff
	}

	status := "modified"
	if kind == "write" {
		status = "added"
	}

	if strings.TrimSpace(rawDiff) == "" && args != nil {
		switch kind {
		case "edit":
			rawDiff = synthesizePiEditDiff(filePath, args)
		case "write":
			if content, ok := args["content"].(string); ok {
				rawDiff = synthesizePiWriteDiff(filePath, content)
			}
		}
	}

	if strings.TrimSpace(rawDiff) == "" {
		return sdk.DiffUpdatedData{}, false
	}

	safeDiff := sdk.RedactToolText(rawDiff)
	truncated := false
	if len(safeDiff) > maxPiDiffBytes {
		safeDiff = sdk.TruncateUTF8Bytes(safeDiff, maxPiDiffBytes)
		truncated = true
	}

	var files []sdk.DiffFileEntry
	if strings.TrimSpace(filePath) != "" {
		safePath := sdk.TruncateUTF8Bytes(sdk.RedactToolText(filePath), 4096)
		if strings.TrimSpace(safePath) != "" {
			files = []sdk.DiffFileEntry{{Path: safePath, Status: status}}
		}
	}

	diffID := toolCallID
	if diffID == "" {
		diffID = sdk.NewUUID()
	}
	return sdk.DiffUpdatedData{
		DiffID:    diffID,
		Diff:      safeDiff,
		Truncated: truncated,
		Files:     files,
	}, true
}

func splitPiDiffLines(text string) []string {
	if text == "" {
		return nil
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
}

func synthesizePiEditDiff(filePath string, args map[string]any) string {
	var pairs [][2]string
	if rawEdits, ok := args["edits"].([]any); ok {
		for _, re := range rawEdits {
			em, _ := re.(map[string]any)
			if em == nil {
				continue
			}
			oldText, _ := em["oldText"].(string)
			newText, _ := em["newText"].(string)
			if oldText != "" || newText != "" {
				pairs = append(pairs, [2]string{oldText, newText})
			}
		}
	}
	if len(pairs) == 0 {
		oldText, _ := args["oldText"].(string)
		newText, _ := args["newText"].(string)
		if oldText != "" || newText != "" {
			pairs = append(pairs, [2]string{oldText, newText})
		}
	}
	if len(pairs) == 0 {
		return ""
	}
	label := filePath
	if label == "" {
		label = "file"
	}
	var b strings.Builder
	b.WriteString("--- a/" + label + "\n")
	b.WriteString("+++ b/" + label + "\n")
	for _, pair := range pairs {
		oldLines := splitPiDiffLines(pair[0])
		newLines := splitPiDiffLines(pair[1])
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

func synthesizePiWriteDiff(filePath, content string) string {
	label := filePath
	if label == "" {
		label = "file"
	}
	var b strings.Builder
	b.WriteString("--- /dev/null\n")
	b.WriteString("+++ b/" + label + "\n")
	newLines := splitPiDiffLines(content)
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
