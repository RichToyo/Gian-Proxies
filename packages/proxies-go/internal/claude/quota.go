package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// ReadOfficialQuota implements gian.proxy/2.3 account.quota.read for Claude Code.
// Uses an ephemeral pipe-only `claude --print --input-format stream-json` process
// running `initialize` and `get_usage` (`skip_behaviors: true`) control requests.
func ReadOfficialQuota(ctx context.Context, binaryPath string, env []string, getenv func(string) string, params proxysdk.QuotaReadParams) proxysdk.QuotaReadResult {
	if getenv == nil {
		getenv = os.Getenv
	}
	execBin := getenv(proxysdk.RuntimeBinEnv)
	if execBin == "" {
		execBin = binaryPath
	}
	agentHome := getenv(proxysdk.AgentHomeEnv)
	if execBin == "" || !filepath.IsAbs(execBin) || agentHome == "" || !filepath.IsAbs(agentHome) {
		return quotaState("unsupported", nil, nil)
	}
	effective := getenv("CLAUDE_CONFIG_DIR")
	if effective == "" {
		effective = filepath.Join(userHomeDir(getenv), ".claude")
	}
	if !filepath.IsAbs(effective) {
		return quotaState("unsupported", nil, nil)
	}
	if resolved, err := filepath.EvalSymlinks(effective); err == nil {
		effective = resolved
	}
	if resolvedHome, err := filepath.EvalSymlinks(agentHome); err == nil {
		agentHome = resolvedHome
	}
	if filepath.Clean(effective) != filepath.Clean(agentHome) {
		return quotaState("unsupported", nil, nil)
	}

	if params.Provider != nil && *params.Provider != "" && *params.Provider != "anthropic" && *params.Provider != "firstParty" {
		return quotaState("excluded", nil, nil)
	}

	return queryQuotaWithControl(ctx, execBin, env, agentHome, params)
}

func queryQuotaWithControl(
	ctx context.Context,
	executable string,
	env []string,
	configHome string,
	params proxysdk.QuotaReadParams,
) proxysdk.QuotaReadResult {
	tmpDir, err := os.MkdirTemp("", "gian-claude-quota-*")
	if err != nil {
		return quotaFailure("unavailable", nil)
	}
	defer os.RemoveAll(tmpDir)

	if env == nil {
		env = os.Environ()
	}
	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: executable,
		Args: []string{
			"--print", "--input-format", "stream-json", "--output-format", "stream-json",
			"--verbose", "--no-session-persistence",
			"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
			"--settings", `{"disableAllHooks":true}`, "--tools", "",
		},
		Dir:    tmpDir,
		Env:    env,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return quotaFailure("unavailable", nil)
	}
	var stderrDone chan struct{}
	if sp.Stderr != nil {
		stderrDone = make(chan struct{})
		go func() {
			defer close(stderrDone)
			_, _ = io.Copy(io.Discard, sp.Stderr)
		}()
	}
	defer func() {
		_ = sp.Stop(500 * time.Millisecond)
		if stderrDone != nil {
			<-stderrDone
			_ = sp.Stderr.Close()
		}
	}()

	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	fr := proxysdk.NewFrameReader(sp.Stdout, 1024*1024)
	seq := 0
	sendControl := func(req map[string]any) (map[string]any, string) {
		seq++
		reqID := "gian-quota-" + string(rune('0'+seq))
		frame, _ := proxysdk.MarshalCompactJSON(map[string]any{
			"type":       "control_request",
			"request_id": reqID,
			"request":    req,
		})
		if _, werr := sp.Stdin.Write(append(frame, '\n')); werr != nil {
			return nil, "unavailable"
		}
		type lineRes struct {
			line string
			err  error
		}
		for {
			ch := make(chan lineRes, 1)
			go func() {
				l, e := fr.ReadLine()
				ch <- lineRes{line: l, err: e}
			}()
			select {
			case <-qCtx.Done():
				return nil, "timeout"
			case lr := <-ch:
				if lr.err != nil {
					return nil, "unavailable"
				}
				var ev map[string]any
				if json.Unmarshal([]byte(lr.line), &ev) != nil {
					continue
				}
				evType, _ := ev["type"].(string)
				if evType == "control_request" || evType == "assistant" || evType == "result" {
					return nil, "invalid_response"
				}
				if evType != "control_response" {
					continue
				}
				resp, _ := ev["response"].(map[string]any)
				if resp == nil || resp["request_id"] != reqID {
					continue
				}
				if resp["subtype"] == "success" {
					body, _ := resp["response"].(map[string]any)
					if body == nil {
						body = map[string]any{}
					}
					return body, ""
				}
				errMsg, _ := resp["error"].(string)
				errCode, _ := resp["error_code"].(string)
				if errMsg == "get_usage is not supported in this context" || errCode == "UNSUPPORTED_REQUEST" {
					return nil, "unsupported"
				}
				return nil, "unavailable"
			}
		}
	}

	initResp, errCode := sendControl(map[string]any{"subtype": "initialize", "hooks": map[string]any{}})
	if errCode != "" {
		if errCode == "unsupported" {
			return quotaState("unsupported", nil, nil)
		}
		return quotaFailure(errCode, nil)
	}
	account, _ := initResp["account"].(map[string]any)
	if account == nil {
		return quotaState("unsupported", nil, nil)
	}
	apiProvider, ok := account["apiProvider"].(string)
	if !ok {
		return quotaState("unsupported", nil, nil)
	}
	if apiProvider != "firstParty" {
		return quotaState("excluded", nil, nil)
	}
	subType, _ := account["subscriptionType"].(string)
	if subType == "Claude API" {
		return quotaState("excluded", nil, nil)
	}
	apiKeySrc, _ := account["apiKeySource"].(string)
	if subType == "" && apiKeySrc != "" && apiKeySrc != "none" {
		return quotaState("excluded", nil, nil)
	}
	email, _ := account["email"].(string)
	if email == "" {
		return quotaState("auth_required", nil, nil)
	}
	if subType == "" {
		return quotaState("unsupported", nil, nil)
	}
	var org any
	if rawOrg, exists := account["organization"]; exists && rawOrg != nil {
		orgStr, ok := rawOrg.(string)
		if !ok {
			return quotaFailure("invalid_response", nil)
		}
		org = orgStr
	}
	rev, err := proxysdk.QuotaIdentity([]any{"claude", configHome, email, org, subType}, params.IdentityNonce)
	if err != nil {
		return quotaFailure("invalid_response", nil)
	}

	usageResp, errCode := sendControl(map[string]any{"subtype": "get_usage", "skip_behaviors": true})
	if errCode != "" {
		if errCode == "unsupported" {
			return quotaState("unsupported", nil, nil)
		}
		return quotaFailure(errCode, &rev)
	}
	rawSub, hasSub := usageResp["subscription_type"]
	if hasSub && rawSub == nil {
		return quotaState("excluded", nil, nil)
	}
	subStr, _ := rawSub.(string)
	if !slices.Contains([]string{"pro", "max", "team", "enterprise"}, subStr) {
		return quotaState("unsupported", nil, nil)
	}
	if avail, ok := usageResp["rate_limits_available"].(bool); ok && !avail {
		return quotaState("unsupported", nil, nil)
	} else if !ok {
		return quotaFailure("invalid_response", &rev)
	}
	if usageResp["rate_limits"] == nil {
		return quotaFailure("unavailable", &rev)
	}
	windows, err := NormalizeClaudeOfficialQuota(usageResp["rate_limits"])
	if err != nil {
		return quotaFailure("invalid_response", &rev)
	}
	return proxysdk.QuotaReadResult{
		Status:       "ready",
		AuthRevision: &rev,
		Error:        nil,
		Windows:      windows,
		Balances:     []proxysdk.QuotaBalance{},
	}
}

