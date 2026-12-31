package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type detailLocator struct {
	kind     string
	path     string
	selector string
}

// CustomizationScanner implements read-only gian.proxy/2.3 customization.list
// and customization.detail for Antigravity scanning ~/.gemini (MCP servers,
// skills, rules, plugins, and hooks) while strictly redacting/omitting secret
// values and honoring host_only isolation.
type CustomizationScanner struct {
	getenv func(string) string
	limits customscan.Limits

	mu     sync.Mutex
	memory map[string]detailLocator
}

// NewCustomizationScanner constructs an Antigravity customization scanner.
func NewCustomizationScanner(getenv func(string) string, limits customscan.Limits) *CustomizationScanner {
	if getenv == nil {
		getenv = os.Getenv
	}
	if limits.MaxScanEntries <= 0 {
		limits.MaxScanEntries = customscan.DefaultMaxScanEntries
	}
	if limits.Timeout <= 0 {
		limits.Timeout = customscan.DefaultTimeout
	}
	return &CustomizationScanner{
		getenv: getenv,
		limits: limits,
		memory: make(map[string]detailLocator),
	}
}

func (s *CustomizationScanner) remember(id, kind, path, selector string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.memory) >= 2000 {
		s.memory = make(map[string]detailLocator)
	}
	s.memory[id] = detailLocator{kind: kind, path: path, selector: selector}
}

func (s *CustomizationScanner) lookup(id string) (detailLocator, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	loc, ok := s.memory[id]
	return loc, ok
}

func (s *CustomizationScanner) userHome() string {
	if h := strings.TrimSpace(s.getenv("HOME")); h != "" && filepath.IsAbs(h) {
		return filepath.Clean(h)
	}
	return defaultOSUserHome()
}

func (s *CustomizationScanner) geminiRoot() string {
	home := s.userHome()
	if home == "" || !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".gemini")
}

func scopeKey(level, rootCWD string) string {
	if level == "workspace" && rootCWD != "" {
		return "workspace:" + rootCWD
	}
	return "user"
}

func (s *CustomizationScanner) isHostOnlyEnv() bool {
	return strings.TrimSpace(s.getenv("GIAN_AGENT_TOOL_PROFILE")) == string(proxysdk.HostOnly)
}

func hostOnlyListResult(kind string) proxysdk.CustomizationListResult {
	return proxysdk.CustomizationListResult{
		Kind:         kind,
		Status:       "ok",
		Completeness: "effective",
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        []proxysdk.CustomizationItem{},
		Truncated:    false,
		Diagnostics: []proxysdk.CustomizationDiagnostic{{
			Code:    "HOST_ONLY_ISOLATION",
			Message: "User and workspace customizations are hidden under host_only isolation.",
		}},
	}
}

// List implements customization.list for Antigravity.
func (s *CustomizationScanner) List(ctx context.Context, params proxysdk.CustomizationListParams, hostOnly bool) proxysdk.CustomizationListResult {
	scanCtx, cancel := context.WithTimeout(ctx, s.limits.Timeout)
	defer cancel()

	switch params.Kind {
	case "skill", "mcp", "rule", "plugin", "hook":
	default:
		return customscan.UnsupportedList(params.Kind, "proxy_unsupported", "Unsupported customization kind.")
	}

	if hostOnly || s.isHostOnlyEnv() {
		return hostOnlyListResult(params.Kind)
	}

	cwd := ""
	if p := strings.TrimSpace(params.CWD); p != "" && filepath.IsAbs(p) {
		cwd = filepath.Clean(p)
	}

	switch params.Kind {
	case "skill":
		return s.listSkills(scanCtx, cwd)
	case "mcp":
		return s.listMCP(scanCtx, cwd)
	case "rule":
		return s.listRules(scanCtx, cwd)
	case "plugin":
		return s.listPlugins(scanCtx, cwd)
	case "hook":
		return s.listHooks(scanCtx, cwd)
	default:
		return customscan.UnsupportedList(params.Kind, "proxy_unsupported", "Unsupported customization kind.")
	}
}

