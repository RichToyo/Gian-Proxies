package grok

import (
	"encoding/json"
	"testing"
)

func TestQuotaNegativeReset(t *testing.T) {
	if _, _, err := NormalizeGrokOfficialQuota(json.RawMessage(`{"config":{"creditUsagePercent":50,"billingPeriodEnd":"1969-12-31T23:59:59Z"}}`)); err == nil {
		t.Fatal("accepted negative reset")
	}
}
