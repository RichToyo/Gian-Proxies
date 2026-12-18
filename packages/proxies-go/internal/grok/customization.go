package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func uniqueCustomizationID(seenBase map[string]int, emitted map[string]struct{}, kind, scopeKey, locator, nativeIdentity string) string {
	baseID := proxysdk.StableCustomizationID(PluginID, kind, scopeKey, locator, nativeIdentity)
	occ := seenBase[baseID]
	seenBase[baseID] = occ + 1
	id := baseID
	for {
		if occ > 0 {
			id = proxysdk.StableCustomizationID(PluginID, kind, scopeKey, locator, fmt.Sprintf("%s\x00#%d", nativeIdentity, occ))
		}
		if _, dup := emitted[id]; !dup {
			emitted[id] = struct{}{}
			return id
		}
		occ++
	}
}

func extractMCPSource(sourceLabel, sourceLabelSnake string, rawSource json.RawMessage) string {
	if s := strings.TrimSpace(sourceLabel); s != "" {
		return s
	}
	if s := strings.TrimSpace(sourceLabelSnake); s != "" {
		return s
	}
	if len(rawSource) > 0 {
		var str string
		if err := json.Unmarshal(rawSource, &str); err == nil {
			if s := strings.TrimSpace(str); s != "" {
				return s
			}
		}
		var obj struct {
			Label string `json:"label"`
		}
		if err := json.Unmarshal(rawSource, &obj); err == nil {
			if s := strings.TrimSpace(obj.Label); s != "" {
				return s
			}
		}
	}
	return "live"
}

func normalizeMCPTransport(rawType, rawURL, rawCommand string) string {
	t := strings.ToLower(strings.TrimSpace(rawType))
	switch t {
	case "http", "streamable_http", "streamable-http":
		return "http"
	case "sse":
		return "sse"
	case "websocket", "ws":
		return "websocket"
	case "stdio":
		return "stdio"
	}
	if rawURL != "" {
		return "http"
	}
	if rawCommand != "" {
		return "stdio"
	}
	return "other"
}

func callCustomization(
	ctx context.Context,
	cli *acp.Client,
	cliGen int64,
	attached bool,
	method string,
	params any,
) (json.RawMessage, error) {
	// P1-1: Never implicitly respawn an attached session's retired ACP client.
	if attached || cliGen > 0 {
		return cli.CallOnGeneration(ctx, cliGen, method, params, 15*time.Second)
	}
	return cli.Call(ctx, method, params, 15*time.Second)
}

