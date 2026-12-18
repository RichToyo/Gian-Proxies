package dsh

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestDSH_P1_2_UTF8SafeTruncation(t *testing.T) {
	t.Run("boundActivityString_preserves_utf8_at_boundary", func(t *testing.T) {
		const limit = proxysdk.MaxActivityJSONBytes - 4096
		// Place a 3-byte rune (\u20ac) and 4-byte rune (\U0001f680) straddling limit.
		for offset := 1; offset <= 3; offset++ {
			s := strings.Repeat("a", limit-offset) + "\u20ac\u2603\U0001f680tail"
			got := boundActivityString(s)
			if len(got) > limit {
				t.Fatalf("offset=%d: length %d exceeds limit %d", offset, len(got), limit)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("DSH-P1-2 violation: boundActivityString produced invalid UTF-8 at offset=%d", offset)
			}
		}
	})

	t.Run("boundActivityPayload_preview_preserves_utf8", func(t *testing.T) {
		// Construct a payload > 1 MiB whose serialized JSON has multi-byte runes
		// straddling byte 2048.
		prefix := strings.Repeat("x", 2030)
		multi := strings.Repeat("\u20ac\u2603\U0001f680", 120000)
		val, truncated := boundActivityPayload(map[string]any{"body": prefix + multi})
		if !truncated {
			t.Fatal("expected oversized payload to be truncated")
		}
		m, ok := val.(map[string]any)
		if !ok {
			t.Fatalf("expected truncated summary map, got %T", val)
		}
		preview, ok := m["preview"].(string)
		if !ok {
			t.Fatalf("expected string preview, got %T", m["preview"])
		}
		if len(preview) > 2048 {
			t.Fatalf("preview len %d exceeds 2048", len(preview))
		}
		if !utf8.ValidString(preview) {
			t.Fatalf("DSH-P1-2 violation: boundActivityPayload preview contains invalid UTF-8")
		}
	})

	t.Run("boundUTF8_small_and_medium_limits_preserve_utf8", func(t *testing.T) {
		sample := "\u20ac\u2603\U0001f680hello-world"
		for _, maxB := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10} {
			got := boundUTF8(sample, maxB)
			if !utf8.ValidString(got) {
				t.Fatalf("DSH-P1-2 violation: boundUTF8(maxBytes=%d) produced invalid UTF-8: %q", maxB, got)
			}
			if len(got) > maxB {
				t.Fatalf("boundUTF8(maxBytes=%d) length %d exceeds limit", maxB, len(got))
			}
		}
	})
}
