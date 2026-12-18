package proxysdk

import (
	"testing"
	"unicode/utf8"
)

func TestTruncateUTF8Bytes(t *testing.T) {
	// 1-byte ASCII + 2-byte Latin + 3-byte multibyte + 4-byte emoji.
	sample := "a\u00e9\u20ac\u2603\U0001f680z"
	for limit := 0; limit <= len(sample)+2; limit++ {
		got := TruncateUTF8Bytes(sample, limit)
		if len(got) > limit {
			t.Fatalf("limit=%d: len(got)=%d exceeds limit", limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("limit=%d: got invalid UTF-8 %q", limit, got)
		}
		if limit < len(sample) && sample[:len(got)] != got {
			t.Fatalf("limit=%d: got %q is not a prefix of %q", limit, got, sample)
		}
	}
	if got := TruncateUTF8Bytes(sample, -5); got != "" {
		t.Fatalf("expected empty for negative limit, got %q", got)
	}
	// Exact rune boundaries: 'a'(1) + '\u00e9'(2) = 3, + '\u20ac'(3) = 6.
	if got := TruncateUTF8Bytes(sample, 4); got != "a\u00e9" {
		t.Fatalf("limit=4: expected %q, got %q", "a\u00e9", got)
	}
	if got := TruncateUTF8Bytes(sample, 5); got != "a\u00e9" {
		t.Fatalf("limit=5: expected %q, got %q", "a\u00e9", got)
	}
	if got := TruncateUTF8Bytes(sample, 6); got != "a\u00e9\u20ac" {
		t.Fatalf("limit=6: expected %q, got %q", "a\u00e9\u20ac", got)
	}
}

func TestTruncateUTF8TailBytes(t *testing.T) {
	sample := "a\u00e9\u20ac\u2603\U0001f680z"
	for limit := 0; limit <= len(sample)+2; limit++ {
		got := TruncateUTF8TailBytes(sample, limit)
		if len(got) > limit {
			t.Fatalf("limit=%d: len(got)=%d exceeds limit", limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("limit=%d: got invalid UTF-8 %q", limit, got)
		}
		if limit < len(sample) && sample[len(sample)-len(got):] != got {
			t.Fatalf("limit=%d: got %q is not a suffix of %q", limit, got, sample)
		}
	}
	// Tail: '\U0001f680'(4) + 'z'(1) = 5 bytes.
	if got := TruncateUTF8TailBytes(sample, 4); got != "z" {
		t.Fatalf("limit=4: expected %q, got %q", "z", got)
	}
	if got := TruncateUTF8TailBytes(sample, 5); got != "\U0001f680z" {
		t.Fatalf("limit=5: expected %q, got %q", "\U0001f680z", got)
	}
}