// Detail implements customization.detail for Antigravity.
func (s *CustomizationScanner) Detail(ctx context.Context, params proxysdk.CustomizationDetailParams, hostOnly bool) (proxysdk.CustomizationDetailResult, error) {
	if !proxysdk.IsCustomizationStableID(params.ID) {
		return proxysdk.CustomizationDetailResult{}, proxysdk.ErrConfigValueInvalid("Invalid customization id.")
	}
	if hostOnly || s.isHostOnlyEnv() {
		return customscan.UnavailableDetail(params.Kind, params.ID, "HOST_ONLY_ISOLATION", "Customization details are unavailable under host_only isolation."), nil
	}

	loc, ok := s.lookup(params.ID)
	if !ok {
		_ = s.List(ctx, proxysdk.CustomizationListParams{Kind: params.Kind, CWD: params.CWD}, false)
		loc, ok = s.lookup(params.ID)
	}
	if !ok || loc.kind != params.Kind {
		return customscan.UnavailableDetail(params.Kind, params.ID, "PROVIDER_INSPECTION_FAILED", "Item source is no longer resolvable."), nil
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	switch params.Kind {
	case "mcp":
		data, st := customscan.ReadBoundedNoSymlink(loc.path, customscan.MaxConfigFileBytes)
		if st != customscan.FileOK {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "Item source could not be read."), nil
		}
		var parsed map[string]any
		if json.Unmarshal(data, &parsed) != nil || parsed == nil {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_MALFORMED", "Item source is not valid JSON."), nil
		}
		servers, _ := parsed["mcpServers"].(map[string]any)
		rawCfg, exists := servers[loc.selector]
		if !exists {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "MCP server not found."), nil
		}
		sanitized := sanitizeMCPServerConfig(rawCfg)
		b, _ := json.MarshalIndent(map[string]any{loc.selector: sanitized}, "", "  ")
		text := proxysdk.RedactCustomizationText(string(b))
		truncated := false
		if len(text) > customscan.MaxDetailTextBytes {
			text = customscan.TruncateUTF8(text, customscan.MaxDetailTextBytes)
			truncated = true
		}
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       text,
			Truncated:  truncated,
		}, nil

	case "plugin":
		data, st := customscan.ReadBoundedNoSymlink(loc.path, customscan.MaxConfigFileBytes)
		if st != customscan.FileOK {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "Item source could not be read."), nil
		}
		var parsed any
		if json.Unmarshal(data, &parsed) != nil {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_MALFORMED", "Plugin manifest is not valid JSON."), nil
		}
		b, _ := json.MarshalIndent(proxysdk.RedactToolValue(parsed), "", "  ")
		text := proxysdk.RedactCustomizationText(string(b))
		truncated := false
		if len(text) > customscan.MaxDetailTextBytes {
			text = customscan.TruncateUTF8(text, customscan.MaxDetailTextBytes)
			truncated = true
		}
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       text,
			Truncated:  truncated,
		}, nil

	case "hook":
		parts := strings.Split(loc.selector, "\x00")
		event, matcher, cmd := "", "", ""
		if len(parts) > 0 {
			event = parts[0]
		}
		if len(parts) > 1 {
			matcher = parts[1]
		}
		if len(parts) > 2 {
			cmd = parts[2]
		}
		b, _ := json.MarshalIndent(map[string]any{
			"event":   event,
			"matcher": matcher,
			"command": customscan.RedactShellCommandText(cmd),
		}, "", "  ")
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       proxysdk.RedactCustomizationText(string(b)),
			Truncated:  false,
		}, nil

	default:
		text, truncated, ok := customscan.ReadHeadNoSymlink(loc.path, customscan.MaxDetailTextBytes)
		if !ok {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "Item source could not be read."), nil
		}
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       proxysdk.RedactCustomizationText(proxysdk.RedactToolText(text)),
			Truncated:  truncated,
		}, nil
	}
}

