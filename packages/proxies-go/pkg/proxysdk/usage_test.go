package proxysdk

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestUsageWireKeepsStrictConversation(t *testing.T) {
	c := &ConversationUsage{Mode: "delta", CacheWriteTokens: Int64Ptr(5), ReasoningTokens: Int64Ptr(1)}
	for _, params := range []any{
		TurnNotificationParams{Data: UsageUpdatedData{Conversation: c}},
		map[string]any{"data": map[string]any{"conversation": c}},
	} {
		var buf bytes.Buffer
		if err := NewFrameWriter(&buf, 4096, nil).WriteNotification(NotifyUsageUpdated, params); err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Params     json.RawMessage
			Extensions map[string]struct{ Payload map[string]int }
		}
		if err := json.Unmarshal(buf.Bytes(), &frame); err != nil {
			t.Fatal(err)
		}
		extra := frame.Extensions["io.gian.usage"].Payload
		if bytes.Contains(frame.Params, []byte("cacheWriteTokens")) || extra["cacheWriteTokens"] != 5 || extra["reasoningTokens"] != 1 {
			t.Fatal(buf.String())
		}
	}
}

func TestPromptUsage(t *testing.T) {
	for _, tc := range []struct {
		raw          string
		input, total int64
	}{
		{`{"usage":{"inputTokens":100,"outputTokens":50,"cachedReadTokens":20,"cachedWriteTokens":10,"thoughtTokens":15,"totalTokens":195}}`, 130, 195},
		{`{"usage":{"inputTokens":100,"outputTokens":50,"cachedReadTokens":20,"cachedWriteTokens":10,"totalTokens":150}}`, 100, 150},
		{`{"usage":{"input_other":100,"output":50,"input_cache_read":20,"input_cache_creation":10}}`, 130, 180},
		{`{"usage":{"input_tokens":100,"output_tokens":50,"cache_read_tokens":20,"cache_write_tokens":10}}`, 130, 180},
	} {
		got := PromptUsage([]byte(tc.raw))
		if got == nil || got.Mode != "delta" || *got.TotalTokens != tc.total || *got.InputTokens != tc.input ||
			*got.OutputTokens != 50 || *got.CachedInputTokens != 20 || *got.CacheWriteTokens != 10 {
			t.Fatalf("%s: unexpected usage %+v", tc.raw, got)
		}
	}
	for _, raw := range []string{`{"usage":{"used":999}}`, `{"usage":{"inputTokens":-1}}`, `{"usage":{"outputTokens":1.5}}`} {
		if PromptUsage([]byte(raw)) != nil {
			t.Fatalf("unexpected delta for %s", raw)
		}
	}
}
