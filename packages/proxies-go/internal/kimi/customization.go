package kimi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

// CustomizationScanner implements gian.proxy/2.3 customization.list and detail
// for Kimi Code across skill, mcp, hook, and rule kinds using internal/customscan.
type CustomizationScanner struct {
	getenv func(string) string
	limits customscan.Limits

	mu     sync.Mutex
	memory map[string]detailLocator
}

// NewCustomizationScanner creates a Kimi customization disk scanner.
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

// List implements customization.list for Kimi Code.
func (s *CustomizationScanner) List(ctx context.Context, params proxysdk.CustomizationListParams) proxysdk.CustomizationListResult {
	scanCtx, cancel := context.WithTimeout(ctx, s.limits.Timeout)
	defer cancel()

	switch params.Kind {
	case "skill":
		return s.listSkills(scanCtx, params.CWD)
	case "mcp":
		return s.listMCP(scanCtx, params.CWD)
	case "hook":
		return s.listHooks(scanCtx, params.CWD)
	case "rule":
		return s.listRules(scanCtx, params.CWD)
	default:
		return customscan.UnsupportedList(params.Kind, "proxy_unsupported", "Unsupported customization kind.")
	}
}

// Detail implements customization.detail for Kimi Code.
func (s *CustomizationScanner) Detail(ctx context.Context, params proxysdk.CustomizationDetailParams) (proxysdk.CustomizationDetailResult, error) {
	if !proxysdk.IsCustomizationStableID(params.ID) {
		return proxysdk.CustomizationDetailResult{}, proxysdk.ErrConfigValueInvalid("Invalid customization id.")
	}
	loc, ok := s.lookup(params.ID)
	if !ok {
		_ = s.List(ctx, proxysdk.CustomizationListParams{Kind: params.Kind, CWD: params.CWD})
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
		if json.Unmarshal(data, &parsed) != nil {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_MALFORMED", "Item source is not valid JSON."), nil
		}
		servers, _ := parsed["mcpServers"].(map[string]any)
		raw, ok := servers[loc.selector]
		if !ok {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "MCP server not found."), nil
		}
		b, _ := json.MarshalIndent(map[string]any{loc.selector: proxysdk.RedactSensitiveValue(raw)}, "", "  ")
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       proxysdk.RedactCustomizationText(string(b)),
			Truncated:  false,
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
			"command": cmd,
		}, "", "  ")
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       string(b),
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
			Text:       text,
			Truncated:  truncated,
		}, nil
	}
}

type kimiSkillFrontmatter struct {
	name                   string
	description            string
	skillType              string
	disableModelInvocation bool
}

func parseKimiSkillFrontmatter(content string) kimiSkillFrontmatter {
	var out kimiSkillFrontmatter
	trimmed := strings.TrimPrefix(content, "\xef\xbb\xbf")
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return out
	}
	rest := trimmed[4:]
	if strings.HasPrefix(trimmed, "---\r\n") {
		rest = trimmed[5:]
	}
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return out
	}
	block := rest[:endIdx]
	for _, rawLine := range strings.Split(block, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		val = strings.Trim(val, `"'`)
		switch strings.ToLower(key) {
		case "name":
			out.name = val
		case "description":
			out.description = val
		case "type":
			out.skillType = val
		case "disablemodelinvocation", "disable-model-invocation":
			out.disableModelInvocation = strings.EqualFold(val, "true")
		}
	}
	return out
}

func resolveKimiExtraSkillDir(dir, userHome, declaringDir string) string {
	expanded := dir
	if dir == "~" && userHome != "" {
		expanded = userHome
	} else if strings.HasPrefix(dir, "~/") && userHome != "" {
		expanded = filepath.Join(userHome, dir[2:])
	}
	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded)
	}
	return filepath.Clean(filepath.Join(declaringDir, expanded))
}

