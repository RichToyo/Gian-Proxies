package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

var agentsImportRe = regexp.MustCompile(`(?m)^[ \t]*@AGENTS(?:\.md)?[ \t]*$`)

// DiscoveredSkill represents a Claude agent-skill or legacy command file on disk.
type DiscoveredSkill struct {
	Name            string
	Description     string
	EntryPath       string
	Format          string // "agent-skill" | "legacy-command"
	CustomizationID string
}

type detailLocator struct {
	kind     string
	path     string
	selector string
}

// CustomizationScanner implements gian.proxy/2.3 customization.list and detail
// for Claude Code across skill, mcp, hook, and rule kinds.
type CustomizationScanner struct {
	getenv func(string) string
	limits customscan.Limits

	mu     sync.Mutex
	memory map[string]detailLocator
}

// NewCustomizationScanner constructs a Claude customization disk scanner.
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

func (s *CustomizationScanner) userStateFilePath() string {
	if dir := strings.TrimSpace(s.getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(ConfigDir(s.getenv), ".claude.json")
	}
	return filepath.Join(userHomeDir(s.getenv), ".claude.json")
}

// List implements customization.list for Claude.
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

// Detail implements customization.detail for Claude.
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
		text, ok := s.sanitizedMCPDetail(loc)
		if !ok {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "Item source could not be read."), nil
		}
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       text,
			Truncated:  false,
		}, nil
	case "hook":
		text, ok := s.sanitizedHookDetail(loc)
		if !ok {
			return customscan.UnavailableDetail(params.Kind, params.ID, "SOURCE_UNREADABLE", "Item source could not be read."), nil
		}
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       text,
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

// SlashCommands discovers user and project skills and legacy commands for the catalog.
func (s *CustomizationScanner) SlashCommands(cwd string) []proxysdk.SlashCommand {
	userRoot := ConfigDir(s.getenv)
	var all []proxysdk.SlashCommand
	appendDiscovered := func(list []DiscoveredSkill, source string) {
		for _, d := range list {
			name := "/" + strings.TrimPrefix(d.Name, "/")
			desc := d.Description
			if desc == "" {
				desc = name
			}
			all = append(all, proxysdk.SlashCommand{
				Name:            name,
				Description:     desc,
				Source:          source,
				ArgHints:        []proxysdk.SlashArgHint{},
				CustomizationID: d.CustomizationID,
			})
		}
	}
	appendDiscovered(s.discoverAgentSkills(userRoot, "user", "", nil), "user")
	appendDiscovered(s.discoverLegacyCommands(userRoot, "user", "", nil), "user")
	if cwd != "" {
		projRoot := filepath.Join(cwd, ".claude")
		appendDiscovered(s.discoverAgentSkills(projRoot, "workspace", cwd, nil), "project")
		appendDiscovered(s.discoverLegacyCommands(projRoot, "workspace", cwd, nil), "project")
	}
	// Dedupe by name: last wins (project > user, legacy command > skill).
	byName := make(map[string]proxysdk.SlashCommand, len(all))
	var order []string
	for _, cmd := range all {
		if _, exists := byName[cmd.Name]; !exists {
			order = append(order, cmd.Name)
		}
		byName[cmd.Name] = cmd
	}
	res := make([]proxysdk.SlashCommand, 0, len(order))
	for _, name := range order {
		res = append(res, byName[name])
	}
	return res
}

func scopeKey(level, cwd string) string {
	if level == "user" {
		return "user"
	}
	return "workspace:" + cwd
}

func (s *CustomizationScanner) discoverAgentSkills(root, level, cwd string, diags *[]proxysdk.CustomizationDiagnostic) []DiscoveredSkill {
	skillsDir := filepath.Join(root, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil
	}
	if len(entries) > s.limits.MaxScanEntries {
		if diags != nil {
			customscan.AddDiagnostic(diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "Skill directory exceeded the entry bound; some skills were not enumerated.",
			})
		}
		entries = entries[:s.limits.MaxScanEntries]
	}
	var out []DiscoveredSkill
	for _, e := range entries {
		dirPath := filepath.Join(skillsDir, e.Name())
		info, err := os.Lstat(dirPath)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		entryPath := filepath.Join(dirPath, "SKILL.md")
		data, st := customscan.ReadBoundedNoSymlink(entryPath, customscan.MaxDetailTextBytes)
		if st == customscan.FileOversized || st == customscan.FileUnreadable {
			if diags != nil {
				customscan.AddDiagnostic(diags, proxysdk.CustomizationDiagnostic{
					Code:    "SOURCE_UNREADABLE",
					Message: "Skill " + customscan.TruncateUTF8(e.Name(), 200) + " entry could not be read within bounds.",
				})
			}
			continue
		}
		if st != customscan.FileOK {
			continue
		}
		fmName, fmDesc := customscan.ParseSkillFrontmatter(string(data))
		name := fmName
		if name == "" {
			name = e.Name()
		}
		name = customscan.TruncateUTF8(name, 256)
		absEntry, _ := filepath.Abs(entryPath)
		id := proxysdk.StableCustomizationID(PluginID, "skill", scopeKey(level, cwd), absEntry, name)
		out = append(out, DiscoveredSkill{
			Name:            name,
			Description:     customscan.TruncateUTF8(fmDesc, 4096),
			EntryPath:       absEntry,
			Format:          "agent-skill",
			CustomizationID: id,
		})
	}
	return out
}

