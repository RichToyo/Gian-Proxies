package minimax

import (
	"encoding/json"
	"fmt"
	"strings"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const maxDiffLines = 1500

type diffItem struct {
	Path    string
	OldText *string
	NewText string
}

// renderUnifiedDiff renders a unified diff between oldText and newText for path,
// redacting sensitive tokens via sdk.RedactToolText and clamping to MaxDiffUTF8Bytes.
func renderUnifiedDiff(path, oldText, newText string) (string, bool) {
	oldLines := splitDiffLines(oldText)
	newLines := splitDiffLines(newText)

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", path, path)

	if len(oldLines) > maxDiffLines || len(newLines) > maxDiffLines {
		fmt.Fprintf(&sb, "@@ -1,%d +1,%d @@\n", len(oldLines), len(newLines))
		for _, l := range oldLines {
			sb.WriteByte('-')
			sb.WriteString(l)
			sb.WriteByte('\n')
		}
		for _, l := range newLines {
			sb.WriteByte('+')
			sb.WriteString(l)
			sb.WriteByte('\n')
		}
	} else {
		m, n := len(oldLines), len(newLines)
		dp := make([][]int, m+1)
		for i := range dp {
			dp[i] = make([]int, n+1)
		}
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				if oldLines[i] == newLines[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		fmt.Fprintf(&sb, "@@ -1,%d +1,%d @@\n", m, n)
		i, j := 0, 0
		for i < m && j < n {
			if oldLines[i] == newLines[j] {
				sb.WriteByte(' ')
				sb.WriteString(oldLines[i])
				sb.WriteByte('\n')
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				sb.WriteByte('-')
				sb.WriteString(oldLines[i])
				sb.WriteByte('\n')
				i++
			} else {
				sb.WriteByte('+')
				sb.WriteString(newLines[j])
				sb.WriteByte('\n')
				j++
			}
		}
		for ; i < m; i++ {
			sb.WriteByte('-')
			sb.WriteString(oldLines[i])
			sb.WriteByte('\n')
		}
		for ; j < n; j++ {
			sb.WriteByte('+')
			sb.WriteString(newLines[j])
			sb.WriteByte('\n')
		}
	}

	out := sdk.RedactToolText(sb.String())
	if len(out) > sdk.MaxDiffUTF8Bytes {
		return sdk.TruncateUTF8Bytes(out, sdk.MaxDiffUTF8Bytes), true
	}
	return out, false
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func extractDiffItems(rawContent []byte) []diffItem {
	if len(rawContent) == 0 {
		return nil
	}
	var blocks []map[string]any
	if err := json.Unmarshal(rawContent, &blocks); err != nil {
		return nil
	}
	var out []diffItem
	for _, blk := range blocks {
		if blk["type"] != "diff" {
			continue
		}
		path, _ := blk["path"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		newText, _ := blk["newText"].(string)
		var oldPtr *string
		if oldStr, ok := blk["oldText"].(string); ok {
			oldPtr = &oldStr
		}
		out = append(out, diffItem{Path: path, OldText: oldPtr, NewText: newText})
	}
	return out
}

func buildDiffUpdated(callID string, items []diffItem) (sdk.DiffUpdatedData, bool) {
	if len(items) == 0 {
		return sdk.DiffUpdatedData{}, false
	}
	var combined strings.Builder
	files := make([]sdk.DiffFileEntry, 0, len(items))
	anyTrunc := false
	for _, item := range items {
		oldStr := ""
		fileStatus := "added"
		if item.OldText != nil {
			oldStr = *item.OldText
			fileStatus = "modified"
		}
		u, trunc := renderUnifiedDiff(item.Path, oldStr, item.NewText)
		if trunc {
			anyTrunc = true
		}
		combined.WriteString(u)
		files = append(files, sdk.DiffFileEntry{Path: sdk.RedactToolText(item.Path), Status: fileStatus})
	}
	diffStr := combined.String()
	if len(diffStr) > sdk.MaxDiffUTF8Bytes {
		diffStr = sdk.TruncateUTF8Bytes(diffStr, sdk.MaxDiffUTF8Bytes)
		anyTrunc = true
	}
	return sdk.DiffUpdatedData{
		DiffID:    "diff:" + callID,
		Diff:      diffStr,
		Truncated: anyTrunc,
		Files:     files,
	}, true
}
