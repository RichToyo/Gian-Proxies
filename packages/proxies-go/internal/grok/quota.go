package grok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// quotaBoundGetenv resolves the Grok home env matching legacy grok-acp-client.ts:
// GIAN_AGENT_HOME wins when set (mirroring ChildEnv's translation into GROK_HOME),
// and GROK_HOME falls back cleanly when only GROK_HOME is set.
func quotaBoundGetenv(getenv func(string) string) func(string) string {
	agentHome := getenv(proxysdk.AgentHomeEnv)
	grokHome := getenv("GROK_HOME")
	effective := agentHome
	if effective == "" {
		effective = grokHome
	}
	return func(k string) string {
		if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
			return effective
		}
		return getenv(k)
	}
}

// ReadOfficialQuota implements gian.proxy/2.3 account.quota.read for Grok CLI
// using `_x.ai/auth/info` and `_x.ai/billing` over ACP.
func ReadOfficialQuota(
	ctx context.Context,
	cli *acp.Client,
	getenv func(string) string,
	params proxysdk.QuotaReadParams,
) proxysdk.QuotaReadResult {
	if getenv == nil {
		getenv = os.Getenv
	}
	resolvedEnv := quotaBoundGetenv(getenv)
	if !proxysdk.HasBoundQuotaHome(resolvedEnv, "GROK_HOME") {
		return quotaState("unsupported", nil, nil)
	}
	if params.Provider != nil && *params.Provider != "" && *params.Provider != "grok.com" && *params.Provider != "xai" {
		return quotaState("excluded", nil, nil)
	}

	initResp, err := cli.EnsureStarted(ctx)
	if err != nil {
		return quotaFailure("unavailable", nil)
	}
	if initResp.Meta == nil || initResp.Meta["grokShell"] != true {
		return quotaState("unsupported", nil, nil)
	}
	hasGrokCom := false
	for _, am := range initResp.AuthMethods {
		if am.ID == "oidc" {
			return quotaState("excluded", nil, nil)
		}
		if am.ID == "grok.com" {
			if am.Meta != nil && am.Meta["external_provider"] == true {
				return quotaState("excluded", nil, nil)
			}
			hasGrokCom = true
		}
	}
	if !hasGrokCom {
		return quotaState("unsupported", nil, nil)
	}

	rawAuth, err := cli.Call(ctx, ToWireExtMethod("x.ai/auth/info"), map[string]any{}, 10*time.Second)
	if err != nil {
		return mapQuotaCallError(err, nil)
	}
	authBody, err := UnwrapExtMethodResult("x.ai/auth/info", rawAuth)
	if err != nil {
		return quotaFailure("unavailable", nil)
	}
	var auth map[string]any
	if json.Unmarshal(authBody, &auth) != nil {
		return quotaFailure("invalid_response", nil)
	}
	rawMethod, hasMethod := auth["methodId"]
	if !hasMethod {
		return quotaFailure("invalid_response", nil)
	}
	if rawMethod == nil {
		return quotaState("auth_required", nil, nil)
	}
	methodID, _ := rawMethod.(string)
	if methodID == "xai.api_key" || methodID == "oidc" {
		return quotaState("excluded", nil, nil)
	}
	if methodID != "cached_token" && methodID != "grok.com" {
		return quotaState("unsupported", nil, nil)
	}
	principal, _ := auth["principalId"].(string)
	if principal == "" {
		principal, _ = auth["email"].(string)
	}
	if principal == "" {
		return quotaState("auth_required", nil, nil)
	}
	rev, err := proxysdk.QuotaIdentity([]any{
		"grok",
		resolvedEnv("GROK_HOME"),
		principal,
		auth["teamId"],
		auth["organizationId"],
		auth["principalType"],
	}, params.IdentityNonce)
	if err != nil {
		return quotaFailure("invalid_response", nil)
	}

	rawBill, err := cli.Call(ctx, ToWireExtMethod("x.ai/billing"), map[string]any{}, 10*time.Second)
	if err != nil {
		return mapQuotaCallError(err, &rev)
	}
	billBody, err := UnwrapExtMethodResult("x.ai/billing", rawBill)
	if err != nil {
		return quotaFailure("unavailable", &rev)
	}
	windows, balances, err := NormalizeGrokOfficialQuota(billBody)
	if err != nil {
		return quotaFailure("invalid_response", &rev)
	}
	return proxysdk.QuotaReadResult{
		Status:       "ready",
		AuthRevision: &rev,
		Error:        nil,
		Windows:      windows,
		Balances:     balances,
	}
}

