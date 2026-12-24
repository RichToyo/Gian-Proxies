package proxysdk

import "encoding/json"

// Protocol 2.x conversation objects are strict. Keep supplemental counters
// in a versioned extension so older Hosts still accept the notification.
func usageExtensions(params any) map[string]any {
	var data any
	switch p := params.(type) {
	case TurnNotificationParams:
		data = p.Data
	case SessionNotificationParams:
		data = p.Data
	case map[string]any:
		data = p["data"]
	}
	var c *ConversationUsage
	switch d := data.(type) {
	case UsageUpdatedData:
		c = d.Conversation
	case map[string]any:
		c, _ = d["conversation"].(*ConversationUsage)
	}
	if c == nil || (c.CacheWriteTokens == nil && c.ReasoningTokens == nil) {
		return nil
	}
	return map[string]any{"io.gian.usage": map[string]any{
		"schemaVersion": 1,
		"payload":       map[string]any{"cacheWriteTokens": c.CacheWriteTokens, "reasoningTokens": c.ReasoningTokens},
	}}
}

// PromptUsage extracts consumption, never context occupancy. ACP implementations
// may include cache or reasoning in their headline counts; prefer the native total.
func PromptUsage(result json.RawMessage) *ConversationUsage {
	// Usage can also contain non-integer metadata such as a cost object.
	var envelope struct {
		Usage map[string]json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(result, &envelope) != nil {
		return nil
	}
	return TokenDelta(envelope.Usage)
}

func TokenDelta(fields map[string]json.RawMessage) *ConversationUsage {
	var invalid bool
	get := func(names ...string) *int64 {
		for _, name := range names {
			if raw := fields[name]; raw != nil && string(raw) != "null" {
				var n int64
				if json.Unmarshal(raw, &n) != nil || n < 0 || n > 1<<53-1 {
					invalid = true
					return nil
				}
				return &n
			}
		}
		return nil
	}
	in := get("inputTokens", "input_tokens", "input_other")
	out := get("outputTokens", "output_tokens", "output")
	read := get("cachedReadTokens", "cache_read_tokens", "input_cache_read")
	write := get("cachedWriteTokens", "cache_write_tokens", "input_cache_creation")
	thought := get("thoughtTokens", "thinking_tokens")
	total := get("totalTokens", "total_tokens")
	if invalid || (total == nil && in == nil && out == nil && read == nil && write == nil && thought == nil) {
		return nil
	}
	value := func(n *int64) int64 {
		if n == nil {
			return 0
		}
		return *n
	}
	base := value(in) + value(out)
	cache := value(read) + value(write)
	if total == nil {
		total = Int64Ptr(base + cache + value(thought))
	}
	if *total > 1<<53-1 || *total < value(read) {
		return nil
	}
	if in != nil && *total >= base+cache && *total != base+value(thought) {
		in = Int64Ptr(*in + cache)
	}
	return &ConversationUsage{Mode: "delta", InputTokens: in, OutputTokens: out, CachedInputTokens: read,
		CacheWriteTokens: write, ReasoningTokens: thought, TotalTokens: total}
}
