package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	accountCacheFreshTTL    = 2 * time.Minute
	accountCacheFallbackTTL = 10 * time.Minute
)

var excludedAccountTypes = map[string]bool{
	"apiKey":              true,
	"agentIdentity":       true,
	"personalAccessToken": true,
	"bedrockApiKey":       true,
	"amazonBedrock":       true,
	"gcp":                 true,
}

type cachedAccountIdentity struct {
	generation int64
	raw        json.RawMessage
	observedAt time.Time
}

// QuotaCache stores per-generation cached account/read responses for fallback
// when account/read times out (matching codex-proxy official-quota.ts).
type QuotaCache struct {
	mu    sync.Mutex
	entry *cachedAccountIdentity
}

func (qc *QuotaCache) get(gen int64, maxAge time.Duration) (json.RawMessage, bool) {
	if qc == nil {
		return nil, false
	}
	qc.mu.Lock()
	defer qc.mu.Unlock()
	if qc.entry == nil || qc.entry.generation != gen || time.Since(qc.entry.observedAt) > maxAge {
		return nil, false
	}
	return qc.entry.raw, true
}

func (qc *QuotaCache) set(gen int64, raw json.RawMessage) {
	if qc == nil {
		return
	}
	qc.mu.Lock()
	qc.entry = &cachedAccountIdentity{generation: gen, raw: raw, observedAt: time.Now()}
	qc.mu.Unlock()
}

func (qc *QuotaCache) invalidate() {
	if qc == nil {
		return
	}
	qc.mu.Lock()
	qc.entry = nil
	qc.mu.Unlock()
}

func quotaState(status string) proxysdk.QuotaReadResult {
	return proxysdk.QuotaReadResult{
		Status:   status,
		Windows:  []proxysdk.QuotaWindow{},
		Balances: []proxysdk.QuotaBalance{},
	}
}

func quotaError(code string, authRev *string) proxysdk.QuotaReadResult {
	return proxysdk.QuotaReadResult{
		Status:       "error",
		AuthRevision: authRev,
		Error:        proxysdk.StrPtr(code),
		Windows:      []proxysdk.QuotaWindow{},
		Balances:     []proxysdk.QuotaBalance{},
	}
}