// sanitizeMCPServerConfig strips/redacts all secret-bearing fields from an MCP
// server entry: env values and HTTP header values are replaced with
// RedactedPlaceholder, URLs strip userinfo/query/fragment, and credential CLI
// arguments are redacted.
func sanitizeMCPServerConfig(raw any) any {
	cfg, ok := raw.(map[string]any)
	if !ok {
		return proxysdk.RedactToolValue(raw)
	}
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		switch strings.ToLower(k) {
		case "env", "headers", "httpheaders":
			if m, ok := v.(map[string]any); ok {
				redactedMap := make(map[string]any, len(m))
				for ek := range m {
					redactedMap[ek] = proxysdk.RedactedPlaceholder
				}
				out[k] = redactedMap
			} else {
				out[k] = proxysdk.RedactedPlaceholder
			}
		case "args":
			if arr, ok := v.([]any); ok {
				strArgs := make([]string, 0, len(arr))
				for _, elem := range arr {
					if s, ok := elem.(string); ok {
						strArgs = append(strArgs, s)
					}
				}
				redacted := proxysdk.RedactCredentialArgs(strArgs)
				res := make([]any, len(redacted))
				for i, a := range redacted {
					res[i] = proxysdk.RedactCustomizationText(a)
				}
				out[k] = res
			} else {
				out[k] = proxysdk.RedactToolValue(v)
			}
		case "url", "serverurl":
			if s, ok := v.(string); ok {
				out[k] = proxysdk.RedactCustomizationTarget(s)
			} else {
				out[k] = proxysdk.RedactToolValue(v)
			}
		default:
			if proxysdk.IsSensitiveKey(k) {
				out[k] = proxysdk.RedactedPlaceholder
			} else {
				out[k] = proxysdk.RedactToolValue(v)
			}
		}
	}
	return out
}

type agyPluginRef struct {
	dirName  string
	dirPath  string
	manifest string
	name     string
	desc     string
	enabled  bool
	level    string
	rootCWD  string
}

