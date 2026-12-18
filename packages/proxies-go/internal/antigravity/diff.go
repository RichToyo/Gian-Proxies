package antigravity

import (
	"fmt"
	"strings"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const maxDiffLines = 1500

// RenderUnifiedDiff builds a unified diff between oldText and newText for path,
// redacting sensitive tokens and clamping output to MaxDiffUTF8Bytes (8 MiB).
func RenderUnifiedDiff(path string, oldText, newText string) (string, bool) {
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", path, path)

	if len(oldLines) > maxDiffLines || len(newLines) > maxDiffLines {
		fmt.Fprintf(&sb, "@@ -1,%d +1,%d @@\n", len(oldLines), len(newLines))
		for _, l := range oldLines {
			sb.WriteString("-")
			sb.WriteString(l)
			sb.WriteByte('\n')
		}
		for _, l := range newLines {
			sb.WriteString("+")
			sb.WriteString(l)
			sb.WriteByte('\n')
		}
	} else {
		// Simple LCS diff for clean unified hunks.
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

	out := proxysdk.RedactSensitiveText(sb.String())
	if len(out) > proxysdk.MaxDiffUTF8Bytes {
		return proxysdk.TruncateUTF8Bytes(out, proxysdk.MaxDiffUTF8Bytes), true
	}
	return out, false
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}