// ReadOfficialQuota implements account.quota.read for codex-proxy matching
// packages/proxies/codex-proxy/src/core/official-quota.ts.
func ReadOfficialQuota(ctx context.Context, client *AppServerClient, cache *QuotaCache, getenv func(string) string, params proxysdk.QuotaReadParams) (proxysdk.QuotaReadResult, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if !proxysdk.HasBoundQuotaHome(getenv, "CODEX_HOME") {
		return quotaState("unsupported"), nil
	}
	if params.Provider != nil && *params.Provider != "" && *params.Provider != "openai" {
		return quotaState("excluded"), nil
	}
	if getenv("OPENAI_BASE_URL") != "" || getenv("CODEX_OPENAI_BASE_URL") != "" {
		return quotaState("excluded"), nil
	}

	qCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	// Ensure app-server is started before the bounded RPC calls so cold startup
	// does not consume the per-RPC config/read timeout.
	if err := client.EnsureStarted(qCtx); err != nil {
		return classifyQuotaErr(err, nil, cache), nil
	}

	// 1. Inspect effective configuration; fail closed if missing/malformed.
	cfgRaw, err := client.Call(qCtx, "config/read", map[string]any{"includeLayers": false}, 10*time.Second)
	if err != nil {
		return classifyQuotaErr(err, nil, cache), nil
	}
	var cfgEnvelope map[string]json.RawMessage
	if err := json.Unmarshal(cfgRaw, &cfgEnvelope); err != nil || len(cfgEnvelope["config"]) == 0 {
		return quotaError("invalid_response", nil), nil
	}
	var cfgObj map[string]any
	if err := json.Unmarshal(cfgEnvelope["config"], &cfgObj); err != nil || cfgObj == nil {
		return quotaError("invalid_response", nil), nil
	}
	if rawMP, exists := cfgObj["model_provider"]; exists && rawMP != nil {
		mp, ok := rawMP.(string)
		if !ok {
			return quotaError("invalid_response", nil), nil
		}
		if mp != "" && mp != "openai" {
			return quotaState("excluded"), nil
		}
	}
	if rawProviders, exists := cfgObj["model_providers"]; exists && rawProviders != nil {
		providers, ok := rawProviders.(map[string]any)
		if !ok {
			return quotaError("invalid_response", nil), nil
		}
		if rawOAI, exists := providers["openai"]; exists && rawOAI != nil {
			oai, ok := rawOAI.(map[string]any)
			if !ok {
				return quotaError("invalid_response", nil), nil
			}
			if rawBU, exists := oai["base_url"]; exists && rawBU != nil {
				bu, ok := rawBU.(string)
				if !ok {
					return quotaError("invalid_response", nil), nil
				}
				if bu != "" {
					return quotaState("excluded"), nil
				}
			}
		}
	}

	// 2. Read account identity & auth mode (with per-generation fresh/fallback cache).
	// R2-P2-2: Only cache account/read AFTER validating the auth payload!
	gen := client.Generation()
	var acctRaw json.RawMessage
	fromCache := false
	if cached, ok := cache.get(gen, accountCacheFreshTTL); ok {
		acctRaw = cached
		fromCache = true
	} else {
		raw, callErr := client.Call(qCtx, "account/read", map[string]any{"refreshToken": false}, 6*time.Second)
		if callErr != nil {
			var toErr *AppServerTimeoutError
			if (errors.As(callErr, &toErr) || errors.Is(callErr, context.DeadlineExceeded)) && cache != nil {
				if fb, ok := cache.get(gen, accountCacheFallbackTTL); ok {
					acctRaw = fb
					fromCache = true
				}
			}
			if len(acctRaw) == 0 {
				return classifyQuotaErr(callErr, nil, cache), nil
			}
		} else {
			acctRaw = raw
		}
	}

	// Codex 0.171+ reports top-level userId alongside account.{type,email,planType}.
	// R4-P2-3 & R5-P2-1: Match TS official-quota.ts:151-160 exact validation & order:
	// 1. Validate required auth evidence first (`requiresOpenaiAuth` boolean AND `account` key present).
	// 2. Check `!requiresOpenaiAuth` -> `excluded` BEFORE checking `account === null` -> `auth_required`.
	var acctCheck map[string]any
	if err := json.Unmarshal(acctRaw, &acctCheck); err != nil || acctCheck == nil {
		return quotaError("invalid_response", nil), nil
	}
	rawReq, hasReq := acctCheck["requiresOpenaiAuth"]
	reqAuth, okReq := rawReq.(bool)
	rawAcct, hasAcct := acctCheck["account"]
	if !hasReq || !okReq || !hasAcct {
		return quotaError("invalid_response", nil), nil
	}
	if !reqAuth {
		return quotaState("excluded"), nil
	}
	if rawAcct == nil {
		if cache != nil {
			cache.invalidate()
		}
		return quotaState("auth_required"), nil
	}
	if rawUID, exists := acctCheck["userId"]; exists && rawUID != nil {
		if _, ok := rawUID.(string); !ok {
			return quotaError("invalid_response", nil), nil
		}
	}
	am, ok := rawAcct.(map[string]any)
	if !ok {
		return quotaError("invalid_response", nil), nil
	}
	if t, ok := am["type"].(string); !ok || strings.TrimSpace(t) == "" {
		return quotaError("invalid_response", nil), nil
	}
	if rawEmail, exists := am["email"]; exists && rawEmail != nil {
		if _, ok := rawEmail.(string); !ok {
			return quotaError("invalid_response", nil), nil
		}
	}
	if rawPlan, exists := am["planType"]; exists && rawPlan != nil {
		if _, ok := rawPlan.(string); !ok {
			return quotaError("invalid_response", nil), nil
		}
	}
	var acctResp struct {
		RequiresOpenAIAuth bool   `json:"requiresOpenaiAuth"`
		UserID             string `json:"userId"`
		Account            *struct {
			Type     string  `json:"type"`
			Email    *string `json:"email"`
			PlanType *string `json:"planType"`
		} `json:"account"`
	}
	if err := json.Unmarshal(acctRaw, &acctResp); err != nil || acctResp.Account == nil {
		return quotaError("invalid_response", nil), nil
	}
	if excludedAccountTypes[acctResp.Account.Type] {
		return quotaState("excluded"), nil
	}
	if acctResp.Account.Type != "chatgpt" {
		return quotaState("unsupported"), nil
	}

	// R6-P2-1: Match TS official-quota.ts:163-164 (`account.email ?? auth.userId`):
	// fall back to userId ONLY when account.email is null or missing; an explicit
	// empty string "" is non-nullish and MUST yield unsupported without caching.
	var subject string
	if acctResp.Account.Email != nil {
		subject = *acctResp.Account.Email
	} else {
		subject = acctResp.UserID
	}
	if subject == "" {
		return quotaState("unsupported"), nil
	}
	// Cache only after complete auth evidence validation succeeds (R2-P2-2).
	if !fromCache && cache != nil {
		cache.set(gen, acctRaw)
	}

	var planVal any
	if acctResp.Account.PlanType != nil {
		planVal = *acctResp.Account.PlanType
	}
	authRev, err := proxysdk.QuotaIdentity([]any{"codex", getenv("CODEX_HOME"), subject, planVal}, params.IdentityNonce)
	if err != nil {
		return proxysdk.QuotaReadResult{}, err
	}

	// 3. Read rate limits.
	rlRaw, err := client.Call(qCtx, "account/rateLimits/read", map[string]any{}, 10*time.Second)
	if err != nil {
		return classifyQuotaErr(err, &authRev, cache), nil
	}

	type rateLimitWindow struct {
		UsedPercent        *float64 `json:"usedPercent"`
		ResetsAt           *int64   `json:"resetsAt"`
		WindowDurationMins *int     `json:"windowDurationMins"`
	}
	type rateLimitGroup struct {
		Primary   *rateLimitWindow `json:"primary"`
		Secondary *rateLimitWindow `json:"secondary"`
	}
	var rlResp struct {
		RateLimits          *rateLimitGroup           `json:"rateLimits"`
		RateLimitsByLimitID map[string]rateLimitGroup `json:"rateLimitsByLimitId"`
	}
	if err := json.Unmarshal(rlRaw, &rlResp); err != nil {
		return quotaError("invalid_response", &authRev), nil
	}

	groups := make(map[string]rateLimitGroup)
	if len(rlResp.RateLimitsByLimitID) > 0 {
		for k, v := range rlResp.RateLimitsByLimitID {
			groups[k] = v
		}
	} else if rlResp.RateLimits != nil {
		groups["codex"] = *rlResp.RateLimits
	}

	const maxQuotaWindows = 16
	const maxWindowDurationMins = 525600 // 1 year
	const maxResetAtUnixSec = 4102444800 // 2100-01-01T00:00:00Z

	var windows []proxysdk.QuotaWindow
	addWin := func(limitID, name string, w *rateLimitWindow) error {
		if w == nil {
			return nil
		}
		if len(windows) >= maxQuotaWindows {
			return errors.New("invalid_response")
		}
		// R2-P2-2: Require non-nil finite percentage in [0, 100].
		if w.UsedPercent == nil || math.IsNaN(*w.UsedPercent) || math.IsInf(*w.UsedPercent, 0) || *w.UsedPercent < 0 || *w.UsedPercent > 100 {
			return errors.New("invalid_response")
		}
		r := *w.UsedPercent / 100.0
		usedRatio := &r

		var resetAt *int64
		if w.ResetsAt != nil {
			if *w.ResetsAt < 0 || *w.ResetsAt > maxResetAtUnixSec {
				return errors.New("invalid_response")
			}
			if *w.ResetsAt > 0 {
				ms := *w.ResetsAt * 1000
				resetAt = &ms
			}
		}
		if w.WindowDurationMins != nil && (*w.WindowDurationMins <= 0 || *w.WindowDurationMins > maxWindowDurationMins) {
			return errors.New("invalid_response")
		}
		label := "Primary"
		if name == "secondary" {
			label = "Secondary"
		}
		if w.WindowDurationMins != nil {
			switch *w.WindowDurationMins {
			case 300:
				label = "5h"
			case 10080:
				label = "Weekly"
			default:
				if *w.WindowDurationMins > 0 {
					label = fmt.Sprintf("%d min", *w.WindowDurationMins)
				}
			}
		}
		windows = append(windows, proxysdk.QuotaWindow{
			ID:                    limitID + ":" + name,
			Label:                 label,
			UsedRatio:             usedRatio,
			ResetAt:               resetAt,
			WindowDurationMinutes: w.WindowDurationMins,
		})
		return nil
	}

	for limitID, grp := range groups {
		if err := addWin(limitID, "primary", grp.Primary); err != nil {
			return quotaError("invalid_response", &authRev), nil
		}
		if err := addWin(limitID, "secondary", grp.Secondary); err != nil {
			return quotaError("invalid_response", &authRev), nil
		}
	}

	if len(windows) == 0 {
		return quotaState("unsupported"), nil
	}
	return proxysdk.QuotaReadResult{
		Status:       "ready",
		AuthRevision: &authRev,
		Windows:      windows,
		Balances:     []proxysdk.QuotaBalance{},
	}, nil
}

func classifyQuotaErr(err error, authRev *string, cache *QuotaCache) proxysdk.QuotaReadResult {
	var toErr *AppServerTimeoutError
	if errors.As(err, &toErr) || errors.Is(err, context.DeadlineExceeded) {
		return quotaError("timeout", authRev)
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "401") || strings.Contains(lower, "auth"):
		cache.invalidate()
		return quotaState("auth_required")
	case strings.Contains(lower, "429") || strings.Contains(lower, "rate"):
		return quotaError("rate_limited", authRev)
	default:
		return quotaError("unavailable", authRev)
	}
}