// NormalizeClaudeOfficialQuota converts Claude get_usage rate_limits into
// canonical gian.proxy/2.3 QuotaWindow slices.
func NormalizeClaudeOfficialQuota(raw any) ([]proxysdk.QuotaWindow, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("invalid_response")
	}
	var windows []proxysdk.QuotaWindow
	appendWindow := func(id, label string, input any, duration *int) error {
		w, ok := input.(map[string]any)
		if !ok {
			return errors.New("invalid_response")
		}
		var usedRatio *float64
		if rawUtil := w["utilization"]; rawUtil != nil {
			f, ok := rawUtil.(float64)
			if !ok || f < 0 || f > 100 {
				return errors.New("invalid_response")
			}
			r := f / 100.0
			usedRatio = &r
		}
		var resetAt *int64
		if rawReset := w["resets_at"]; rawReset != nil {
			s, ok := rawReset.(string)
			if !ok {
				return errors.New("invalid_response")
			}
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				t, err = time.Parse(time.RFC3339, s)
				if err != nil {
					return errors.New("invalid_response")
				}
			}
			ms := t.UnixMilli()
			if ms < 0 {
				return errors.New("invalid_response")
			}
			resetAt = &ms
		}
		windows = append(windows, proxysdk.QuotaWindow{
			ID:                    id,
			Label:                 label,
			UsedRatio:             usedRatio,
			ResetAt:               resetAt,
			WindowDurationMinutes: duration,
		})
		return nil
	}

	known := []struct {
		id       string
		label    string
		duration int
	}{
		{"five_hour", "5h", 300},
		{"seven_day", "Weekly", 10080},
		{"seven_day_oauth_apps", "Weekly apps", 10080},
		{"seven_day_opus", "Weekly Opus", 10080},
		{"seven_day_sonnet", "Weekly Sonnet", 10080},
	}
	for _, k := range known {
		if v, exists := m[k.id]; exists && v != nil {
			dur := k.duration
			if err := appendWindow(k.id, k.label, v, &dur); err != nil {
				return nil, err
			}
		}
	}
	if rawScoped, exists := m["model_scoped"]; exists && rawScoped != nil {
		arr, ok := rawScoped.([]any)
		if !ok || len(arr) > 32 {
			return nil, errors.New("invalid_response")
		}
		for i, item := range arr {
			mo, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("invalid_response")
			}
			dn, _ := mo["display_name"].(string)
			if dn == "" {
				return nil, errors.New("invalid_response")
			}
			dur := 10080
			if err := appendWindow("model:"+itoa(i), "Weekly "+dn, mo, &dur); err != nil {
				return nil, err
			}
		}
	}
	if rawExtra, exists := m["extra_usage"]; exists && rawExtra != nil {
		if extra, ok := rawExtra.(map[string]any); ok {
			if enabled, _ := extra["is_enabled"].(bool); enabled && extra["utilization"] != nil {
				if err := appendWindow("extra_usage", "Extra usage", map[string]any{
					"utilization": extra["utilization"],
					"resets_at":   nil,
				}, nil); err != nil {
					return nil, err
				}
			}
		}
	}
	if len(windows) == 0 {
		return nil, errors.New("invalid_response")
	}
	return windows, nil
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
	msg := code
	if msg == "" {
		msg = "unavailable"
	}
	return quotaState("error", rev, &msg)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