func (s *CustomizationScanner) listSkills(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	home := ResolveKimiCodeHome(s.getenv)
	uHome := userHomeDir(s.getenv)

	addSkillItem := func(entryPath, fallbackName, level, rootCWD string, data []byte) {
		fm := parseKimiSkillFrontmatter(string(data))
		name := fm.name
		if name == "" {
			name = fallbackName
		}
		name = customscan.TruncateUTF8(name, 256)
		desc := fm.description
		if desc == "" {
			desc = customscan.FallbackDescription(string(data))
		}
		skillType := fm.skillType
		if skillType == "" {
			skillType = "prompt"
		}
		modelInvocable := skillType != "flow" && !fm.disableModelInvocation
		originKind := "user_file"
		sk := "user"
		if level != "user" {
			originKind = "project_file"
			sk = "workspace:" + rootCWD
		}
		absEntry, _ := filepath.Abs(entryPath)
		id := proxysdk.StableCustomizationID(PluginID, "skill", sk, absEntry, name)
		s.remember(id, "skill", absEntry, "")
		scope := proxysdk.CustomizationScope{Level: level}
		if level == "workspace" && rootCWD != "" {
			scope.Root = rootCWD
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:           id,
			Kind:         "skill",
			Name:         name,
			Description:  customscan.TruncateUTF8(desc, 4096),
			NativeType:   "kimi.skill",
			NativeStatus: "configured",
			Activation:   "unknown",
			Scope:        scope,
			Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: absEntry},
			Discovery:    proxysdk.CustomizationDiscovery{Method: "filesystem_scan"},
			Skill: &proxysdk.SkillCustomization{
				Format:         "agent-skill",
				EntryPath:      absEntry,
				Invocation:     "/" + name,
				UserInvocable:  proxysdk.BoolPtr(true),
				ModelInvocable: proxysdk.BoolPtr(modelInvocable),
			},
		})
	}

	scanSkillDir := func(root, level, rootCWD string) {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return
		}
		rootInfo, err := os.Stat(resolvedRoot)
		if err != nil || !rootInfo.IsDir() {
			return
		}
		pending := []string{resolvedRoot}
		scanned := 0
		capped := false
		for len(pending) > 0 {
			dir := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				continue
			}
			for _, e := range entries {
				ename := e.Name()
				if strings.HasPrefix(ename, ".") || ename == "node_modules" {
					continue
				}
				if scanned >= s.limits.MaxScanEntries {
					capped = true
					continue
				}
				scanned++
				full := filepath.Join(dir, ename)
				si, serr := os.Lstat(full)
				if serr != nil || si.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if si.IsDir() {
					entryPath := filepath.Join(full, "SKILL.md")
					data, st := customscan.ReadBoundedNoSymlink(entryPath, customscan.MaxDetailTextBytes)
					if st == customscan.FileOversized || st == customscan.FileUnreadable {
						customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
							Code:    "SOURCE_UNREADABLE",
							Message: "Skill " + customscan.TruncateUTF8(ename, 200) + " could not be read within bounds.",
						})
					} else if st == customscan.FileOK {
						addSkillItem(entryPath, ename, level, rootCWD, data)
					}
					pending = append(pending, full)
					continue
				}
				if si.Mode().IsRegular() && strings.HasSuffix(ename, ".md") && !strings.HasPrefix(ename, "SKILL.") {
					data, st := customscan.ReadBoundedNoSymlink(full, customscan.MaxDetailTextBytes)
					if st == customscan.FileOversized || st == customscan.FileUnreadable {
						customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
							Code:    "SOURCE_UNREADABLE",
							Message: "Skill " + customscan.TruncateUTF8(ename, 200) + " could not be read within bounds.",
						})
						continue
					}
					if st != customscan.FileOK {
						continue
					}
					addSkillItem(full, strings.TrimSuffix(ename, ".md"), level, rootCWD, data)
				}
			}
		}
		if capped {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "Skill directory scan stopped at the entry bound; some skills were not enumerated.",
			})
		}
	}

	userDirs := []string{filepath.Join(home, "skills")}
	if uHome != "" {
		userDirs = append(userDirs, filepath.Join(uHome, ".agents", "skills"))
	}
	var projectDirs []string
	if cwd != "" {
		projectDirs = append(projectDirs,
			filepath.Join(cwd, ".kimi-code", "skills"),
			filepath.Join(cwd, ".agents", "skills"),
		)
	}

	type extraDir struct {
		path  string
		scope string
	}
	var extraDirs []extraDir
	userCfgPath := filepath.Join(home, "config.toml")
	if data, st := customscan.ReadBoundedNoSymlink(userCfgPath, customscan.MaxConfigFileBytes); st == customscan.FileOK {
		parsed := customscan.ParseKimiConfigTOML(string(data))
		if parsed.Malformed {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_MALFORMED",
				Message: filepath.Base(userCfgPath) + " contains hooks or extra_skill_dirs this Proxy cannot parse.",
			})
		}
		for _, extra := range parsed.ExtraSkillDirs {
			if len(extraDirs) >= 50 {
				break
			}
			extraDirs = append(extraDirs, extraDir{
				path:  resolveKimiExtraSkillDir(extra, uHome, filepath.Dir(userCfgPath)),
				scope: "user",
			})
		}
	}
	if cwd != "" {
		projCfgPath := filepath.Join(cwd, ".kimi-code", "config.toml")
		if data, st := customscan.ReadBoundedNoSymlink(projCfgPath, customscan.MaxConfigFileBytes); st == customscan.FileOK {
			parsed := customscan.ParseKimiConfigTOML(string(data))
			if parsed.Malformed {
				customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_MALFORMED",
					Message: filepath.Base(projCfgPath) + " contains hooks or extra_skill_dirs this Proxy cannot parse.",
				})
			}
			for _, extra := range parsed.ExtraSkillDirs {
				if len(extraDirs) >= 50 {
					break
				}
				extraDirs = append(extraDirs, extraDir{
					path:  resolveKimiExtraSkillDir(extra, uHome, filepath.Dir(projCfgPath)),
					scope: "workspace",
				})
			}
		}
	}

	for _, d := range userDirs {
		scanSkillDir(d, "user", cwd)
	}
	for _, d := range projectDirs {
		scanSkillDir(d, "workspace", cwd)
	}
	for _, ex := range extraDirs {
		scanSkillDir(ex.path, ex.scope, cwd)
	}
	// Plugin-provided skills live behind installed plugin manifests and are not enumerated.
	pluginsDir := filepath.Join(home, "plugins")
	if pi, perr := os.Lstat(pluginsDir); perr == nil && pi.Mode()&os.ModeSymlink == 0 && pi.IsDir() {
		if entries, rerr := os.ReadDir(pluginsDir); rerr == nil && len(entries) > 0 {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "Plugin-provided skills are not enumerated by this Proxy version.",
			})
		}
	}

	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	if truncated {
		customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
			Code:    "INVENTORY_TRUNCATED",
			Message: "Skill inventory exceeded the item limit and was truncated.",
		})
	}
	completeness := "configured"
	if truncated || len(diags) > 0 {
		completeness = "partial"
	}
	return proxysdk.CustomizationListResult{
		Kind:         "skill",
		Status:       "ok",
		Completeness: completeness,
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}
}