func (s *CustomizationScanner) discoverLegacyCommands(root, level, cwd string, diags *[]proxysdk.CustomizationDiagnostic) []DiscoveredSkill {
	cmdDir := filepath.Join(root, "commands")
	entries, err := os.ReadDir(cmdDir)
	if err != nil {
		return nil
	}
	if len(entries) > s.limits.MaxScanEntries {
		if diags != nil {
			customscan.AddDiagnostic(diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "Command directory exceeded the entry bound; some commands were not enumerated.",
			})
		}
		entries = entries[:s.limits.MaxScanEntries]
	}
	var out []DiscoveredSkill
	for _, e := range entries {
		fname := e.Name()
		if !strings.HasSuffix(fname, ".md") || strings.HasPrefix(fname, "_") {
			continue
		}
		entryPath := filepath.Join(cmdDir, fname)
		data, st := customscan.ReadBoundedNoSymlink(entryPath, customscan.MaxDetailTextBytes)
		if st != customscan.FileOK {
			continue
		}
		stem := customscan.TruncateUTF8(strings.TrimSuffix(fname, ".md"), 256)
		_, fmDesc := customscan.ParseSkillFrontmatter(string(data))
		desc := fmDesc
		if desc == "" {
			desc = customscan.FallbackDescription(string(data))
		}
		absEntry, _ := filepath.Abs(entryPath)
		id := proxysdk.StableCustomizationID(PluginID, "skill", scopeKey(level, cwd), absEntry, stem)
		out = append(out, DiscoveredSkill{
			Name:            stem,
			Description:     customscan.TruncateUTF8(desc, 4096),
			EntryPath:       absEntry,
			Format:          "legacy-command",
			CustomizationID: id,
		})
	}
	return out
}

