package antigravity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestTranslateNativeConfig_ThinkingOnlySwitchesProjectedSiblingVariant(t *testing.T) {
	rawOpts, err := json.Marshal([]map[string]any{
		{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"},
		{"value": "gemini-3-pro-medium", "name": "Gemini 3 Pro (Medium)"},
		{"value": "gemini-3-pro-high", "name": "Gemini 3 Pro (High)"},
		{"value": "claude-sonnet-4-medium", "name": "Claude Sonnet 4 (Medium)"},
	})
	if err != nil {
		t.Fatalf("marshal options: %v", err)
	}
	native := []ACPConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: "gemini-3-pro-low",
		Options:      rawOpts,
	}}

	t.Run("thinking_only_selects_sibling_variant_in_same_family", func(t *testing.T) {
		assignments, err := TranslateNativeConfig(native, proxysdk.ConfigMap{
			"thinking": "high",
		})
		if err != nil {
			t.Fatalf("expected thinking-only update to succeed, got error: %v", err)
		}
		if len(assignments) != 1 || assignments[0].ConfigID != "model" || assignments[0].Value != "gemini-3-pro-high" {
			t.Fatalf("unexpected assignments: %+v", assignments)
		}
	})

	t.Run("thinking_only_with_unsupported_level_for_current_family_fails", func(t *testing.T) {
		_, err := TranslateNativeConfig(native, proxysdk.ConfigMap{
			"thinking": "max",
		})
		if err == nil || !strings.Contains(err.Error(), "not advertised for selected model family") {
			t.Fatalf("expected unsupported family thinking error, got: %v", err)
		}
	})

	t.Run("explicit_conflicting_native_variant_still_rejected", func(t *testing.T) {
		_, err := TranslateNativeConfig(native, proxysdk.ConfigMap{
			"model":    "gemini-3-pro-low",
			"thinking": "high",
		})
		if err == nil || !strings.Contains(err.Error(), "Model variant conflicts with Thinking level.") {
			t.Fatalf("expected variant conflict error, got: %v", err)
		}
	})

	t.Run("explicit_matching_native_variant_succeeds", func(t *testing.T) {
		assignments, err := TranslateNativeConfig(native, proxysdk.ConfigMap{
			"model":    "gemini-3-pro-low",
			"thinking": "low",
		})
		if err != nil {
			t.Fatalf("expected matching native variant to succeed, got error: %v", err)
		}
		if len(assignments) != 1 || assignments[0].ConfigID != "model" || assignments[0].Value != "gemini-3-pro-low" {
			t.Fatalf("unexpected assignments: %+v", assignments)
		}
	})

	t.Run("explicit_family_and_thinking_succeeds", func(t *testing.T) {
		assignments, err := TranslateNativeConfig(native, proxysdk.ConfigMap{
			"model":    "gemini-3-pro",
			"thinking": "medium",
		})
		if err != nil {
			t.Fatalf("expected family+thinking to succeed, got error: %v", err)
		}
		if len(assignments) != 1 || assignments[0].ConfigID != "model" || assignments[0].Value != "gemini-3-pro-medium" {
			t.Fatalf("unexpected assignments: %+v", assignments)
		}
	})
}

func TestShouldRefreshConfigOnTurnError_RecognizesThinkingLevel(t *testing.T) {
	rawOpts, err := json.Marshal([]map[string]any{
		{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"},
	})
	if err != nil {
		t.Fatalf("marshal options: %v", err)
	}
	hydratedOpts := []ACPConfigOption{{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: "gemini-3-pro-low",
		Options:      rawOpts,
	}}
	cfg := proxysdk.ConfigMap{"thinking_level": "high"}

	for _, key := range []string{"model", "mode", "thinking", "thought_level", "thinking_level"} {
		domErr := proxysdk.ErrConfigValueInvalid(`Unknown config id "` + key + `".`)
		if !shouldRefreshConfigOnTurnError(hydratedOpts, cfg, domErr) {
			t.Fatalf("expected unknown config id %q to trigger config refresh", key)
		}
	}

	unrelatedErr := proxysdk.ErrConfigValueInvalid(`Unknown config id "unrelated_option".`)
	if shouldRefreshConfigOnTurnError(hydratedOpts, cfg, unrelatedErr) {
		t.Fatalf("expected unrelated unknown config id not to trigger config refresh")
	}
}