func (s *CustomizationScanner) listMCP(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	home := ResolveKimiCodeHome(s.getenv)

	scanFile := func(path, level, rootCWD string) {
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
		if json.Unmarshal(data, &parsed) != nil {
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
		originKind := "user_file"
		sk := "user"
		if level != "user" {
			originKind = "project_file"
			sk = "workspace:" + rootCWD
		}
		for name, rawCfg := range servers {
			cfg, ok := rawCfg.(map[string]any)
			if !ok {
				customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_MALFORMED",
					Message: "MCP server " + customscan.TruncateUTF8(name, 200) + " has a malformed configuration.",
				})
				continue
			}
			tr := "unknown"
			target := ""
			if u, ok := cfg["url"].(string); ok && u != "" {
				tr = "http"
				if t, ok := cfg["type"].(string); ok && strings.ToLower(t) == "sse" {
					tr = "sse"
				}
				target = proxysdk.RedactCustomizationTarget(u)
			} else if cmd, ok := cfg["command"].(string); ok && cmd != "" {
				tr = "stdio"
				target = filepath.Base(cmd)
			}
			id := proxysdk.StableCustomizationID(PluginID, "mcp", sk, path, name)
			s.remember(id, "mcp", path, name)
			scope := proxysdk.CustomizationScope{Level: level}
			if level == "workspace" && rootCWD != "" {
				scope.Root = rootCWD
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           id,
				Kind:         "mcp",
				Name:         customscan.TruncateUTF8(name, 256),
				NativeType:   "kimi.mcp",
				NativeStatus: "configured",
				Activation:   "unknown",
				Scope:        scope,
				Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: path},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "config_parse"},
				MCP: &proxysdk.MCPCustomization{
					Transport:     tr,
					TargetSummary: target,
				},
			})
		}
	}

	scanFile(filepath.Join(home, "mcp.json"), "user", "")
	if cwd != "" {
		scanFile(filepath.Join(cwd, ".kimi-code", "mcp.json"), "workspace", cwd)
	}

	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	completeness := "configured"
	if truncated || len(diags) > 0 {
		completeness = "partial"
	}
	return proxysdk.CustomizationListResult{
		Kind:         "mcp",
		Status:       "ok",
		Completeness: completeness,
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}
}

