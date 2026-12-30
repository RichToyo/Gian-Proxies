package claude

import (
	"math"
	"strings"
	"testing"
)

func TestQuotaMalformedFields(t *testing.T) {
	for name, input := range map[string]any{
		"NaN":        map[string]any{"five_hour": map[string]any{"utilization": math.NaN()}},
		"control":    map[string]any{"model_scoped": []any{map[string]any{"display_name": "bad\nname"}}},
		"long label": map[string]any{"model_scoped": []any{map[string]any{"display_name": strings.Repeat("x", 250)}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeClaudeOfficialQuota(input); err == nil {
				t.Fatal("accepted invalid quota")
			}
		})
	}
}