// ListCustomization implements gian.proxy/2.3 customization.list for Grok via
// `_x.ai/{skills,mcp,hooks}/list` (`rule` returns `provider_unsupported`).
func ListCustomization(
	ctx context.Context,
	cli *acp.Client,
	cliGen int64,
	attachedNativeID string,
	attachedCWD string,
	params proxysdk.CustomizationListParams,
) proxysdk.CustomizationListResult {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	targetCWD := params.CWD
	if targetCWD == "" {
		targetCWD = attachedCWD
	}
	if targetCWD == "" {
		targetCWD, _ = os.Getwd()
	}
	attached := attachedNativeID != ""

	switch params.Kind {
	case "skill":
		raw, err := callCustomization(ctx, cli, cliGen, attached, ToWireExtMethod("x.ai/skills/list"), map[string]any{"cwd": targetCWD})
		if err != nil {
			return providerErrorList("skill", err, now)
		}
		body, err := UnwrapExtMethodResult("x.ai/skills/list", raw)
		if err != nil {
			return providerErrorList("skill", err, now)
		}
		var resp struct {
			Skills []struct {
				Name                   string   `json:"name"`
				Description            string   `json:"description"`
				Path                   string   `json:"path"`
				Paths                  []string `json:"paths"`
				UserInvocable          *bool    `json:"user_invocable"`
				DisableModelInvocation *bool    `json:"disable_model_invocation"`
				Enabled                *bool    `json:"enabled"`
			} `json:"skills"`
		}
		_ = json.Unmarshal(body, &resp)
		items := make([]proxysdk.CustomizationItem, 0, len(resp.Skills))
		seenBase := make(map[string]int, len(resp.Skills))
		emitted := make(map[string]struct{}, len(resp.Skills))
		for _, sk := range resp.Skills {
			name := sk.Name
			if name == "" {
				name = "unnamed"
			}
			firstPath := ""
			for _, p := range sk.Paths {
				if strings.TrimSpace(p) != "" {
					firstPath = p
					break
				}
			}
			if firstPath == "" {
				firstPath = strings.TrimSpace(sk.Path)
			}
			locator := firstPath
			if locator == "" {
				locator = name
			}
			activation := "unknown"
			if sk.Enabled != nil {
				if *sk.Enabled {
					activation = "enabled"
				} else {
					activation = "disabled"
				}
			}
			userInvocable := true
			if sk.UserInvocable != nil {
				userInvocable = *sk.UserInvocable
			}
			modelInvocable := true
			if sk.DisableModelInvocation != nil && *sk.DisableModelInvocation {
				modelInvocable = false
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           uniqueCustomizationID(seenBase, emitted, "skill", "cwd:"+targetCWD, locator, name),
				Kind:         "skill",
				Name:         customscan.TruncateUTF8(name, 256),
				Description:  customscan.TruncateUTF8(sk.Description, 1024),
				NativeType:   "grok.skill",
				NativeStatus: "configured",
				Activation:   activation,
				Scope:        proxysdk.CustomizationScope{Level: "workspace", Root: targetCWD},
				Origin:       proxysdk.CustomizationOrigin{Kind: "project_file", Path: firstPath},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "provider_api"},
				Skill: &proxysdk.SkillCustomization{
					Format:         "agent-skill",
					EntryPath:      firstPath,
					UserInvocable:  proxysdk.BoolPtr(userInvocable),
					ModelInvocable: proxysdk.BoolPtr(modelInvocable),
				},
			})
		}
		kept, truncated := customscan.CapItems(items)
		return proxysdk.CustomizationListResult{
			Kind: "skill", Status: "ok", Completeness: completeness(truncated, "configured"),
			ObservedAt: now, Items: kept, Truncated: truncated, Diagnostics: truncationDiagnostics("Skill", truncated),
		}

	case "mcp":
		raw, err := callCustomization(ctx, cli, cliGen, attached, ToWireExtMethod("x.ai/mcp/list"), map[string]any{})
		if err != nil {
			return providerErrorList("mcp", err, now)
		}
		body, err := UnwrapExtMethodResult("x.ai/mcp/list", raw)
		if err != nil {
			return providerErrorList("mcp", err, now)
		}
		var resp struct {
			Servers []struct {
				Name             string          `json:"name"`
				Type             string          `json:"type"`
				URL              string          `json:"url"`
				Command          string          `json:"command"`
				Source           json.RawMessage `json:"source"`
				SourceLabel      string          `json:"sourceLabel"`
				SourceLabelSnake string          `json:"source_label"`
				Config           struct {
					Type    string `json:"type"`
					URL     string `json:"url"`
					Command string `json:"command"`
				} `json:"config"`
			} `json:"servers"`
		}
		_ = json.Unmarshal(body, &resp)
		items := make([]proxysdk.CustomizationItem, 0, len(resp.Servers))
		seenBase := make(map[string]int, len(resp.Servers))
		emitted := make(map[string]struct{}, len(resp.Servers))
		for _, srv := range resp.Servers {
			name := srv.Name
			if name == "" {
				name = "unnamed"
			}
			rawURL := strings.TrimSpace(srv.Config.URL)
			if rawURL == "" {
				rawURL = strings.TrimSpace(srv.URL)
			}
			rawCmd := strings.TrimSpace(srv.Config.Command)
			if rawCmd == "" {
				rawCmd = strings.TrimSpace(srv.Command)
			}
			rawType := strings.TrimSpace(srv.Config.Type)
			if rawType == "" {
				rawType = strings.TrimSpace(srv.Type)
			}
			tr := normalizeMCPTransport(rawType, rawURL, rawCmd)
			summary := "MCP server"
			if rawURL != "" {
				if u, perr := url.Parse(rawURL); perr == nil && u.Host != "" {
					summary = u.Scheme + "://" + u.Host
				} else {
					summary = "http server (unparseable url redacted)"
				}
			} else if rawCmd != "" {
				summary = customscan.TruncateUTF8(customscan.RedactShellCommandText(rawCmd), 256)
			}
			loc := extractMCPSource(srv.SourceLabel, srv.SourceLabelSnake, srv.Source)
			items = append(items, proxysdk.CustomizationItem{
				ID:           uniqueCustomizationID(seenBase, emitted, "mcp", "cwd:"+targetCWD, loc, name),
				Kind:         "mcp",
				Name:         customscan.TruncateUTF8(name, 256),
				NativeType:   "grok.mcp." + tr,
				NativeStatus: "effective",
				Activation:   "unknown",
				Scope:        proxysdk.CustomizationScope{Level: "workspace", Root: targetCWD},
				Origin:       proxysdk.CustomizationOrigin{Kind: "unknown", Label: customscan.TruncateUTF8(loc, 256)},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "provider_api"},
				MCP:          &proxysdk.MCPCustomization{Transport: tr, TargetSummary: summary},
			})
		}
		kept, truncated := customscan.CapItems(items)
		return proxysdk.CustomizationListResult{
			Kind: "mcp", Status: "ok", Completeness: completeness(truncated, "effective"),
			ObservedAt: now, Items: kept, Truncated: truncated, Diagnostics: truncationDiagnostics("MCP", truncated),
		}

	case "hook":
		if attachedNativeID == "" {
			return customscan.UnsupportedList("hook", "proxy_unsupported", "Grok hooks are per-session; attach a session before listing hooks.")
		}
		raw, err := callCustomization(ctx, cli, cliGen, true, ToWireExtMethod("x.ai/hooks/list"), map[string]any{"sessionId": attachedNativeID})
		if err != nil {
			return providerErrorList("hook", err, now)
		}
		body, err := UnwrapExtMethodResult("x.ai/hooks/list", raw)
		if err != nil {
			return providerErrorList("hook", err, now)
		}
		var resp struct {
			Hooks []struct {
				Event   string `json:"event"`
				Name    string `json:"name"`
				Matcher string `json:"matcher"`
				Command string `json:"command"`
			} `json:"hooks"`
		}
		_ = json.Unmarshal(body, &resp)
		items := make([]proxysdk.CustomizationItem, 0, len(resp.Hooks))
		seenBase := make(map[string]int, len(resp.Hooks))
		emitted := make(map[string]struct{}, len(resp.Hooks))
		for i, h := range resp.Hooks {
			ev := h.Event
			if ev == "" {
				ev = h.Name
			}
			if ev == "" {
				ev = "hook"
			}
			target := customscan.RedactShellCommandText(h.Command)
			items = append(items, proxysdk.CustomizationItem{
				ID:           uniqueCustomizationID(seenBase, emitted, "hook", "session:"+attachedNativeID, "x.ai/hooks/list", fmt.Sprintf("%s\x00%d\x00%s", ev, i, h.Command)),
				Kind:         "hook",
				Name:         customscan.TruncateUTF8(ev, 256),
				NativeType:   "grok.hook.command",
				NativeStatus: "effective",
				Activation:   "unknown",
				Scope:        proxysdk.CustomizationScope{Level: "workspace", Root: attachedCWD},
				Origin:       proxysdk.CustomizationOrigin{Kind: "unknown"},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "provider_api"},
				Hook: &proxysdk.HookCustomization{
					NativeEvent: ev,
					Matcher:     h.Matcher,
					Handler:     proxysdk.HookHandler{NativeType: "command", TargetSummary: customscan.TruncateUTF8(target, 4096)},
				},
			})
		}
		kept, truncated := customscan.CapItems(items)
		return proxysdk.CustomizationListResult{
			Kind: "hook", Status: "ok", Completeness: completeness(truncated, "effective"),
			ObservedAt: now, Items: kept, Truncated: truncated, Diagnostics: truncationDiagnostics("Hook", truncated),
		}

	default:
		return customscan.UnsupportedList(params.Kind, "provider_unsupported", "Grok rules expose no native enumeration surface.")
	}
}