func (s *CustomizationScanner) loadPluginOverrides(geminiRoot string) map[string]bool {
	overrides := make(map[string]bool)
	if geminiRoot == "" {
		return overrides
	}
	data, st := customscan.ReadBoundedNoSymlink(filepath.Join(geminiRoot, "config", "config.json"), customscan.MaxConfigFileBytes)
	if st != customscan.FileOK {
		return overrides
	}
	var doc struct {
		Plugins map[string]struct {
			Enabled *bool `json:"enabled"`
		} `json:"plugins"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return overrides
	}
	for k, v := range doc.Plugins {
		if v.Enabled != nil {
			overrides[k] = *v.Enabled
		}
	}
	return overrides
}

func (s *CustomizationScanner) discoverPlugins(geminiRoot, cwd string, diags *[]proxysdk.CustomizationDiagnostic) []agyPluginRef {
	overrides := s.loadPluginOverrides(geminiRoot)
	var out []agyPluginRef
	seenDir := make(map[string]bool)

	scanPluginsRoot := func(pluginsDir, level, rootCWD string) {
		entries, err := os.ReadDir(pluginsDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			dirName := entry.Name()
			dirPath := filepath.Join(pluginsDir, dirName)
			if seenDir[dirPath] {
				continue
			}
			manifest := ""
			for _, candidate := range []string{
				filepath.Join(dirPath, "plugin.json"),
				filepath.Join(dirPath, ".antigravity-plugin", "plugin.json"),
				filepath.Join(dirPath, ".gemini-plugin", "plugin.json"),
			} {
				if customscan.OpenReadable(candidate) {
					manifest = candidate
					break
				}
			}
			if manifest == "" {
				continue
			}
			seenDir[dirPath] = true
			data, st := customscan.ReadBoundedNoSymlink(manifest, customscan.MaxConfigFileBytes)
			if st != customscan.FileOK {
				customscan.AddDiagnostic(diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_UNREADABLE",
					Message: "Plugin manifest for " + customscan.TruncateUTF8(dirName, 128) + " could not be read.",
				})
				continue
			}
			var meta struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Disabled    bool   `json:"disabled"`
			}
			if json.Unmarshal(data, &meta) != nil {
				customscan.AddDiagnostic(diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_MALFORMED",
					Message: "Plugin manifest for " + customscan.TruncateUTF8(dirName, 128) + " is not valid JSON.",
				})
				continue
			}
			name := strings.TrimSpace(meta.Name)
			if name == "" {
				name = dirName
			}
			enabled := !meta.Disabled
			if ov, ok := overrides[dirName]; ok {
				enabled = ov
			}
			out = append(out, agyPluginRef{
				dirName:  dirName,
				dirPath:  dirPath,
				manifest: manifest,
				name:     name,
				desc:     strings.TrimSpace(meta.Description),
				enabled:  enabled,
				level:    level,
				rootCWD:  rootCWD,
			})
		}
	}

	if geminiRoot != "" {
		scanPluginsRoot(filepath.Join(geminiRoot, "config", "plugins"), "user", "")
		scanPluginsRoot(filepath.Join(geminiRoot, "antigravity-cli", "plugins"), "user", "")
	}
	if cwd != "" {
		scanPluginsRoot(filepath.Join(cwd, ".agents", "plugins"), "workspace", cwd)
		scanPluginsRoot(filepath.Join(cwd, ".agent", "plugins"), "workspace", cwd)
	}
	return out
}

func (s *CustomizationScanner) listMCP(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	seenID := make(map[string]bool)

	scanFile := func(path, level, rootCWD, originKind, pluginLabel string) {
		data, st := customscan.ReadBoundedNoSymlink(path, customscan.MaxConfigFileBytes)
		if st == customscan.FileMissing {
			return
		}
		if st != customscan.FileOK {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_UNREADABLE",
				Message: filepath.Base(path) + " could not be read within bounds.",
			})
			return
		}
		var parsed map[string]any
		if json.Unmarshal(data, &parsed) != nil || parsed == nil {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_MALFORMED",
				Message: filepath.Base(path) + " is not valid JSON.",
			})
			return
		}
		servers, ok := parsed["mcpServers"].(map[string]any)
		if !ok {
			return
		}
		names := make([]string, 0, len(servers))
		for n := range servers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			cfg, ok := servers[name].(map[string]any)
			if !ok {
				customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_MALFORMED",
					Message: "MCP server " + customscan.TruncateUTF8(name, 200) + " has a malformed configuration.",
				})
				continue
			}
			rawURL, _ := cfg["url"].(string)
			if rawURL == "" {
				rawURL, _ = cfg["serverUrl"].(string)
			}
			rawCmd, _ := cfg["command"].(string)
			rawType, _ := cfg["type"].(string)

			transport := "other"
			switch strings.ToLower(strings.TrimSpace(rawType)) {
			case "http", "streamable_http", "streamable-http":
				transport = "http"
			case "sse":
				transport = "sse"
			case "stdio":
				transport = "stdio"
			default:
				if rawURL != "" {
					transport = "http"
				} else if rawCmd != "" {
					transport = "stdio"
				}
			}

			target := ""
			if rawURL != "" {
				target = proxysdk.RedactCustomizationTarget(rawURL)
			} else if rawCmd != "" {
				target = filepath.Base(rawCmd)
			}

			id := proxysdk.StableCustomizationID(PluginID, "mcp", scopeKey(level, rootCWD), path, name)
			if seenID[id] {
				continue
			}
			seenID[id] = true
			s.remember(id, "mcp", path, name)
			scope := proxysdk.CustomizationScope{Level: level}
			if level == "workspace" && rootCWD != "" {
				scope.Root = rootCWD
			}
			origin := proxysdk.CustomizationOrigin{Kind: originKind, Path: path}
			if pluginLabel != "" {
				origin.Label = customscan.TruncateUTF8(pluginLabel, 256)
			}
			activation := "enabled"
			if dis, ok := cfg["disabled"].(bool); ok && dis {
				activation = "disabled"
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           id,
				Kind:         "mcp",
				Name:         customscan.TruncateUTF8(name, 256),
				NativeType:   "antigravity.mcp",
				NativeStatus: "configured",
				Activation:   activation,
				Scope:        scope,
				Origin:       origin,
				Discovery:    proxysdk.CustomizationDiscovery{Method: "config_parse"},
				MCP: &proxysdk.MCPCustomization{
					Transport:     transport,
					TargetSummary: target,
				},
			})
		}
	}

	geminiRoot := s.geminiRoot()
	if geminiRoot != "" && s.getenv(envVarDisableUserMCP) != "1" {
		scanFile(filepath.Join(geminiRoot, "config", "mcp_config.json"), "user", "", "user_file", "")
		scanFile(filepath.Join(geminiRoot, "antigravity", "mcp_config.json"), "user", "", "user_file", "")
		for _, pl := range s.discoverPlugins(geminiRoot, "", &diags) {
			if !pl.enabled {
				continue
			}
			scanFile(filepath.Join(pl.dirPath, "mcp_config.json"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}
	if cwd != "" {
		scanFile(filepath.Join(cwd, ".agents", "mcp_config.json"), "workspace", cwd, "project_file", "")
		scanFile(filepath.Join(cwd, ".agent", "mcp_config.json"), "workspace", cwd, "project_file", "")
		for _, pl := range s.discoverPlugins("", cwd, &diags) {
			if !pl.enabled {
				continue
			}
			scanFile(filepath.Join(pl.dirPath, "mcp_config.json"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}

	return finishCustomizationList("mcp", items, diags)
}

func (s *CustomizationScanner) listSkills(ctx context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	seenID := make(map[string]bool)

	scanSkillsDir := func(skillsDir, level, rootCWD, originKind, pluginLabel string) {
		capped, err := customscan.WalkDirectories(ctx, skillsDir, s.limits.MaxScanEntries, nil, func(fullPath string, info os.FileInfo) error {
			if info.IsDir() || info.Name() != "SKILL.md" {
				return nil
			}
			data, st := customscan.ReadBoundedNoSymlink(fullPath, customscan.MaxConfigFileBytes)
			if st != customscan.FileOK {
				customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_UNREADABLE",
					Message: "Skill file " + filepath.Base(filepath.Dir(fullPath)) + "/SKILL.md could not be read.",
				})
				return nil
			}
			content := string(data)
			name, desc := customscan.ParseSkillFrontmatter(content)
			if name == "" {
				name = filepath.Base(filepath.Dir(fullPath))
			}
			if desc == "" {
				desc = customscan.FallbackDescription(content)
			}
			id := proxysdk.StableCustomizationID(PluginID, "skill", scopeKey(level, rootCWD), fullPath, name)
			if seenID[id] {
				return nil
			}
			seenID[id] = true
			s.remember(id, "skill", fullPath, "")
			scope := proxysdk.CustomizationScope{Level: level}
			if level == "workspace" && rootCWD != "" {
				scope.Root = rootCWD
			}
			origin := proxysdk.CustomizationOrigin{Kind: originKind, Path: fullPath}
			if pluginLabel != "" {
				origin.Label = customscan.TruncateUTF8(pluginLabel, 256)
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           id,
				Kind:         "skill",
				Name:         customscan.TruncateUTF8(proxysdk.RedactSensitiveText(name), 256),
				Description:  customscan.TruncateUTF8(proxysdk.RedactCustomizationText(desc), 1024),
				NativeType:   "antigravity.skill",
				NativeStatus: "configured",
				Activation:   "enabled",
				Scope:        scope,
				Origin:       origin,
				Discovery:    proxysdk.CustomizationDiscovery{Method: "disk_scan"},
				Skill: &proxysdk.SkillCustomization{
					Format:         "agent-skill",
					EntryPath:      fullPath,
					Invocation:     "/" + strings.TrimPrefix(name, "/"),
					UserInvocable:  proxysdk.BoolPtr(true),
					ModelInvocable: proxysdk.BoolPtr(true),
				},
			})
			return nil
		})
		if err != nil {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SCAN_TIMEOUT",
				Message: "Skill directory scan timed out before completing.",
			})
		} else if capped {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "INVENTORY_TRUNCATED",
				Message: "Skill directory scan reached the entry limit.",
			})
		}
	}

	geminiRoot := s.geminiRoot()
	if geminiRoot != "" {
		scanSkillsDir(filepath.Join(geminiRoot, "config", "skills"), "user", "", "user_file", "")
		scanSkillsDir(filepath.Join(geminiRoot, "antigravity-cli", "skills"), "user", "", "user_file", "")
		for _, pl := range s.discoverPlugins(geminiRoot, "", &diags) {
			if !pl.enabled {
				continue
			}
			scanSkillsDir(filepath.Join(pl.dirPath, "skills"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}
	if cwd != "" {
		scanSkillsDir(filepath.Join(cwd, ".agents", "skills"), "workspace", cwd, "project_file", "")
		scanSkillsDir(filepath.Join(cwd, ".agent", "skills"), "workspace", cwd, "project_file", "")
		for _, pl := range s.discoverPlugins("", cwd, &diags) {
			if !pl.enabled {
				continue
			}
			scanSkillsDir(filepath.Join(pl.dirPath, "skills"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}

	return finishCustomizationList("skill", items, diags)
}

func (s *CustomizationScanner) listRules(ctx context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	seenID := make(map[string]bool)

	addRuleFile := func(path, level, rootCWD, originKind, pluginLabel string) {
		data, st := customscan.ReadBoundedNoSymlink(path, customscan.MaxConfigFileBytes)
		if st == customscan.FileMissing {
			return
		}
		if st != customscan.FileOK {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_UNREADABLE",
				Message: filepath.Base(path) + " could not be read within bounds.",
			})
			return
		}
		content := string(data)
		name, desc := customscan.ParseSkillFrontmatter(content)
		if name == "" {
			name = filepath.Base(path)
		}
		if desc == "" {
			desc = customscan.FallbackDescription(content)
		}
		lineCount := strings.Count(content, "\n") + 1
		paths := customscan.ParseRulePaths(content)
		appliesTo := strings.Join(paths, ", ")
		id := proxysdk.StableCustomizationID(PluginID, "rule", scopeKey(level, rootCWD), path, name)
		if seenID[id] {
			return
		}
		seenID[id] = true
		s.remember(id, "rule", path, "")
		scope := proxysdk.CustomizationScope{Level: level}
		if level == "workspace" && rootCWD != "" {
			scope.Root = rootCWD
		}
		origin := proxysdk.CustomizationOrigin{Kind: originKind, Path: path}
		if pluginLabel != "" {
			origin.Label = customscan.TruncateUTF8(pluginLabel, 256)
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:           id,
			Kind:         "rule",
			Name:         customscan.TruncateUTF8(proxysdk.RedactSensitiveText(name), 256),
			Description:  customscan.TruncateUTF8(proxysdk.RedactCustomizationText(desc), 1024),
			NativeType:   "antigravity.rule",
			NativeStatus: "configured",
			Activation:   "enabled",
			Scope:        scope,
			Origin:       origin,
			Discovery:    proxysdk.CustomizationDiscovery{Method: "disk_scan"},
			Rule: &proxysdk.RuleCustomization{
				AppliesTo: appliesTo,
				LineCount: proxysdk.IntPtr(lineCount),
				Truncated: len(data) > 24000,
				Status:    "loaded",
			},
		})
	}

	scanRulesDir := func(rulesDir, level, rootCWD, originKind, pluginLabel string) {
		capped, err := customscan.WalkDirectories(ctx, rulesDir, s.limits.MaxScanEntries, nil, func(fullPath string, info os.FileInfo) error {
			if info.IsDir() || !strings.HasSuffix(strings.ToLower(info.Name()), ".md") {
				return nil
			}
			addRuleFile(fullPath, level, rootCWD, originKind, pluginLabel)
			return nil
		})
		if err != nil {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SCAN_TIMEOUT",
				Message: "Rule directory scan timed out before completing.",
			})
		} else if capped {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "INVENTORY_TRUNCATED",
				Message: "Rule directory scan reached the entry limit.",
			})
		}
	}

	geminiRoot := s.geminiRoot()
	if geminiRoot != "" {
		addRuleFile(filepath.Join(geminiRoot, "GEMINI.md"), "user", "", "user_file", "")
		addRuleFile(filepath.Join(geminiRoot, "AGENTS.md"), "user", "", "user_file", "")
		addRuleFile(filepath.Join(geminiRoot, "config", "GEMINI.md"), "user", "", "user_file", "")
		addRuleFile(filepath.Join(geminiRoot, "config", "AGENTS.md"), "user", "", "user_file", "")
		scanRulesDir(filepath.Join(geminiRoot, "config", "rules"), "user", "", "user_file", "")
		for _, pl := range s.discoverPlugins(geminiRoot, "", &diags) {
			if !pl.enabled {
				continue
			}
			scanRulesDir(filepath.Join(pl.dirPath, "rules"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}
	if cwd != "" {
		addRuleFile(filepath.Join(cwd, "GEMINI.md"), "workspace", cwd, "project_file", "")
		addRuleFile(filepath.Join(cwd, "AGENTS.md"), "workspace", cwd, "project_file", "")
		scanRulesDir(filepath.Join(cwd, ".agents", "rules"), "workspace", cwd, "project_file", "")
		scanRulesDir(filepath.Join(cwd, ".agent", "rules"), "workspace", cwd, "project_file", "")
		for _, pl := range s.discoverPlugins("", cwd, &diags) {
			if !pl.enabled {
				continue
			}
			scanRulesDir(filepath.Join(pl.dirPath, "rules"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}

	return finishCustomizationList("rule", items, diags)
}

func (s *CustomizationScanner) listPlugins(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	seenID := make(map[string]bool)

	geminiRoot := s.geminiRoot()
	for _, pl := range s.discoverPlugins(geminiRoot, cwd, &diags) {
		id := proxysdk.StableCustomizationID(PluginID, "plugin", scopeKey(pl.level, pl.rootCWD), pl.manifest, pl.dirName)
		if seenID[id] {
			continue
		}
		seenID[id] = true
		s.remember(id, "plugin", pl.manifest, pl.dirName)
		scope := proxysdk.CustomizationScope{Level: pl.level}
		if pl.level == "workspace" && pl.rootCWD != "" {
			scope.Root = pl.rootCWD
		}
		originKind := "user_file"
		if pl.level == "workspace" {
			originKind = "project_file"
		}
		activation := "enabled"
		if !pl.enabled {
			activation = "disabled"
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:           id,
			Kind:         "plugin",
			Name:         customscan.TruncateUTF8(proxysdk.RedactSensitiveText(pl.name), 256),
			Description:  customscan.TruncateUTF8(proxysdk.RedactCustomizationText(pl.desc), 1024),
			NativeType:   "antigravity.plugin",
			NativeStatus: "configured",
			Activation:   activation,
			Scope:        scope,
			Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: pl.manifest},
			Discovery:    proxysdk.CustomizationDiscovery{Method: "disk_scan"},
		})
	}

	return finishCustomizationList("plugin", items, diags)
}

func (s *CustomizationScanner) listHooks(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	seenID := make(map[string]bool)

	scanHooksFile := func(path, level, rootCWD, originKind, pluginLabel string) {
		data, st := customscan.ReadBoundedNoSymlink(path, customscan.MaxConfigFileBytes)
		if st == customscan.FileMissing {
			return
		}
		if st != customscan.FileOK {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_UNREADABLE",
				Message: filepath.Base(path) + " could not be read within bounds.",
			})
			return
		}
		var parsed map[string]any
		if json.Unmarshal(data, &parsed) != nil || parsed == nil {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_MALFORMED",
				Message: filepath.Base(path) + " is not valid JSON.",
			})
			return
		}
		hooksMap, _ := parsed["hooks"].(map[string]any)
		if hooksMap == nil {
			hooksMap = parsed
		}
		events := make([]string, 0, len(hooksMap))
		for ev := range hooksMap {
			events = append(events, ev)
		}
		sort.Strings(events)
		for _, ev := range events {
			rawList, ok := hooksMap[ev].([]any)
			if !ok {
				continue
			}
			for _, rawEntry := range rawList {
				entry, ok := rawEntry.(map[string]any)
				if !ok {
					continue
				}
				matcher, _ := entry["matcher"].(string)
				cmd, _ := entry["command"].(string)
				if cmd == "" {
					if nested, ok := entry["hooks"].([]any); ok {
						for _, nh := range nested {
							nm, _ := nh.(map[string]any)
							if nc, ok := nm["command"].(string); ok && nc != "" {
								addHookItem(s, &items, seenID, path, level, rootCWD, originKind, pluginLabel, ev, matcher, nc)
							}
						}
					}
					continue
				}
				addHookItem(s, &items, seenID, path, level, rootCWD, originKind, pluginLabel, ev, matcher, cmd)
			}
		}
	}

	geminiRoot := s.geminiRoot()
	if geminiRoot != "" {
		scanHooksFile(filepath.Join(geminiRoot, "config", "hooks.json"), "user", "", "user_file", "")
		for _, pl := range s.discoverPlugins(geminiRoot, "", &diags) {
			if !pl.enabled {
				continue
			}
			scanHooksFile(filepath.Join(pl.dirPath, "hooks.json"), pl.level, pl.rootCWD, "plugin", pl.name)
		}
	}
	if cwd != "" {
		scanHooksFile(filepath.Join(cwd, ".agents", "hooks.json"), "workspace", cwd, "project_file", "")
		scanHooksFile(filepath.Join(cwd, ".agent", "hooks.json"), "workspace", cwd, "project_file", "")
	}

	return finishCustomizationList("hook", items, diags)
}

func addHookItem(
	s *CustomizationScanner,
	items *[]proxysdk.CustomizationItem,
	seenID map[string]bool,
	path, level, rootCWD, originKind, pluginLabel, ev, matcher, cmd string,
) {
	redactedCmd := customscan.RedactShellCommandText(cmd)
	identity := ev + "\x00" + matcher + "\x00" + redactedCmd
	id := proxysdk.StableCustomizationID(PluginID, "hook", scopeKey(level, rootCWD), path, identity)
	if seenID[id] {
		return
	}
	seenID[id] = true
	s.remember(id, "hook", path, identity)
	scope := proxysdk.CustomizationScope{Level: level}
	if level == "workspace" && rootCWD != "" {
		scope.Root = rootCWD
	}
	origin := proxysdk.CustomizationOrigin{Kind: originKind, Path: path}
	if pluginLabel != "" {
		origin.Label = customscan.TruncateUTF8(pluginLabel, 256)
	}
	*items = append(*items, proxysdk.CustomizationItem{
		ID:           id,
		Kind:         "hook",
		Name:         customscan.TruncateUTF8(ev, 256),
		NativeType:   "antigravity.hook",
		NativeStatus: "configured",
		Activation:   "enabled",
		Scope:        scope,
		Origin:       origin,
		Discovery:    proxysdk.CustomizationDiscovery{Method: "config_parse"},
		Hook: &proxysdk.HookCustomization{
			NativeEvent: ev,
			Matcher:     customscan.TruncateUTF8(matcher, 256),
			Handler: proxysdk.HookHandler{
				NativeType:    "command",
				TargetSummary: customscan.TruncateUTF8(redactedCmd, 256),
			},
		},
	})
}

func finishCustomizationList(kind string, items []proxysdk.CustomizationItem, diags []proxysdk.CustomizationDiagnostic) proxysdk.CustomizationListResult {
	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	if truncated {
		customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
			Code:    "INVENTORY_TRUNCATED",
			Message: "Customization inventory exceeded the item limit and was truncated.",
		})
	}
	completeness := "configured"
	if truncated || len(diags) > 0 {
		completeness = "partial"
	}
	return proxysdk.CustomizationListResult{
		Kind:         kind,
		Status:       "ok",
		Completeness: completeness,
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}
}