func (s *CustomizationScanner) listHooks(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	home := ResolveKimiCodeHome(s.getenv)

	scanTOML := func(path, level, rootCWD string) {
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
		parsed := customscan.ParseKimiConfigTOML(string(data))
		if parsed.Malformed {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_MALFORMED",
				Message: filepath.Base(path) + " contains malformed hook definitions.",
			})
		}
		originKind := "user_file"
		sk := "user"
		if level != "user" {
			originKind = "project_file"
			sk = "workspace:" + rootCWD
		}
		occurrenceByKey := make(map[string]int)
		for _, h := range parsed.Hooks {
			target := customscan.RedactShellCommandText(h.Command)
			identityKey := h.Event + "\x00" + h.Matcher + "\x00" + target
			occ := occurrenceByKey[identityKey]
			occurrenceByKey[identityKey] = occ + 1
			nativeID := identityKey
			if occ > 0 {
				nativeID = fmt.Sprintf("%s\x00#%d", identityKey, occ)
			}
			id := proxysdk.StableCustomizationID(PluginID, "hook", sk, path, nativeID)
			s.remember(id, "hook", path, nativeID)
			scope := proxysdk.CustomizationScope{Level: level}
			if level == "workspace" && rootCWD != "" {
				scope.Root = rootCWD
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           id,
				Kind:         "hook",
				Name:         customscan.TruncateUTF8(h.Event, 256),
				NativeType:   "kimi.hook.command",
				NativeStatus: "configured",
				Activation:   "unknown",
				Scope:        scope,
				Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: path},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "config_parse"},
				Hook: &proxysdk.HookCustomization{
					NativeEvent: h.Event,
					Matcher:     h.Matcher,
					Handler: proxysdk.HookHandler{
						NativeType:    "command",
						TargetSummary: customscan.TruncateUTF8(target, 4096),
					},
					TimeoutMS: h.Timeout,
				},
			})
		}
	}

	scanTOML(filepath.Join(home, "config.toml"), "user", "")
	if cwd != "" {
		scanTOML(filepath.Join(cwd, ".kimi-code", "config.toml"), "workspace", cwd)
	}

	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	completeness := "configured"
	if truncated || len(diags) > 0 {
		completeness = "partial"
	}
	return proxysdk.CustomizationListResult{
		Kind:         "hook",
		Status:       "ok",
		Completeness: completeness,
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}
}