func truncationDiagnostics(label string, truncated bool) []proxysdk.CustomizationDiagnostic {
	if !truncated {
		return []proxysdk.CustomizationDiagnostic{}
	}
	return []proxysdk.CustomizationDiagnostic{{
		Code:    "INVENTORY_TRUNCATED",
		Message: label + " inventory exceeded the item limit and was truncated.",
	}}
}

// DetailCustomization implements gian.proxy/2.3 customization.detail for Grok.
func DetailCustomization(
	ctx context.Context,
	cli *acp.Client,
	cliGen int64,
	attachedNativeID string,
	attachedCWD string,
	params proxysdk.CustomizationDetailParams,
) (proxysdk.CustomizationDetailResult, error) {
	if !proxysdk.IsCustomizationStableID(params.ID) {
		return proxysdk.CustomizationDetailResult{}, proxysdk.ErrConfigValueInvalid("Invalid customization id.")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if params.Kind == "rule" {
		return customscan.UnavailableDetail("rule", params.ID, "PROVIDER_INSPECTION_FAILED", "Grok rule detail is not supported by the runtime."), nil
	}
	listed := ListCustomization(ctx, cli, cliGen, attachedNativeID, attachedCWD, proxysdk.CustomizationListParams{
		Kind: params.Kind,
		CWD:  params.CWD,
	})
	for _, item := range listed.Items {
		if item.ID != params.ID {
			continue
		}
		if params.Kind == "skill" && item.Origin.Path != "" {
			text, trunc, ok := customscan.ReadHeadNoSymlink(item.Origin.Path, customscan.MaxDetailTextBytes)
			if ok {
				return proxysdk.CustomizationDetailResult{
					Kind: "skill", ID: params.ID, Status: "ok", ObservedAt: now, Text: text, Truncated: trunc,
				}, nil
			}
		}
		b, _ := json.MarshalIndent(item, "", "  ")
		return proxysdk.CustomizationDetailResult{
			Kind: params.Kind, ID: params.ID, Status: "ok", ObservedAt: now, Text: proxysdk.RedactCustomizationText(string(b)),
		}, nil
	}
	return customscan.UnavailableDetail(params.Kind, params.ID, "PROVIDER_INSPECTION_FAILED", "Item was not found."), nil
}

func providerErrorList(kind string, err error, now string) proxysdk.CustomizationListResult {
	return proxysdk.CustomizationListResult{
		Kind:         kind,
		Status:       "provider_unsupported",
		Completeness: "none",
		ObservedAt:   now,
		Items:        []proxysdk.CustomizationItem{},
		Diagnostics: []proxysdk.CustomizationDiagnostic{{
			Code:    "PROVIDER_INSPECTION_FAILED",
			Message: proxysdk.RedactSensitiveText(err.Error()),
		}},
	}
}

func completeness(truncated bool, base string) string {
	if truncated {
		return "partial"
	}
	return base
}