func (s *CustomizationScanner) listSkills(_ context.Context, cwd string) proxysdk.CustomizationListResult {
	var items []proxysdk.CustomizationItem
	diags := []proxysdk.CustomizationDiagnostic{}
	userRoot := ConfigDir(s.getenv)

	addSkills := func(discovered []DiscoveredSkill, level, rootCWD string) {
		originKind := "user_file"
		if level != "user" {
			originKind = "project_file"
		}
		for _, d := range discovered {
			s.remember(d.CustomizationID, "skill", d.EntryPath, "")
			nativeType := "claude.agent-skill"
			invocation := ""
			if d.Format == "legacy-command" {
				nativeType = "claude.legacy-command"
				invocation = "/" + d.Name
			}
			scope := proxysdk.CustomizationScope{Level: level}
			if level == "workspace" && rootCWD != "" {
				scope.Root = rootCWD
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           d.CustomizationID,
				Kind:         "skill",
				Name:         d.Name,
				Description:  d.Description,
				NativeType:   nativeType,
				NativeStatus: "configured",
				Activation:   "unknown",
				Scope:        scope,
				Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: d.EntryPath},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "filesystem_scan"},
				Skill: &proxysdk.SkillCustomization{
					Format:         d.Format,
					EntryPath:      d.EntryPath,
					Invocation:     invocation,
					UserInvocable:  proxysdk.BoolPtr(true),
					ModelInvocable: proxysdk.BoolPtr(false),
				},
			})
		}
	}

	addSkills(s.discoverAgentSkills(userRoot, "user", "", &diags), "user", "")
	addSkills(s.discoverLegacyCommands(userRoot, "user", "", &diags), "user", "")
	if cwd != "" {
		projRoot := filepath.Join(cwd, ".claude")
		addSkills(s.discoverAgentSkills(projRoot, "workspace", cwd, &diags), "workspace", cwd)
		addSkills(s.discoverLegacyCommands(projRoot, "workspace", cwd, &diags), "workspace", cwd)
	}
	if dirNonEmpty(filepath.Join(userRoot, "plugins")) || (cwd != "" && dirNonEmpty(filepath.Join(cwd, ".claude", "plugins"))) {
		customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
			Code:    "SOURCE_NOT_ENUMERABLE",
			Message: "Plugin-provided skills are not enumerated by this Proxy version.",
		})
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
		if level != "user" {
			originKind = "project_file"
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
			transport := "unknown"
			if t, ok := cfg["type"].(string); ok {
				switch strings.ToLower(t) {
				case "http", "sse":
					transport = strings.ToLower(t)
				}
			}
			if transport == "unknown" {
				if _, ok := cfg["command"].(string); ok {
					transport = "stdio"
				}
			}
			target := ""
			if u, ok := cfg["url"].(string); ok && u != "" {
				target = proxysdk.RedactCustomizationTarget(u)
			} else if cmd, ok := cfg["command"].(string); ok && cmd != "" {
				target = filepath.Base(cmd)
			}
			id := proxysdk.StableCustomizationID(PluginID, "mcp", scopeKey(level, rootCWD), path, name)
			s.remember(id, "mcp", path, name)
			scope := proxysdk.CustomizationScope{Level: level}
			if level == "workspace" && rootCWD != "" {
				scope.Root = rootCWD
			}
			items = append(items, proxysdk.CustomizationItem{
				ID:           id,
				Kind:         "mcp",
				Name:         customscan.TruncateUTF8(name, 256),
				NativeType:   "claude.mcp",
				NativeStatus: "configured",
				Activation:   "unknown",
				Scope:        scope,
				Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: path},
				Discovery:    proxysdk.CustomizationDiscovery{Method: "config_parse"},
				MCP: &proxysdk.MCPCustomization{
					Transport:     transport,
					TargetSummary: target,
				},
			})
		}
	}

	scanFile(s.userStateFilePath(), "user", "")
	if cwd != "" {
		for _, layer := range []string{".mcp.json", filepath.Join(".claude", "settings.json"), filepath.Join(".claude", "settings.local.json")} {
			scanFile(filepath.Join(cwd, layer), "workspace", cwd)
		}
	}

	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	if truncated {
		customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
			Code:    "INVENTORY_TRUNCATED",
			Message: "MCP inventory exceeded the item limit and was truncated.",
		})
	}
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
	userRoot := ConfigDir(s.getenv)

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
		hooksMap, ok := parsed["hooks"].(map[string]any)
		if !ok {
			return
		}
		originKind := "user_file"
		if level != "user" {
			originKind = "project_file"
		}
		events := make([]string, 0, len(hooksMap))
		for ev := range hooksMap {
			events = append(events, ev)
		}
		sort.Strings(events)

		ordinals := make(map[string]int)
		for _, event := range events {
			rawMatchers, ok := hooksMap[event].([]any)
			if !ok {
				continue
			}
			for _, rm := range rawMatchers {
				matcherObj, ok := rm.(map[string]any)
				if !ok {
					continue
				}
				matcher, _ := matcherObj["matcher"].(string)
				rawHooks, _ := matcherObj["hooks"].([]any)
				for _, rh := range rawHooks {
					entry, ok := rh.(map[string]any)
					if !ok {
						continue
					}
					htype := "prompt"
					if t, ok := entry["type"].(string); ok {
						switch t {
						case "command", "http":
							htype = t
						}
					}
					cmdText, _ := entry["command"].(string)
					urlText, _ := entry["url"].(string)
					target := "prompt handler"
					switch {
					case htype == "command" && cmdText != "":
						target = customscan.RedactShellCommandText(cmdText)
					case htype == "http" && urlText != "":
						target = proxysdk.RedactCustomizationTarget(urlText) + " (http)"
					case htype == "http":
						target = "http handler"
					case htype == "command":
						target = "command handler"
					}
					identityBase := event + "\x00" + matcher + "\x00" + htype + "\x00" + target
					ord := ordinals[identityBase]
					ordinals[identityBase] = ord + 1
					nativeID := identityBase
					if ord > 0 {
						nativeID = identityBase + "\x00" + string(rune('0'+ord))
					}
					id := proxysdk.StableCustomizationID(PluginID, "hook", scopeKey(level, rootCWD), path, nativeID)
					s.remember(id, "hook", path, nativeID)

					var timeoutMS *int
					if to, ok := entry["timeout"].(float64); ok && to > 0 {
						ms := int(to * 1000)
						timeoutMS = &ms
					}
					scope := proxysdk.CustomizationScope{Level: level}
					if level == "workspace" && rootCWD != "" {
						scope.Root = rootCWD
					}
					name := event
					if matcher != "" {
						name = event + " (" + matcher + ")"
					}
					items = append(items, proxysdk.CustomizationItem{
						ID:           id,
						Kind:         "hook",
						Name:         customscan.TruncateUTF8(name, 256),
						NativeType:   "claude.hook." + htype,
						NativeStatus: "configured",
						Activation:   "unknown",
						Scope:        scope,
						Origin:       proxysdk.CustomizationOrigin{Kind: originKind, Path: path},
						Discovery:    proxysdk.CustomizationDiscovery{Method: "config_parse"},
						Hook: &proxysdk.HookCustomization{
							NativeEvent: event,
							Matcher:     matcher,
							Handler: proxysdk.HookHandler{
								NativeType:    htype,
								TargetSummary: customscan.TruncateUTF8(target, 4096),
							},
							TimeoutMS: timeoutMS,
						},
					})
				}
			}
		}
	}

	scanFile(filepath.Join(userRoot, "settings.json"), "user", "")
	scanFile(filepath.Join(userRoot, "settings.local.json"), "user", "")
	if cwd != "" {
		scanFile(filepath.Join(cwd, ".claude", "settings.json"), "workspace", cwd)
		scanFile(filepath.Join(cwd, ".claude", "settings.local.json"), "workspace", cwd)
	}

	customscan.SortItems(items)
	kept, truncated := customscan.CapItems(items)
	if truncated {
		customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
			Code:    "INVENTORY_TRUNCATED",
			Message: "Hook inventory exceeded the item limit and was truncated.",
		})
	}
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
	userRoot := ConfigDir(s.getenv)

	addRuleFile := func(path, status, level, rootCWD, appliesTo string) {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return
		}
		truncated := info.Size() > int64(customscan.MaxDetailTextBytes)
		unreadable := !customscan.OpenReadable(path)
		lower := strings.ToLower(filepath.Base(path))
		nativeType := "claude.rules"
		if lower == "claude.md" {
			nativeType = "claude.md"
		} else if lower == "agents.md" {
			nativeType = "agents.md"
		}
		sk := "user"
		if level == "directory" && appliesTo != "" {
			sk = "directory:" + appliesTo
		} else if level != "user" {
			sk = "workspace:" + rootCWD
		}
		absPath, _ := filepath.Abs(path)
		id := proxysdk.StableCustomizationID(PluginID, "rule", sk, absPath, nativeType)
		s.remember(id, "rule", absPath, "")

		act := "enabled"
		if status == "inactive" {
			act = "disabled"
		}
		ruleStatus := status
		var warnings []proxysdk.CustomizationDiagnostic
		if unreadable {
			ruleStatus = "unreadable"
			warnings = []proxysdk.CustomizationDiagnostic{{Code: "SOURCE_UNREADABLE", Message: "Item source is not readable."}}
		}
		originKind := "user_file"
		if level != "user" {
			originKind = "project_file"
		}
		scope := proxysdk.CustomizationScope{Level: level}
		if level == "workspace" && rootCWD != "" {
			scope.Root = rootCWD
		}
		rule := &proxysdk.RuleCustomization{
			Truncated: truncated,
			Status:    ruleStatus,
		}
		if appliesTo != "" && status == "subtree" {
			rule.AppliesTo = appliesTo
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:         id,
			Kind:       "rule",
			Name:       filepath.Base(absPath),
			NativeType: nativeType,
			Activation: act,
			Scope:      scope,
			Origin:     proxysdk.CustomizationOrigin{Kind: originKind, Path: absPath},
			Discovery:  proxysdk.CustomizationDiscovery{Method: "filesystem_scan"},
			Warnings:   warnings,
			Rule:       rule,
		})
	}

	addRuleDir := func(dir, level, rootCWD string) {
		capped, _ := customscan.WalkDirectories(ctx, dir, s.limits.MaxScanEntries, func(name string) bool {
			return strings.HasPrefix(name, ".")
		}, func(full string, info os.FileInfo) error {
			if !info.Mode().IsRegular() || !strings.HasSuffix(strings.ToLower(full), ".md") {
				return nil
			}
			data, st := customscan.ReadBoundedNoSymlink(full, customscan.MaxConfigFileBytes)
			var paths []string
			if st == customscan.FileOK {
				paths = customscan.ParseRulePaths(string(data))
			}
			if len(paths) > 0 {
				addRuleFile(full, "subtree", level, rootCWD, paths[0])
			} else {
				addRuleFile(full, "effective", level, rootCWD, "")
			}
			return nil
		})
		if capped {
			customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
				Code:    "SOURCE_NOT_ENUMERABLE",
				Message: "Rules scan stopped at the entry bound; some rules were not enumerated.",
			})
		}
	}

	// User rules
	userImported := false
	for _, doc := range []string{"CLAUDE.md", "CLAUDE.local.md"} {
		p := filepath.Join(userRoot, doc)
		if data, st := customscan.ReadBoundedNoSymlink(p, customscan.MaxConfigFileBytes); st == customscan.FileOK {
			if agentsImportRe.Match(data) {
				userImported = true
			}
		}
		addRuleFile(p, "effective", "user", "", "")
	}
	userAgentsStatus := "inactive"
	if userImported {
		userAgentsStatus = "imported"
	}
	addRuleFile(filepath.Join(userRoot, "AGENTS.md"), userAgentsStatus, "user", "", "")
	addRuleDir(filepath.Join(userRoot, "rules"), "user", "")

	// Workspace rules
	if cwd != "" {
		scanRoot := cwd
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
			scanRoot = resolved
		}
		wsImported := false
		topDocs := []string{
			filepath.Join(scanRoot, "CLAUDE.md"),
			filepath.Join(scanRoot, "CLAUDE.local.md"),
			filepath.Join(scanRoot, ".claude", "CLAUDE.md"),
			filepath.Join(scanRoot, ".claude", "CLAUDE.local.md"),
		}
		for _, p := range topDocs {
			if data, st := customscan.ReadBoundedNoSymlink(p, customscan.MaxConfigFileBytes); st == customscan.FileOK {
				if agentsImportRe.Match(data) {
					wsImported = true
				}
			}
			addRuleFile(p, "effective", "workspace", scanRoot, "")
		}
		wsAgentsStatus := "inactive"
		if wsImported {
			wsAgentsStatus = "imported"
		}
		addRuleFile(filepath.Join(scanRoot, "AGENTS.md"), wsAgentsStatus, "workspace", scanRoot, "")
		addRuleDir(filepath.Join(scanRoot, ".claude", "rules"), "workspace", scanRoot)

		capped, _ := customscan.WalkDirectories(ctx, scanRoot, s.limits.MaxScanEntries, func(name string) bool {
			return name == ".git" || name == "node_modules" || name == ".claude"
		}, func(full string, info os.FileInfo) error {
			if !info.Mode().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(scanRoot, full)
			if err != nil || rel == "CLAUDE.md" || rel == "CLAUDE.local.md" {
				return nil
			}
			lower := strings.ToLower(filepath.Base(full))
			if lower != "claude.md" && lower != "claude.local.md" {
				return nil
			}
			addRuleFile(full, "subtree", "directory", scanRoot, rel)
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
	if truncated {
		customscan.AddDiagnostic(&diags, proxysdk.CustomizationDiagnostic{
			Code:    "INVENTORY_TRUNCATED",
			Message: "Rule inventory exceeded the item limit and was truncated.",
		})
	}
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

func (s *CustomizationScanner) sanitizedMCPDetail(loc detailLocator) (string, bool) {
	data, st := customscan.ReadBoundedNoSymlink(loc.path, customscan.MaxConfigFileBytes)
	if st != customscan.FileOK {
		return "", false
	}
	var parsed map[string]any
	if json.Unmarshal(data, &parsed) != nil {
		return "", false
	}
	servers, ok := parsed["mcpServers"].(map[string]any)
	if !ok {
		return "", false
	}
	raw, ok := servers[loc.selector]
	if !ok {
		return "", false
	}
	redacted := proxysdk.RedactSensitiveValue(raw)
	b, err := json.MarshalIndent(map[string]any{loc.selector: redacted}, "", "  ")
	if err != nil {
		return "", false
	}
	return proxysdk.RedactCustomizationText(string(b)), true
}

func (s *CustomizationScanner) sanitizedHookDetail(loc detailLocator) (string, bool) {
	data, st := customscan.ReadBoundedNoSymlink(loc.path, customscan.MaxConfigFileBytes)
	if st != customscan.FileOK {
		return "", false
	}
	parts := strings.Split(loc.selector, "\x00")
	event := ""
	matcher := ""
	htype := ""
	target := ""
	if len(parts) > 0 {
		event = parts[0]
	}
	if len(parts) > 1 {
		matcher = parts[1]
	}
	if len(parts) > 2 {
		htype = parts[2]
	}
	if len(parts) > 3 {
		target = parts[3]
	}
	_ = data
	b, err := json.MarshalIndent(map[string]any{
		"event":   event,
		"matcher": matcher,
		"type":    htype,
		"target":  target,
	}, "", "  ")
	if err != nil {
		return "", false
	}
	return string(b), true
}

func dirNonEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}