func (s *CustomizationScanner) listRules(ctx context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	home := ResolveKimiCodeHome(s.getenv)
	uHome := userHomeDir(s.getenv)
	genericHome := filepath.Join(uHome, ".agents")

	addRule := func(path, status, level, rootCWD, nativeType, appliesTo string) {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return
		}
		absPath, _ := filepath.Abs(path)
		unreadable := !customscan.OpenReadable(absPath)
		truncated := info.Size() > int64(customscan.MaxDetailTextBytes)
		sk := "user"
		originKind := "user_file"
		if level == "directory" && appliesTo != "" {
			sk = "directory:" + appliesTo
			originKind = "project_file"
		} else if level != "user" {
			sk = "workspace:" + rootCWD
			originKind = "project_file"
		}
		id := proxysdk.StableCustomizationID(PluginID, "rule", sk, absPath, nativeType)
		s.remember(id, "rule", absPath, "")
		rStatus := status
		var warnings []proxysdk.CustomizationDiagnostic
		if unreadable {
			rStatus = "unreadable"
			warnings = []proxysdk.CustomizationDiagnostic{{Code: "SOURCE_UNREADABLE", Message: "Item source is not readable."}}
		}
		scope := proxysdk.CustomizationScope{Level: level}
		if level == "workspace" && rootCWD != "" {
			scope.Root = rootCWD
		}
		rule := &proxysdk.RuleCustomization{Status: rStatus, Truncated: truncated}
		if appliesTo != "" {
			rule.AppliesTo = appliesTo
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:         id,
			Kind:       "rule",
			Name:       filepath.Base(absPath),
			NativeType: nativeType,
			Activation: "enabled",
			Scope:      scope,
			Origin:     proxysdk.CustomizationOrigin{Kind: originKind, Path: absPath},
			Discovery:  proxysdk.CustomizationDiscovery{Method: "filesystem_scan"},
			Warnings:   warnings,
			Rule:       rule,
		})
	}

	addRule(filepath.Join(home, "AGENTS.md"), "effective", "user", "", "kimi.agents", "")
	addRule(filepath.Join(genericHome, "AGENTS.md"), "imported", "user", "", "agents.md", "")
	addRule(filepath.Join(uHome, ".kimi", "AGENTS.md"), "imported", "user", "", "kimi.agents.legacy", "")
	if cwd != "" {
		scanRoot := cwd
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
			scanRoot = resolved
		}
		addRule(filepath.Join(scanRoot, "AGENTS.md"), "effective", "workspace", scanRoot, "agents.md", "")
		addRule(filepath.Join(scanRoot, ".kimi-code", "AGENTS.md"), "imported", "workspace", scanRoot, "kimi.agents", "")
		addRule(filepath.Join(scanRoot, ".kimi", "AGENTS.md"), "imported", "workspace", scanRoot, "kimi.agents.legacy", "")
		capped, _ := customscan.WalkDirectories(ctx, scanRoot, s.limits.MaxScanEntries, func(name string) bool {
			return name == ".git" || name == "node_modules" || name == ".kimi-code" || name == ".kimi"
		}, func(full string, info os.FileInfo) error {
			if !info.IsDir() || full == scanRoot {
				return nil
			}
			rel, err := filepath.Rel(scanRoot, full)
			if err != nil || rel == "." {
				return nil
			}
			addRule(filepath.Join(full, "AGENTS.md"), "subtree", "directory", scanRoot, "kimi.agents", rel)
			return nil
		})
		if capped {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "Rule scan stopped at the directory bound; some subtree rules were not enumerated.",
			})
		}
	}

	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	completeness := "configured"
	if truncated || len(diags) > 0 {
		completeness = "partial"
	}
	return proxysdk.CustomizationListResult{
		Kind:         "rule",
		Status:       "ok",
		Completeness: completeness,
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}
}
