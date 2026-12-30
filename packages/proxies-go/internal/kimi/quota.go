package kimi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// ReadOfficialQuota implements gian.proxy/2.3 account.quota.read for Kimi Code.
func ReadOfficialQuota(
	ctx context.Context,
	web *WebRuntime,
	getenv func(string) string,
	params proxysdk.QuotaReadParams,
) proxysdk.QuotaReadResult {
	if getenv == nil {
		getenv = os.Getenv
	}
	if !proxysdk.HasBoundQuotaHome(getenv, "KIMI_CODE_HOME") {
		return quotaState("unsupported", nil, nil)
	}
	if params.Provider != nil && *params.Provider != "" && *params.Provider != "managed:kimi-code" {
		return quotaState("excluded", nil, nil)
	}

	reqJSON := func(path string) (map[string]any, string) {
		reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		raw, err := web.Request(reqCtx, http.MethodGet, path, nil, nil, 8*time.Second)
		if err != nil {
			var domain *proxysdk.DomainError
			if errors.As(err, &domain) && domain.Details["httpStatus"] == http.StatusTooManyRequests {
				return nil, "rate_limited"
			}
			if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
				return nil, "timeout"
			}
			return nil, "unavailable"
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil || m == nil {
			return nil, "invalid_response"
		}
		return m, ""
	}

	authObj, code := reqJSON("/api/v1/auth")
	if code != "" {
		return quotaFailure(code, nil)
	}
	managed, _ := authObj["managed_provider"].(map[string]any)
	authenticated := managed != nil && managed["name"] == "managed:kimi-code" && managed["status"] == "authenticated"

	cfgObj, code := reqJSON("/api/v1/config")
	if code != "" {
		return quotaFailure(code, nil)
	}
	modelName := ""
	if params.Model != nil && *params.Model != "" {
		modelName = *params.Model
	} else if defM, ok := cfgObj["default_model"].(string); ok {
		modelName = defM
	}

	provider := ""
	if modelsMap, ok := cfgObj["models"].(map[string]any); ok && modelName != "" {
		if mEntry, ok := modelsMap[modelName].(map[string]any); ok {
			provider, _ = mEntry["provider"].(string)
		}
	}
	if provider == "" {
		modelsObj, code := reqJSON("/api/v1/models")
		if code != "" {
			return quotaFailure(code, nil)
		}
		items, _ := modelsObj["items"].([]any)
		foundProviders := make(map[string]bool)
		for _, item := range items {
			m, _ := item.(map[string]any)
			if m == nil {
				continue
			}
			if m["model"] == modelName || m["id"] == modelName {
				if p, ok := m["provider"].(string); ok && p != "" {
					foundProviders[p] = true
				}
			}
		}
		if len(foundProviders) != 1 {
			if authenticated {
				return quotaState("unsupported", nil, nil)
			}
			return quotaState("auth_required", nil, nil)
		}
		for p := range foundProviders {
			provider = p
		}
	}
	if provider == "" {
		return quotaState("unsupported", nil, nil)
	}
	if provider != "managed:kimi-code" {
		return quotaState("excluded", nil, nil)
	}
	if !authenticated {
		return quotaState("auth_required", nil, nil)
	}

	userInfoObj, code := reqJSON("/api/v1/oauth/userinfo?provider=managed:kimi-code")
	if code != "" {
		return quotaFailure(code, nil)
	}
	if userInfoObj["kind"] != "ok" {
		return quotaFailure("unavailable", nil)
	}
	ui, _ := userInfoObj["userInfo"].(map[string]any)
	rawUID := any(nil)
	if ui != nil {
		rawUID = ui["userId"]
	}
	switch uid := rawUID.(type) {
	case string:
		if uid == "" {
			return quotaState("unsupported", nil, nil)
		}
	case float64:
		if uid < 0 || uid != float64(int64(uid)) {
			return quotaState("unsupported", nil, nil)
		}
		rawUID = int64(uid)
	default:
		return quotaState("unsupported", nil, nil)
	}

	rev, err := proxysdk.QuotaIdentity([]any{"kimi", getenv("KIMI_CODE_HOME"), rawUID}, params.IdentityNonce)
	if err != nil {
		return quotaFailure("invalid_response", nil)
	}

	usageObj, code := reqJSON("/api/v1/oauth/usage?provider=managed:kimi-code")
	if code != "" {
		return quotaFailure(code, &rev)
	}
	windows, balances, errCode := NormalizeKimiOfficialQuota(usageObj)
	if errCode != "" {
		if errCode == "auth_required" {
			return quotaState("auth_required", &rev, nil)
		}
		return quotaFailure(errCode, &rev)
	}
	return proxysdk.QuotaReadResult{
		Status:       "ready",
		AuthRevision: &rev,
		Error:        nil,
		Windows:      windows,
		Balances:     balances,
	}
}

var quotaCurrencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// NormalizeKimiOfficialQuota parses Kimi's `/api/v1/oauth/usage` payload into
// canonical windows and wallet balances.
func NormalizeKimiOfficialQuota(raw map[string]any) ([]proxysdk.QuotaWindow, []proxysdk.QuotaBalance, string) {
	if raw == nil {
		return nil, nil, "invalid_response"
	}
	kind, _ := raw["kind"].(string)
	if kind != "ok" {
		if kind == "error" {
			if st, ok := raw["status"].(float64); ok {
				if int(st) == 401 {
					return nil, nil, "auth_required"
				}
				if int(st) == 429 {
					return nil, nil, "rate_limited"
				}
			}
		}
		return nil, nil, "invalid_response"
	}
	quota, _ := raw["quota"].(map[string]any)
	usages, _ := quota["usages"].(map[string]any)

	windows := []proxysdk.QuotaWindow{}
	specs := []struct {
		id       string
		label    string
		duration *int
	}{
		{"limit5h", "5h", proxysdk.IntPtr(300)},
		{"limit7d", "Weekly", proxysdk.IntPtr(10080)},
		{"monthTotal", "Monthly", nil},
		{"monthCode", "Monthly Code", nil},
	}
	for _, s := range specs {
		v, exists := usages[s.id]
		if !exists {
			continue
		}
		wm, ok := v.(map[string]any)
		if !ok {
			return nil, nil, "invalid_response"
		}
		ratio, ok := wm["usedRatio"].(float64)
		if !ok || math.IsNaN(ratio) || ratio < 0 || ratio > 1 {
			return nil, nil, "invalid_response"
		}
		var resetAt *int64
		if rawReset := wm["resetAt"]; rawReset != nil {
			rs, ok := rawReset.(string)
			if !ok {
				return nil, nil, "invalid_response"
			}
			t, err := parseISO(rs)
			if err != nil {
				return nil, nil, "invalid_response"
			}
			ms := t.UnixMilli()
			if ms < 0 {
				return nil, nil, "invalid_response"
			}
			resetAt = &ms
		}
		r := ratio
		windows = append(windows, proxysdk.QuotaWindow{
			ID:                    s.id,
			Label:                 s.label,
			UsedRatio:             &r,
			ResetAt:               resetAt,
			WindowDurationMinutes: s.duration,
		})
	}

	balances := []proxysdk.QuotaBalance{}
	if rawExtra := quota["extraUsage"]; rawExtra != nil {
		wallet, ok := rawExtra.(map[string]any)
		if !ok {
			return nil, nil, "invalid_response"
		}
		cur, okCur := wallet["currency"].(string)
		centsFloat, okCents := wallet["balanceCents"].(float64)
		if !okCur || !quotaCurrencyRE.MatchString(cur) || !okCents || centsFloat != float64(int64(centsFloat)) {
			return nil, nil, "invalid_response"
		}
		cents := big.NewInt(int64(centsFloat))
		sign := ""
		abs := new(big.Int).Set(cents)
		if cents.Sign() < 0 {
			sign = "-"
			abs.Neg(abs)
		}
		hundred := big.NewInt(100)
		dollars, rem := new(big.Int).QuoRem(abs, hundred, new(big.Int))
		total := fmt.Sprintf("%s%s.%02d", sign, dollars.String(), rem.Int64())
		balances = append(balances, proxysdk.QuotaBalance{
			Currency: cur,
			Total:    total,
		})
	}

	if len(windows)+len(balances) == 0 {
		return nil, nil, "invalid_response"
	}
	return windows, balances, ""
}

func parseISO(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, errors.New("invalid timestamp")
}

func quotaState(status string, rev *string, errMsg *string) proxysdk.QuotaReadResult {
	return proxysdk.QuotaReadResult{
		Status:       status,
		AuthRevision: rev,
		Error:        errMsg,
		Windows:      []proxysdk.QuotaWindow{},
		Balances:     []proxysdk.QuotaBalance{},
	}
}

func quotaFailure(code string, rev *string) proxysdk.QuotaReadResult {
	if code == "" {
		code = "unavailable"
	}
	return quotaState("error", rev, &code)
}
