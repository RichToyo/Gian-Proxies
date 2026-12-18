package proxysdk

import "unicode/utf8"

// TruncateUTF8Bytes returns the longest prefix of s whose UTF-8 byte length is
// at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// TruncateUTF8TailBytes returns the longest suffix of s whose UTF-8 byte length
// is at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8TailBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