// NormalizeGrokOfficialQuota parses xAI BillingConfigResponse into canonical windows and balances.
func NormalizeGrokOfficialQuota(raw json.RawMessage) ([]proxysdk.QuotaWindow, []proxysdk.QuotaBalance, error) {
	var outer map[string]any
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, nil, err
	}
	cfg, _ := outer["config"].(map[string]any)
	if cfg == nil {
		return nil, nil, errors.New("missing config")
	}

	parseCents := func(v any) (*big.Int, error) {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("invalid cents")
		}
		rawVal, exists := m["val"]
		if !exists {
			return big.NewInt(0), nil
		}
		switch val := rawVal.(type) {
		case float64:
			if val != float64(int64(val)) {
				return nil, errors.New("non-integer cents")
			}
			return big.NewInt(int64(val)), nil
		case string:
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return nil, err
			}
			return big.NewInt(n), nil
		default:
			return nil, errors.New("invalid cents type")
		}
	}

	var usedRatio *float64
	if rawPct, exists := cfg["creditUsagePercent"]; exists && rawPct != nil {
		pct, ok := rawPct.(float64)
		if !ok || pct < 0 || pct > 100 {
			return nil, nil, errors.New("invalid creditUsagePercent")
		}
		r := pct / 100.0
		usedRatio = &r
	} else if cfg["monthlyLimit"] != nil && cfg["used"] != nil {
		limit, err1 := parseCents(cfg["monthlyLimit"])
		used, err2 := parseCents(cfg["used"])
		if err1 != nil || err2 != nil || limit.Sign() < 0 || used.Sign() < 0 {
			return nil, nil, errors.New("invalid monthlyLimit/used")
		}
		if limit.Sign() > 0 {
			num := used
			if num.Cmp(limit) > 0 {
				num = limit
			}
			r := float64(num.Int64()) / float64(limit.Int64())
			usedRatio = &r
		}
	}

	windows := []proxysdk.QuotaWindow{}
	if usedRatio != nil {
		period, _ := cfg["currentPeriod"].(map[string]any)
		var endRaw any
		if period != nil && period["end"] != nil {
			endRaw = period["end"]
		} else {
			endRaw = cfg["billingPeriodEnd"]
		}
		var resetAt *int64
		if endRaw != nil {
			endStr, ok := endRaw.(string)
			if !ok {
				return nil, nil, errors.New("invalid reset timestamp")
			}
			t, err := time.Parse(time.RFC3339Nano, endStr)
			if err != nil {
				t, err = time.Parse(time.RFC3339, endStr)
				if err != nil {
					return nil, nil, err
				}
			}
			ms := t.UnixMilli()
			if ms < 0 {
				return nil, nil, errors.New("invalid reset timestamp")
			}
			resetAt = &ms
		}
		label := "Current period"
		var dur *int
		if period != nil && period["type"] == "USAGE_PERIOD_TYPE_WEEKLY" {
			label = "Weekly"
			dur = proxysdk.IntPtr(10080)
		} else if (period != nil && period["type"] == "USAGE_PERIOD_TYPE_MONTHLY") || (period == nil && cfg["monthlyLimit"] != nil) {
			label = "Monthly"
		}
		windows = append(windows, proxysdk.QuotaWindow{
			ID:                    "included",
			Label:                 label,
			UsedRatio:             usedRatio,
			ResetAt:               resetAt,
			WindowDurationMinutes: dur,
		})
	}

	balances := []proxysdk.QuotaBalance{}
	if cfg["prepaidBalance"] != nil {
		bal, err := parseCents(cfg["prepaidBalance"])
		if err != nil {
			return nil, nil, err
		}
		sign := ""
		abs := new(big.Int).Set(bal)
		if bal.Sign() < 0 {
			sign = "-"
			abs.Neg(abs)
		}
		dollars, rem := new(big.Int).QuoRem(abs, big.NewInt(100), new(big.Int))
		balances = append(balances, proxysdk.QuotaBalance{
			Currency: "USD",
			Total:    fmt.Sprintf("%s%s.%02d", sign, dollars.String(), rem.Int64()),
		})
	}
	if len(windows)+len(balances) == 0 {
		return nil, nil, errors.New("empty quota data")
	}
	return windows, balances, nil
}

func mapQuotaCallError(err error, rev *string) proxysdk.QuotaReadResult {
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == -32601 {
			return quotaState("unsupported", nil, nil)
		}
		if rpcErr.Code == -32000 {
			return quotaState("auth_required", rev, nil)
		}
	}
	return quotaFailure("unavailable", rev)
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
