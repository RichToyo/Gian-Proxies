package codex

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// ListCustomization implements gian.proxy/2.3 customization.list for codex-proxy.
func ListCustomization(
	ctx context.Context,
	client *AppServerClient,
	codexBin string,
	getenv func(string) string,
	params proxysdk.CustomizationListParams,
) (proxysdk.CustomizationListResult, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	switch params.Kind {
	case "skill":
		return listCodexSkills(listCtx, client, params.CWD, now)
	case "hook":
		return listCodexHooks(listCtx, client, params.CWD, now)
	case "mcp":
		return listCodexMCP(listCtx, codexBin, params.CWD, now)
	case "rule":
		return listCodexRules(ResolveCodexHome(getenv), params.CWD, now)
	default:
		return proxysdk.CustomizationListResult{
			Kind:         params.Kind,
			Status:       "proxy_unsupported",
			Completeness: "none",
			ObservedAt:   now,
			Items:        []proxysdk.CustomizationItem{},
			Diagnostics:  []proxysdk.CustomizationDiagnostic{},
		}, nil
	}
}

// DetailCustomization implements gian.proxy/2.3 customization.detail for codex-proxy.
func DetailCustomization(
	ctx context.Context,
	client *AppServerClient,
	codexBin string,
	getenv func(string) string,
	params proxysdk.CustomizationDetailParams,
) (proxysdk.CustomizationDetailResult, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if !proxysdk.IsCustomizationStableID(params.ID) {
		return proxysdk.CustomizationDetailResult{}, proxysdk.ErrConfigValueInvalid("Invalid customization id.")
	}
	listed, err := ListCustomization(ctx, client, codexBin, getenv, proxysdk.CustomizationListParams{
		Kind: params.Kind,
		CWD:  params.CWD,
	})
	if err != nil {
		return proxysdk.CustomizationDetailResult{}, err
	}
	for _, item := range listed.Items {
		if item.ID != params.ID {
			continue
		}
		if item.Origin.Path != "" && (params.Kind == "skill" || params.Kind == "rule") {
			text, truncated, ok := readBoundedNoSymlink(item.Origin.Path, proxysdk.MaxCustomizationDetailBytes)
			if !ok {
				break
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
		sanitized, _ := proxysdk.MarshalCompactJSON(item)
		return proxysdk.CustomizationDetailResult{
			Kind:       params.Kind,
			ID:         params.ID,
			Status:     "ok",
			ObservedAt: now,
			Text:       proxysdk.RedactCustomizationText(string(sanitized)),
			Truncated:  false,
		}, nil
	}
	return proxysdk.CustomizationDetailResult{
		Kind:       params.Kind,
		ID:         params.ID,
		Status:     "unavailable",
		ObservedAt: now,
		Text:       "",
		Truncated:  false,
	}, nil
}

func capCustomizationItems(items []proxysdk.CustomizationItem) ([]proxysdk.CustomizationItem, bool) {
	sortCustomizationItems(items)
	if len(items) > proxysdk.MaxCustomizationItems {
		return items[:proxysdk.MaxCustomizationItems], true
	}
	return items, false
}

func addDiagnostic(diags *[]proxysdk.CustomizationDiagnostic, code, msg string) {
	if len(*diags) < proxysdk.MaxCustomizationDiagnostics {
		*diags = append(*diags, proxysdk.CustomizationDiagnostic{Code: code, Message: msg})
	}
}

func listCodexSkills(ctx context.Context, client *AppServerClient, cwd, now string) (proxysdk.CustomizationListResult, error) {
	reqParams := map[string]any{}
	if cwd != "" {
		reqParams["cwds"] = []string{cwd}
	}
	raw, err := client.Call(ctx, "skills/list", reqParams, 15*time.Second)
	if err != nil {
		return proxysdk.CustomizationListResult{
			Kind:         "skill",
			Status:       "unavailable",
			Completeness: "none",
			ObservedAt:   now,
			Items:        []proxysdk.CustomizationItem{},
			Diagnostics:  []proxysdk.CustomizationDiagnostic{{Code: "PROVIDER_INSPECTION_FAILED", Message: "Codex skills/list failed."}},
		}, nil
	}
	var resp struct {
		Data []struct {
			CWD    string       `json:"cwd"`
			Skills []codexSkill `json:"skills"`
			Errors []any        `json:"errors"`
		} `json:"data"`
		Skills []codexSkill `json:"skills"`
	}
	_ = json.Unmarshal(raw, &resp)

	var diags []proxysdk.CustomizationDiagnostic
	var skills []codexSkill
	skills = append(skills, resp.Skills...)
	for _, entry := range resp.Data {
		for range entry.Errors {
			addDiagnostic(&diags, "SOURCE_UNREADABLE", "The Provider reported an unreadable skill entry.")
		}
		skills = append(skills, entry.Skills...)
	}

	items := make([]proxysdk.CustomizationItem, 0, len(skills))
	for _, sk := range skills {
		if sk.Name == "" {
			continue
		}
		level := "user"
		originKind := "user_file"
		scopeKey := "user"
		switch sk.Scope {
		case "repo", "project":
			level = "workspace"
			originKind = "project_file"
			scopeKey = "workspace:" + cwd
		case "system", "admin":
			level = "system"
			originKind = "builtin"
			scopeKey = "system"
		}
		act := "enabled"
		if sk.Enabled != nil && !*sk.Enabled {
			act = "disabled"
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:          proxysdk.StableCustomizationID(PluginID, "skill", scopeKey, sk.Path, sk.Name),
			Kind:        "skill",
			Name:        sk.Name,
			Description: sk.Description,
			NativeType:  "codex.skill." + sk.Scope,
			Activation:  act,
			Scope:       proxysdk.CustomizationScope{Level: level, Native: sk.Scope},
			Origin:      proxysdk.CustomizationOrigin{Kind: originKind, Path: sk.Path},
			Discovery:   proxysdk.CustomizationDiscovery{Method: "provider_api"},
			Skill: &proxysdk.SkillCustomization{
				Format:         "agent-skill",
				EntryPath:      sk.Path,
				Invocation:     "/" + strings.TrimPrefix(sk.Name, "/"),
				UserInvocable:  proxysdk.BoolPtr(act == "enabled"),
				ModelInvocable: proxysdk.BoolPtr(act == "enabled"),
			},
		})
	}
	kept, truncated := capCustomizationItems(items)
	if truncated {
		addDiagnostic(&diags, "INVENTORY_TRUNCATED", "Skill inventory exceeded the item limit and was truncated.")
	}
	comp := "effective"
	if truncated || len(diags) > 0 {
		comp = "partial"
	}
	if diags == nil {
		diags = []proxysdk.CustomizationDiagnostic{}
	}
	return proxysdk.CustomizationListResult{
		Kind:         "skill",
		Status:       "ok",
		Completeness: comp,
		ObservedAt:   now,
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}, nil
}

type codexHookMeta struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	EventName   string `json:"eventName"`
	Event       string `json:"event"`
	Matcher     string `json:"matcher"`
	HandlerType string `json:"handlerType"`
	Command     string `json:"command"`
	Source      string `json:"source"`
	SourcePath  string `json:"sourcePath"`
	PluginID    string `json:"pluginId"`
	Enabled     *bool  `json:"enabled"`
	TrustStatus string `json:"trustStatus"`
	TimeoutMS   *int   `json:"timeoutMs"`
}

func listCodexHooks(ctx context.Context, client *AppServerClient, cwd, now string) (proxysdk.CustomizationListResult, error) {
	reqParams := map[string]any{}
	if cwd != "" {
		reqParams["cwds"] = []string{cwd}
	}
	raw, err := client.Call(ctx, "hooks/list", reqParams, 15*time.Second)
	if err != nil {
		return proxysdk.CustomizationListResult{
			Kind:         "hook",
			Status:       "unavailable",
			Completeness: "none",
			ObservedAt:   now,
			Items:        []proxysdk.CustomizationItem{},
			Diagnostics:  []proxysdk.CustomizationDiagnostic{{Code: "PROVIDER_INSPECTION_FAILED", Message: "Codex hooks/list failed."}},
		}, nil
	}

	// Support real Codex `data[].hooks[]` shape (plus top-level `hooks` fallback).
	var resp struct {
		Data []struct {
			CWD      string          `json:"cwd"`
			Hooks    []codexHookMeta `json:"hooks"`
			Errors   []any           `json:"errors"`
			Warnings []any           `json:"warnings"`
		} `json:"data"`
		Hooks []codexHookMeta `json:"hooks"`
	}
	_ = json.Unmarshal(raw, &resp)

	var diags []proxysdk.CustomizationDiagnostic
	type hookEntry struct {
		hook codexHookMeta
		cwd  string
	}
	var all []hookEntry
	for _, entry := range resp.Data {
		for range entry.Errors {
			addDiagnostic(&diags, "SOURCE_UNREADABLE", "The Provider reported an unreadable hook entry.")
		}
		for range entry.Warnings {
			addDiagnostic(&diags, "SOURCE_MALFORMED", "The Provider reported a malformed hook entry.")
		}
		effCWD := cwd
		if effCWD == "" {
			effCWD = entry.CWD
		}
		for _, h := range entry.Hooks {
			all = append(all, hookEntry{hook: h, cwd: effCWD})
		}
	}
	for _, h := range resp.Hooks {
		all = append(all, hookEntry{hook: h, cwd: cwd})
	}

	items := make([]proxysdk.CustomizationItem, 0, len(all))
	for _, entry := range all {
		h := entry.hook
		src := h.Source
		if src == "" {
			src = "unknown"
		}
		eventName := h.EventName
		if eventName == "" {
			eventName = h.Event
		}
		handlerType := h.HandlerType
		if handlerType == "" {
			handlerType = "command"
		}
		scopeLevel := "unknown"
		scopeKey := "unknown"
		originKind := "unknown"
		switch src {
		case "user":
			scopeLevel = "user"
			scopeKey = "user"
			originKind = "user_file"
		case "project":
			scopeLevel = "workspace"
			scopeKey = "workspace:" + entry.cwd
			originKind = "project_file"
		case "plugin":
			scopeLevel = "workspace"
			scopeKey = "workspace:" + entry.cwd
			originKind = "plugin"
		case "system", "mdm", "cloudRequirements", "cloudManagedConfig":
			scopeLevel = "system"
			scopeKey = "system"
			originKind = "builtin"
		case "managed", "sessionFlags":
			originKind = "managed"
		}

		act := "unknown"
		if h.Enabled != nil && !*h.Enabled {
			act = "disabled"
		} else if h.TrustStatus == "untrusted" || h.TrustStatus == "modified" {
			act = "pending_trust"
		} else if h.TrustStatus == "trusted" || h.TrustStatus == "managed" || h.TrustStatus == "" {
			act = "enabled"
		}

		cmdRedacted := ""
		if handlerType == "command" && h.Command != "" {
			cmdRedacted = proxysdk.RedactShellCommandText(h.Command)
		}
		locator := h.SourcePath
		if locator == "" && h.PluginID != "" {
			locator = "plugin:" + h.PluginID
		}
		nativeIdentity := strings.Join([]string{h.Key, eventName, h.Matcher, handlerType, cmdRedacted}, "\x00")
		target := cmdRedacted
		if target == "" {
			switch handlerType {
			case "prompt":
				target = "prompt handler"
			case "agent":
				target = "agent handler"
				if h.PluginID != "" {
					target += " (" + h.PluginID + ")"
				}
			default:
				target = "handler"
			}
		}
		name := h.Name
		if name == "" {
			name = eventName
		}

		items = append(items, proxysdk.CustomizationItem{
			ID:         proxysdk.StableCustomizationID(PluginID, "hook", scopeKey, locator, nativeIdentity),
			Kind:       "hook",
			Name:       name,
			Activation: act,
			Scope:      proxysdk.CustomizationScope{Level: scopeLevel},
			Origin:     proxysdk.CustomizationOrigin{Kind: originKind, Path: h.SourcePath},
			Discovery:  proxysdk.CustomizationDiscovery{Method: "provider_api"},
			Hook: &proxysdk.HookCustomization{
				NativeEvent: eventName,
				Matcher:     h.Matcher,
				Handler: proxysdk.HookHandler{
					NativeType:    handlerType,
					TargetSummary: target,
				},
				TimeoutMS: h.TimeoutMS,
			},
		})
	}

	kept, truncated := capCustomizationItems(items)
	if truncated {
		addDiagnostic(&diags, "INVENTORY_TRUNCATED", "Hook inventory exceeded the item limit and was truncated.")
	}
	comp := "effective"
	if truncated || len(diags) > 0 {
		comp = "partial"
	}
	if diags == nil {
		diags = []proxysdk.CustomizationDiagnostic{}
	}
	return proxysdk.CustomizationListResult{
		Kind:         "hook",
		Status:       "ok",
		Completeness: comp,
		ObservedAt:   now,
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}, nil
}

func listCodexMCP(ctx context.Context, codexBin, cwd, now string) (proxysdk.CustomizationListResult, error) {
	if codexBin == "" {
		codexBin = "codex"
	}
	res, err := proxysdk.RunBoundedCommand(ctx, codexBin, []string{"mcp", "list", "--json"}, cwd, nil, 15*time.Second, proxysdk.MaxNDJSONLineBytes)
	if err != nil {
		return proxysdk.CustomizationListResult{
			Kind:         "mcp",
			Status:       "unavailable",
			Completeness: "none",
			ObservedAt:   now,
			Items:        []proxysdk.CustomizationItem{},
			Diagnostics:  []proxysdk.CustomizationDiagnostic{{Code: "PROVIDER_INSPECTION_FAILED", Message: "codex mcp list failed."}},
		}, nil
	}
	var entries []struct {
		Name      string `json:"name"`
		Enabled   *bool  `json:"enabled"`
		Transport struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			URL     string `json:"url"`
		} `json:"transport"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &entries); err != nil {
		return proxysdk.CustomizationListResult{
			Kind:         "mcp",
			Status:       "unavailable",
			Completeness: "none",
			ObservedAt:   now,
			Items:        []proxysdk.CustomizationItem{},
			Diagnostics:  []proxysdk.CustomizationDiagnostic{{Code: "SOURCE_MALFORMED", Message: "Invalid codex mcp list JSON output."}},
		}, nil
	}
	var diags []proxysdk.CustomizationDiagnostic
	items := make([]proxysdk.CustomizationItem, 0, len(entries))
	for _, e := range entries {
		if e.Name == "" {
			continue
		}
		tr := "unknown"
		target := ""
		switch e.Transport.Type {
		case "stdio":
			tr = "stdio"
			target = filepath.Base(e.Transport.Command)
		case "streamable_http", "http":
			tr = "http"
			target = proxysdk.RedactCustomizationTarget(e.Transport.URL)
		case "sse":
			tr = "sse"
			target = proxysdk.RedactCustomizationTarget(e.Transport.URL)
		}
		act := "enabled"
		if e.Enabled != nil && !*e.Enabled {
			act = "disabled"
		}
		// R2-P2-3: Match TS canonical MCP provenance: locator="mcp:<name>", origin.kind="unknown" (no label).
		items = append(items, proxysdk.CustomizationItem{
			ID:         proxysdk.StableCustomizationID(PluginID, "mcp", "unknown", "mcp:"+e.Name, e.Name),
			Kind:       "mcp",
			Name:       e.Name,
			NativeType: "codex.mcp",
			Activation: act,
			Scope:      proxysdk.CustomizationScope{Level: "unknown"},
			Origin:     proxysdk.CustomizationOrigin{Kind: "unknown"},
			Discovery:  proxysdk.CustomizationDiscovery{Method: "provider_cli"},
			MCP: &proxysdk.MCPCustomization{
				Transport:     tr,
				TargetSummary: target,
			},
		})
	}
	kept, truncated := capCustomizationItems(items)
	if truncated {
		addDiagnostic(&diags, "INVENTORY_TRUNCATED", "MCP inventory exceeded the item limit and was truncated.")
	}
	comp := "configured"
	if truncated {
		comp = "partial"
	}
	if diags == nil {
		diags = []proxysdk.CustomizationDiagnostic{}
	}
	return proxysdk.CustomizationListResult{
		Kind:         "mcp",
		Status:       "ok",
		Completeness: comp,
		ObservedAt:   now,
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}, nil
}

func isPlainConfigFilename(v string) bool {
	if v == "" || v == "." || v == ".." {
		return false
	}
	return !strings.ContainsAny(v, `/\`) && !filepath.IsAbs(v)
}

type fallbackConfigState int

const (
	fallbackStateUnset fallbackConfigState = iota
	fallbackStateDeclaredEmpty
	fallbackStateUnreadable
	fallbackStateDeclared
)

type fallbackRuleSelection struct {
	state    fallbackConfigState
	usable   []string
	rejected int
}

const maxCodexConfigFileBytes = 64 * 1024

func ruleNativeType(fname string) string {
	switch strings.ToLower(fname) {
	case "agents.override.md":
		return "agents.override.md"
	case "agents.md":
		return "agents.md"
	case "claude.md":
		return "claude.md"
	default:
		return "other-discovered"
	}
}

// loadFallbackRuleSelection distinguishes unset, declared-empty, unreadable,
// and declared fallback lists without silently defaulting empty or unreadable
// config.toml to effective CLAUDE.md (R2-P2-3).
func loadFallbackRuleSelection(codexHome string, diags *[]proxysdk.CustomizationDiagnostic) fallbackRuleSelection {
	if codexHome == "" {
		return fallbackRuleSelection{state: fallbackStateUnset, usable: []string{"CLAUDE.md"}}
	}
	cfgPath := filepath.Join(codexHome, "config.toml")
	info, err := os.Lstat(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fallbackRuleSelection{state: fallbackStateUnset, usable: []string{"CLAUDE.md"}}
		}
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "Codex config.toml could not be read; fallback instruction file selection is unresolved.")
		return fallbackRuleSelection{state: fallbackStateUnreadable}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fallbackRuleSelection{state: fallbackStateUnset, usable: []string{"CLAUDE.md"}}
	}
	if info.Size() > maxCodexConfigFileBytes {
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "Codex config.toml exceeds maximum readable size; fallback instruction file selection is unresolved.")
		return fallbackRuleSelection{state: fallbackStateUnreadable}
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "Codex config.toml could not be read; fallback instruction file selection is unresolved.")
		return fallbackRuleSelection{state: fallbackStateUnreadable}
	}
	// R4-P2-5, R5-P2-2, R6-P2-2, R7-P1-5, R7-P2-1, R8-P2-1, R9-P2-1, R9-P2-2:
	// Parse and validate the ENTIRE config.toml document with a strict recursive-descent
	// TOML 1.0 parser backed by a collision-free segment-keyed trie.
	doc, ok := parseTOMLDocument(string(raw))
	if !ok {
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "Codex config.toml contains invalid TOML syntax; fallback instruction file selection is unresolved.")
		return fallbackRuleSelection{state: fallbackStateUnreadable}
	}
	node, exists := doc.children["project_doc_fallback_filenames"]
	if !exists {
		return fallbackRuleSelection{state: fallbackStateUnset, usable: []string{"CLAUDE.md"}}
	}
	if node.kind != tomlNodeValue {
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "project_doc_fallback_filenames in config.toml must be an array of strings.")
		return fallbackRuleSelection{state: fallbackStateUnreadable}
	}
	arr, isArr := node.val.([]any)
	if !isArr {
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "project_doc_fallback_filenames in config.toml must be an array of strings.")
		return fallbackRuleSelection{state: fallbackStateUnreadable}
	}
	parsedItems := make([]string, 0, len(arr))
	for _, elem := range arr {
		s, isStr := elem.(string)
		if !isStr {
			addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "project_doc_fallback_filenames in config.toml must contain only string entries.")
			return fallbackRuleSelection{state: fallbackStateUnreadable}
		}
		parsedItems = append(parsedItems, s)
	}
	if len(parsedItems) == 0 {
		// Explicitly declared empty list: do NOT default to CLAUDE.md.
		return fallbackRuleSelection{state: fallbackStateDeclaredEmpty}
	}
	var valid []string
	rejected := 0
	for _, val := range parsedItems {
		if isPlainConfigFilename(val) {
			valid = append(valid, val)
		} else {
			rejected++
		}
	}
	if rejected > 0 {
		addDiagnostic(diags, "EFFECTIVE_STATE_UNRESOLVED", "project_doc_fallback_filenames contains invalid non-plain filename entries.")
	}
	return fallbackRuleSelection{state: fallbackStateDeclared, usable: valid, rejected: rejected}
}

type tomlNodeKind int

const (
	tomlNodeImplicitTable tomlNodeKind = iota
	tomlNodeExplicitTable
	tomlNodeDottedTable
	tomlNodeArrayOfTables
	tomlNodeInlineTable
	tomlNodeValue
)

// tomlNode forms a collision-free segment-keyed trie (R9-P2-2) where each map key
// is an exact decoded TOML key segment (never joined by NUL or any separator).
type tomlNode struct {
	kind     tomlNodeKind
	children map[string]*tomlNode
	array    []*tomlNode
	val      any
}

func newTOMLTableNode(kind tomlNodeKind) *tomlNode {
	return &tomlNode{
		kind:     kind,
		children: make(map[string]*tomlNode),
	}
}

const maxTOMLNestingDepth = 128

type tomlParser struct {
	src string
	pos int
	n   int
}

// parseTOMLDocument validates and parses an entire TOML 1.0 document strictly
// (R9-P2-1 & R9-P2-2), failing closed on any syntax error, invalid escape,
// delimiter mismatch, trailing garbage, malformed header, or duplicate/conflicting key.
func parseTOMLDocument(src string) (*tomlNode, bool) {
	if !utf8.ValidString(src) {
		return nil, false
	}
	p := &tomlParser{src: src, n: len(src)}
	if strings.HasPrefix(src, "\xef\xbb\xbf") {
		p.pos = 3
	}

	root := newTOMLTableNode(tomlNodeExplicitTable)
	curTable := root

	for {
		if !p.skipWSAndComments(true) {
			return nil, false
		}
		if p.pos >= p.n {
			return root, true
		}

		if p.src[p.pos] == '[' {
			isArrayTable := p.pos+1 < p.n && p.src[p.pos+1] == '['
			if isArrayTable {
				p.pos += 2
			} else {
				p.pos++
			}
			p.skipHorizWS()
			segs, ok := p.parseKey()
			if !ok || len(segs) == 0 {
				return nil, false
			}
			p.skipHorizWS()
			if isArrayTable {
				if p.pos+1 >= p.n || p.src[p.pos] != ']' || p.src[p.pos+1] != ']' {
					return nil, false
				}
				p.pos += 2
			} else {
				if p.pos >= p.n || p.src[p.pos] != ']' {
					return nil, false
				}
				p.pos++
			}
			if !p.expectLineEnd() {
				return nil, false
			}
			nextTable, ok := navigateTOMLTableHeader(root, segs, isArrayTable)
			if !ok {
				return nil, false
			}
			curTable = nextTable
			continue
		}

		segs, ok := p.parseKey()
		if !ok || len(segs) == 0 {
			return nil, false
		}
		p.skipHorizWS()
		if p.pos >= p.n || p.src[p.pos] != '=' {
			return nil, false
		}
		p.pos++
		p.skipHorizWS()
		valNode, ok := p.parseValue(0)
		if !ok {
			return nil, false
		}
		if !p.expectLineEnd() {
			return nil, false
		}
		if !insertTOMLValue(curTable, segs, valNode) {
			return nil, false
		}
	}
}

func navigateTOMLTableHeader(root *tomlNode, segs []string, isArrayTable bool) (*tomlNode, bool) {
	cur := root
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		child, exists := cur.children[seg]
		if !exists {
			child = newTOMLTableNode(tomlNodeImplicitTable)
			cur.children[seg] = child
			cur = child
			continue
		}
		switch child.kind {
		case tomlNodeImplicitTable, tomlNodeExplicitTable, tomlNodeDottedTable:
			cur = child
		case tomlNodeArrayOfTables:
			if len(child.array) == 0 {
				return nil, false
			}
			cur = child.array[len(child.array)-1]
		default:
			// Cannot descend through a scalar/array value or immutable inline table.
			return nil, false
		}
	}

	last := segs[len(segs)-1]
	existing, exists := cur.children[last]
	if isArrayTable {
		if !exists {
			elem := newTOMLTableNode(tomlNodeExplicitTable)
			cur.children[last] = &tomlNode{
				kind:  tomlNodeArrayOfTables,
				array: []*tomlNode{elem},
			}
			return elem, true
		}
		if existing.kind != tomlNodeArrayOfTables {
			return nil, false
		}
		elem := newTOMLTableNode(tomlNodeExplicitTable)
		existing.array = append(existing.array, elem)
		return elem, true
	}

	if !exists {
		tbl := newTOMLTableNode(tomlNodeExplicitTable)
		cur.children[last] = tbl
		return tbl, true
	}
	if existing.kind == tomlNodeImplicitTable {
		existing.kind = tomlNodeExplicitTable
		return existing, true
	}
	// Duplicate explicit table, dotted table reopen, array-of-tables, inline table, or value.
	return nil, false
}

func insertTOMLValue(table *tomlNode, segs []string, valNode *tomlNode) bool {
	cur := table
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		child, exists := cur.children[seg]
		if !exists {
			child = newTOMLTableNode(tomlNodeDottedTable)
			cur.children[seg] = child
			cur = child
			continue
		}
		// R10-P2-3: Promote implicit intermediate table nodes traversed by dotted
		// key assignments (e.g. `b.x = 1` under `[a]` after `[a.b.c]`) to
		// tomlNodeDottedTable so a subsequent explicit `[a.b]` header is rejected!
		if child.kind == tomlNodeImplicitTable {
			child.kind = tomlNodeDottedTable
		}
		if child.kind == tomlNodeDottedTable {
			cur = child
			continue
		}
		return false
	}
	last := segs[len(segs)-1]
	if _, exists := cur.children[last]; exists {
		return false
	}
	cur.children[last] = valNode
	return true
}

func (p *tomlParser) skipHorizWS() {
	for p.pos < p.n && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

func (p *tomlParser) skipComment() bool {
	// Caller verified p.src[p.pos] == '#'.
	p.pos++
	for p.pos < p.n {
		c := p.src[p.pos]
		if c == '\n' {
			return true
		}
		if c == '\r' {
			if p.pos+1 < p.n && p.src[p.pos+1] == '\n' {
				return true
			}
			return false
		}
		if (c < 0x20 && c != '\t') || c == 0x7F {
			return false
		}
		p.pos++
	}
	return true
}

func (p *tomlParser) skipWSAndComments(allowNewlines bool) bool {
	for p.pos < p.n {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' {
			p.pos++
			continue
		}
		if allowNewlines {
			if c == '\n' {
				p.pos++
				continue
			}
			if c == '\r' {
				if p.pos+1 < p.n && p.src[p.pos+1] == '\n' {
					p.pos += 2
					continue
				}
				return false
			}
			if c == '#' {
				if !p.skipComment() {
					return false
				}
				continue
			}
		}
		break
	}
	return true
}

func (p *tomlParser) expectLineEnd() bool {
	p.skipHorizWS()
	if p.pos >= p.n {
		return true
	}
	c := p.src[p.pos]
	if c == '#' {
		if !p.skipComment() {
			return false
		}
		if p.pos >= p.n {
			return true
		}
		c = p.src[p.pos]
	}
	if c == '\n' {
		p.pos++
		return true
	}
	if c == '\r' && p.pos+1 < p.n && p.src[p.pos+1] == '\n' {
		p.pos += 2
		return true
	}
	return false
}

func isTOMLBareKeyChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func (p *tomlParser) parseKeySegment() (string, bool) {
	if p.pos >= p.n {
		return "", false
	}
	c := p.src[p.pos]
	if isTOMLBareKeyChar(c) {
		start := p.pos
		for p.pos < p.n && isTOMLBareKeyChar(p.src[p.pos]) {
			p.pos++
		}
		return p.src[start:p.pos], true
	}
	if c == '"' {
		// Triple-quoted strings are invalid as TOML keys.
		if p.pos+2 < p.n && p.src[p.pos+1] == '"' && p.src[p.pos+2] == '"' {
			return "", false
		}
		return p.parseBasicString()
	}
	if c == '\'' {
		if p.pos+2 < p.n && p.src[p.pos+1] == '\'' && p.src[p.pos+2] == '\'' {
			return "", false
		}
		return p.parseLiteralString()
	}
	return "", false
}

func (p *tomlParser) parseKey() ([]string, bool) {
	seg, ok := p.parseKeySegment()
	if !ok {
		return nil, false
	}
	segs := []string{seg}
	for {
		p.skipHorizWS()
		if p.pos < p.n && p.src[p.pos] == '.' {
			p.pos++
			p.skipHorizWS()
			nextSeg, ok := p.parseKeySegment()
			if !ok {
				return nil, false
			}
			segs = append(segs, nextSeg)
			continue
		}
		break
	}
	return segs, true
}

func (p *tomlParser) parseEscape(sb *strings.Builder) bool {
	if p.pos >= p.n {
		return false
	}
	esc := p.src[p.pos]
	p.pos++
	switch esc {
	case 'b':
		sb.WriteByte('\b')
	case 't':
		sb.WriteByte('\t')
	case 'n':
		sb.WriteByte('\n')
	case 'f':
		sb.WriteByte('\f')
	case 'r':
		sb.WriteByte('\r')
	case '"':
		sb.WriteByte('"')
	case '\\':
		sb.WriteByte('\\')
	case 'u':
		if p.pos+4 > p.n {
			return false
		}
		cp, err := strconv.ParseUint(p.src[p.pos:p.pos+4], 16, 32)
		if err != nil || (cp >= 0xD800 && cp <= 0xDFFF) {
			return false
		}
		sb.WriteRune(rune(cp))
		p.pos += 4
	case 'U':
		if p.pos+8 > p.n {
			return false
		}
		cp, err := strconv.ParseUint(p.src[p.pos:p.pos+8], 16, 32)
		if err != nil || cp > 0x10FFFF || (cp >= 0xD800 && cp <= 0xDFFF) {
			return false
		}
		sb.WriteRune(rune(cp))
		p.pos += 8
	default:
		return false
	}
	return true
}

func (p *tomlParser) parseBasicString() (string, bool) {
	if p.pos >= p.n || p.src[p.pos] != '"' {
		return "", false
	}
	p.pos++
	var sb strings.Builder
	for p.pos < p.n {
		c := p.src[p.pos]
		if c == '"' {
			p.pos++
			return sb.String(), true
		}
		if c == '\\' {
			p.pos++
			if !p.parseEscape(&sb) {
				return "", false
			}
			continue
		}
		if c == '\n' || c == '\r' || (c < 0x20 && c != '\t') || c == 0x7F {
			return "", false
		}
		sb.WriteByte(c)
		p.pos++
	}
	return "", false
}

func (p *tomlParser) parseMultilineBasicString() (string, bool) {
	if p.pos+2 >= p.n || p.src[p.pos] != '"' || p.src[p.pos+1] != '"' || p.src[p.pos+2] != '"' {
		return "", false
	}
	p.pos += 3
	// Trim immediate newline after opening delimiter.
	if p.pos < p.n && p.src[p.pos] == '\n' {
		p.pos++
	} else if p.pos+1 < p.n && p.src[p.pos] == '\r' && p.src[p.pos+1] == '\n' {
		p.pos += 2
	}
	var sb strings.Builder
	for p.pos < p.n {
		c := p.src[p.pos]
		if c == '"' {
			// Count consecutive quotes: 1-2 are content; 3-5 close the multiline string; 6+ is invalid.
			qCount := 0
			for p.pos+qCount < p.n && p.src[p.pos+qCount] == '"' {
				qCount++
			}
			if qCount < 3 {
				for k := 0; k < qCount; k++ {
					sb.WriteByte('"')
				}
				p.pos += qCount
				continue
			}
			if qCount <= 5 {
				for k := 0; k < qCount-3; k++ {
					sb.WriteByte('"')
				}
				p.pos += qCount
				return sb.String(), true
			}
			return "", false
		}
		if c == '\\' {
			p.pos++
			if p.pos >= p.n {
				return "", false
			}
			// Line-ending backslash: `\` followed by optional horizontal whitespace + newline.
			if p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\n' || p.src[p.pos] == '\r' {
				p.skipHorizWS()
				if p.pos < p.n && p.src[p.pos] == '\n' {
					p.pos++
				} else if p.pos+1 < p.n && p.src[p.pos] == '\r' && p.src[p.pos+1] == '\n' {
					p.pos += 2
				} else {
					return "", false
				}
				for p.pos < p.n {
					wc := p.src[p.pos]
					if wc == ' ' || wc == '\t' || wc == '\n' {
						p.pos++
						continue
					}
					if wc == '\r' && p.pos+1 < p.n && p.src[p.pos+1] == '\n' {
						p.pos += 2
						continue
					}
					break
				}
				continue
			}
			if !p.parseEscape(&sb) {
				return "", false
			}
			continue
		}
		if c == '\r' {
			if p.pos+1 < p.n && p.src[p.pos+1] == '\n' {
				sb.WriteString("\r\n")
				p.pos += 2
				continue
			}
			return "", false
		}
		if c == '\n' {
			sb.WriteByte('\n')
			p.pos++
			continue
		}
		if (c < 0x20 && c != '\t') || c == 0x7F {
			return "", false
		}
		sb.WriteByte(c)
		p.pos++
	}
	return "", false
}

func (p *tomlParser) parseLiteralString() (string, bool) {
	if p.pos >= p.n || p.src[p.pos] != '\'' {
		return "", false
	}
	p.pos++
	start := p.pos
	for p.pos < p.n {
		c := p.src[p.pos]
		if c == '\'' {
			s := p.src[start:p.pos]
			p.pos++
			return s, true
		}
		if c == '\n' || c == '\r' || (c < 0x20 && c != '\t') || c == 0x7F {
			return "", false
		}
		p.pos++
	}
	return "", false
}

func (p *tomlParser) parseMultilineLiteralString() (string, bool) {
	if p.pos+2 >= p.n || p.src[p.pos] != '\'' || p.src[p.pos+1] != '\'' || p.src[p.pos+2] != '\'' {
		return "", false
	}
	p.pos += 3
	if p.pos < p.n && p.src[p.pos] == '\n' {
		p.pos++
	} else if p.pos+1 < p.n && p.src[p.pos] == '\r' && p.src[p.pos+1] == '\n' {
		p.pos += 2
	}
	var sb strings.Builder
	for p.pos < p.n {
		c := p.src[p.pos]
		if c == '\'' {
			qCount := 0
			for p.pos+qCount < p.n && p.src[p.pos+qCount] == '\'' {
				qCount++
			}
			if qCount < 3 {
				for k := 0; k < qCount; k++ {
					sb.WriteByte('\'')
				}
				p.pos += qCount
				continue
			}
			if qCount <= 5 {
				for k := 0; k < qCount-3; k++ {
					sb.WriteByte('\'')
				}
				p.pos += qCount
				return sb.String(), true
			}
			return "", false
		}
		if c == '\r' {
			if p.pos+1 < p.n && p.src[p.pos+1] == '\n' {
				sb.WriteString("\r\n")
				p.pos += 2
				continue
			}
			return "", false
		}
		if c == '\n' {
			sb.WriteByte('\n')
			p.pos++
			continue
		}
		if (c < 0x20 && c != '\t') || c == 0x7F {
			return "", false
		}
		sb.WriteByte(c)
		p.pos++
	}
	return "", false
}

func (p *tomlParser) parseValue(depth int) (*tomlNode, bool) {
	if depth > maxTOMLNestingDepth || p.pos >= p.n {
		return nil, false
	}
	c := p.src[p.pos]
	switch c {
	case '"':
		var (
			s  string
			ok bool
		)
		if p.pos+2 < p.n && p.src[p.pos+1] == '"' && p.src[p.pos+2] == '"' {
			s, ok = p.parseMultilineBasicString()
		} else {
			s, ok = p.parseBasicString()
		}
		if !ok {
			return nil, false
		}
		return &tomlNode{kind: tomlNodeValue, val: s}, true
	case '\'':
		var (
			s  string
			ok bool
		)
		if p.pos+2 < p.n && p.src[p.pos+1] == '\'' && p.src[p.pos+2] == '\'' {
			s, ok = p.parseMultilineLiteralString()
		} else {
			s, ok = p.parseLiteralString()
		}
		if !ok {
			return nil, false
		}
		return &tomlNode{kind: tomlNodeValue, val: s}, true
	case '[':
		return p.parseArray(depth + 1)
	case '{':
		return p.parseInlineTable(depth + 1)
	default:
		return p.parseScalarAtom()
	}
}

func (p *tomlParser) parseArray(depth int) (*tomlNode, bool) {
	if p.pos >= p.n || p.src[p.pos] != '[' {
		return nil, false
	}
	p.pos++
	if !p.skipWSAndComments(true) {
		return nil, false
	}
	elems := make([]any, 0)
	for p.pos < p.n && p.src[p.pos] != ']' {
		valNode, ok := p.parseValue(depth)
		if !ok {
			return nil, false
		}
		if valNode.kind == tomlNodeValue {
			elems = append(elems, valNode.val)
		} else {
			elems = append(elems, valNode)
		}
		if !p.skipWSAndComments(true) {
			return nil, false
		}
		if p.pos < p.n && p.src[p.pos] == ',' {
			p.pos++
			if !p.skipWSAndComments(true) {
				return nil, false
			}
			continue
		}
		if p.pos >= p.n || p.src[p.pos] != ']' {
			return nil, false
		}
	}
	if p.pos >= p.n || p.src[p.pos] != ']' {
		return nil, false
	}
	p.pos++
	return &tomlNode{kind: tomlNodeValue, val: elems}, true
}

func (p *tomlParser) parseInlineTable(depth int) (*tomlNode, bool) {
	if p.pos >= p.n || p.src[p.pos] != '{' {
		return nil, false
	}
	p.pos++
	p.skipHorizWS()
	tbl := newTOMLTableNode(tomlNodeInlineTable)
	if p.pos < p.n && p.src[p.pos] == '}' {
		p.pos++
		return tbl, true
	}
	for {
		segs, ok := p.parseKey()
		if !ok || len(segs) == 0 {
			return nil, false
		}
		p.skipHorizWS()
		if p.pos >= p.n || p.src[p.pos] != '=' {
			return nil, false
		}
		p.pos++
		p.skipHorizWS()
		valNode, ok := p.parseValue(depth)
		if !ok {
			return nil, false
		}
		if !insertTOMLValue(tbl, segs, valNode) {
			return nil, false
		}
		p.skipHorizWS()
		if p.pos >= p.n {
			return nil, false
		}
		if p.src[p.pos] == ',' {
			p.pos++
			p.skipHorizWS()
			// Per TOML 1.0, trailing comma is invalid inside inline tables.
			if p.pos >= p.n || p.src[p.pos] == '}' {
				return nil, false
			}
			continue
		}
		if p.src[p.pos] == '}' {
			p.pos++
			return tbl, true
		}
		return nil, false
	}
}

func isTOMLValueDelim(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '#' || b == ',' || b == ']' || b == '}'
}

// Distinct typed wrappers for non-string TOML scalars so numbers and dates/times
// NEVER type-assert as Go string in string-array config fields (R10-P2-2).
type tomlNumber string
type tomlDateTime string

func (p *tomlParser) parseScalarAtom() (*tomlNode, bool) {
	start := p.pos
	for p.pos < p.n && !isTOMLValueDelim(p.src[p.pos]) {
		p.pos++
	}
	if p.pos == start {
		return nil, false
	}
	tok := p.src[start:p.pos]

	// Handle TOML 1.0 RFC3339 date-time with a single space separator: `YYYY-MM-DD HH:MM:SS...`.
	if len(tok) == 10 && isTOMLLocalDate(tok) && p.pos+9 <= p.n && p.src[p.pos] == ' ' &&
		isASCIIDigit(p.src[p.pos+1]) && isASCIIDigit(p.src[p.pos+2]) && p.src[p.pos+3] == ':' {
		p.pos++ // include single space
		for p.pos < p.n && !isTOMLValueDelim(p.src[p.pos]) {
			p.pos++
		}
		tok = p.src[start:p.pos]
	}

	if tok == "true" {
		return &tomlNode{kind: tomlNodeValue, val: true}, true
	}
	if tok == "false" {
		return &tomlNode{kind: tomlNodeValue, val: false}, true
	}
	if isValidTOMLNumber(tok) {
		return &tomlNode{kind: tomlNodeValue, val: tomlNumber(tok)}, true
	}
	if isValidTOMLDateTime(tok) {
		return &tomlNode{kind: tomlNodeValue, val: tomlDateTime(tok)}, true
	}
	return nil, false
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

func isValidTOMLUnderscoreDigits(s string, isDigit func(byte) bool) bool {
	if len(s) == 0 || !isDigit(s[0]) || !isDigit(s[len(s)-1]) {
		return false
	}
	prevUnderscore := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '_' {
			if prevUnderscore {
				return false
			}
			prevUnderscore = true
			continue
		}
		if !isDigit(b) {
			return false
		}
		prevUnderscore = false
	}
	return true
}

func isValidTOMLNumber(s string) bool {
	if s == "" {
		return false
	}
	// Non-decimal integer literals (no sign allowed per TOML 1.0).
	if strings.HasPrefix(s, "0x") {
		return isValidTOMLUnderscoreDigits(s[2:], func(b byte) bool {
			return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
		})
	}
	if strings.HasPrefix(s, "0o") {
		return isValidTOMLUnderscoreDigits(s[2:], func(b byte) bool {
			return b >= '0' && b <= '7'
		})
	}
	if strings.HasPrefix(s, "0b") {
		return isValidTOMLUnderscoreDigits(s[2:], func(b byte) bool {
			return b == '0' || b == '1'
		})
	}

	body := s
	if body[0] == '+' || body[0] == '-' {
		body = body[1:]
		if body == "" {
			return false
		}
	}
	if body == "inf" || body == "nan" {
		return true
	}

	// Split optional exponent.
	expIdx := strings.IndexAny(body, "eE")
	mantissa := body
	if expIdx >= 0 {
		expPart := body[expIdx+1:]
		if expPart == "" {
			return false
		}
		if expPart[0] == '+' || expPart[0] == '-' {
			expPart = expPart[1:]
		}
		if !isValidTOMLUnderscoreDigits(expPart, isASCIIDigit) {
			return false
		}
		mantissa = body[:expIdx]
	}

	dotIdx := strings.IndexByte(mantissa, '.')
	intPart := mantissa
	if dotIdx >= 0 {
		fracPart := mantissa[dotIdx+1:]
		if !isValidTOMLUnderscoreDigits(fracPart, isASCIIDigit) {
			return false
		}
		intPart = mantissa[:dotIdx]
	}
	if !isValidTOMLUnderscoreDigits(intPart, isASCIIDigit) {
		return false
	}
	// Leading zeros like `01` or `0_0` are invalid in TOML 1.0 (only single `0` allowed).
	if len(intPart) > 1 && intPart[0] == '0' {
		return false
	}
	return true
}

func parse2Digits(s string) (int, bool) {
	if len(s) != 2 || !isASCIIDigit(s[0]) || !isASCIIDigit(s[1]) {
		return 0, false
	}
	return int(s[0]-'0')*10 + int(s[1]-'0'), true
}

func isTOMLLocalDate(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for _, idx := range []int{0, 1, 2, 3} {
		if !isASCIIDigit(s[idx]) {
			return false
		}
	}
	year, _ := strconv.Atoi(s[0:4])
	month, ok1 := parse2Digits(s[5:7])
	day, ok2 := parse2Digits(s[8:10])
	if !ok1 || !ok2 || month < 1 || month > 12 || day < 1 {
		return false
	}
	daysInMonth := [13]int{0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
		daysInMonth[2] = 29
	}
	return day <= daysInMonth[month]
}

func isTOMLLocalTime(s string) bool {
	if len(s) < 8 || s[2] != ':' || s[5] != ':' {
		return false
	}
	hour, ok1 := parse2Digits(s[0:2])
	min, ok2 := parse2Digits(s[3:5])
	sec, ok3 := parse2Digits(s[6:8])
	// R10-P2-4: Strictly enforce 00..59 seconds (reject impossible :60 leap-second timestamps).
	if !ok1 || !ok2 || !ok3 || hour > 23 || min > 59 || sec > 59 {
		return false
	}
	if len(s) == 8 {
		return true
	}
	if s[8] != '.' || len(s) == 9 {
		return false
	}
	for i := 9; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

func isValidTOMLDateTime(s string) bool {
	if isTOMLLocalDate(s) || isTOMLLocalTime(s) {
		return true
	}
	if len(s) < 19 {
		return false
	}
	if !isTOMLLocalDate(s[:10]) {
		return false
	}
	sep := s[10]
	if sep != 'T' && sep != 't' && sep != ' ' {
		return false
	}
	rest := s[11:]
	// Optional offset: Z / z / +HH:MM / -HH:MM
	if strings.HasSuffix(rest, "Z") || strings.HasSuffix(rest, "z") {
		return isTOMLLocalTime(rest[:len(rest)-1])
	}
	if len(rest) >= 14 {
		offIdx := len(rest) - 6
		if (rest[offIdx] == '+' || rest[offIdx] == '-') && rest[offIdx+3] == ':' {
			oh, ok1 := parse2Digits(rest[offIdx+1 : offIdx+3])
			om, ok2 := parse2Digits(rest[offIdx+4 : offIdx+6])
			if ok1 && ok2 && oh <= 23 && om <= 59 {
				return isTOMLLocalTime(rest[:offIdx])
			}
			return false
		}
	}
	return isTOMLLocalTime(rest)
}

func listCodexRules(codexHome, cwd, now string) (proxysdk.CustomizationListResult, error) {
	var diags []proxysdk.CustomizationDiagnostic
	var items []proxysdk.CustomizationItem

	addRuleFile := func(dir, level, originKind, scopeKey, appliesTo, fname, status, nType string) bool {
		full := filepath.Join(dir, fname)
		info, err := os.Lstat(full)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return false
		}
		text, truncated, ok := readBoundedNoSymlink(full, 256*1024)
		var lineCount *int
		if ok {
			n := strings.Count(text, "\n") + 1
			if text == "" {
				n = 0
			}
			lineCount = &n
		}
		act := "enabled"
		if status == "inactive" {
			act = "disabled"
		}
		items = append(items, proxysdk.CustomizationItem{
			ID:         proxysdk.StableCustomizationID(PluginID, "rule", scopeKey, full, nType),
			Kind:       "rule",
			Name:       fname,
			NativeType: nType,
			Activation: act,
			Scope:      proxysdk.CustomizationScope{Level: level, Root: dir},
			Origin:     proxysdk.CustomizationOrigin{Kind: originKind, Path: full},
			Discovery:  proxysdk.CustomizationDiscovery{Method: "filesystem_scan"},
			Rule: &proxysdk.RuleCustomization{
				AppliesTo: appliesTo,
				LineCount: lineCount,
				Truncated: truncated,
				Status:    status,
			},
		})
		return true
	}

	// User scope: AGENTS.override.md > AGENTS.md.
	if codexHome != "" {
		if addRuleFile(codexHome, "user", "user_file", "user", "", "AGENTS.override.md", "effective", "agents.override.md") {
			addRuleFile(codexHome, "user", "user_file", "user", "", "AGENTS.md", "inactive", "agents.md")
		} else {
			addRuleFile(codexHome, "user", "user_file", "user", "", "AGENTS.md", "effective", "agents.md")
		}
	}

	// Workspace scope: exact TS customization.ts:804-836 contextual nativeType rules (R2-P2-3).
	if cwd != "" {
		sel := loadFallbackRuleSelection(codexHome, &diags)
		scopeKey := "workspace:" + cwd
		var fallbackList []string
		if sel.state == fallbackStateUnset || sel.state == fallbackStateDeclared {
			fallbackList = sel.usable
		}

		if addRuleFile(cwd, "workspace", "project_file", scopeKey, "", "AGENTS.override.md", "effective", "agents.override.md") {
			addRuleFile(cwd, "workspace", "project_file", scopeKey, "", "AGENTS.md", "inactive", "agents.md")
			for _, fb := range fallbackList {
				addRuleFile(cwd, "workspace", "project_file", scopeKey, "", fb, "inactive", "other-discovered")
			}
		} else if addRuleFile(cwd, "workspace", "project_file", scopeKey, "", "AGENTS.md", "effective", "agents.md") {
			for _, fb := range fallbackList {
				addRuleFile(cwd, "workspace", "project_file", scopeKey, "", fb, "inactive", "other-discovered")
			}
		} else if sel.state == fallbackStateUnreadable {
			// Unreadable config.toml: report default CLAUDE.md as configured (not effective).
			addRuleFile(cwd, "workspace", "project_file", scopeKey, "", "CLAUDE.md", "configured", "claude.md")
		} else {
			selected := false
			for _, fb := range fallbackList {
				st := "effective"
				if selected {
					st = "inactive"
				}
				nType := "other-discovered"
				if strings.EqualFold(fb, "claude.md") {
					nType = "claude.md"
				}
				if addRuleFile(cwd, "workspace", "project_file", scopeKey, "", fb, st, nType) {
					selected = true
				}
			}
		}
	}

	kept, truncated := capCustomizationItems(items)
	if truncated {
		addDiagnostic(&diags, "INVENTORY_TRUNCATED", "Rule inventory exceeded the item limit and was truncated.")
	}
	comp := "configured"
	if truncated || len(diags) > 0 {
		comp = "partial"
	}
	if diags == nil {
		diags = []proxysdk.CustomizationDiagnostic{}
	}
	return proxysdk.CustomizationListResult{
		Kind:         "rule",
		Status:       "ok",
		Completeness: comp,
		ObservedAt:   now,
		Items:        kept,
		Truncated:    truncated,
		Diagnostics:  diags,
	}, nil
}

func sortCustomizationItems(items []proxysdk.CustomizationItem) {
	sort.Slice(items, func(i, j int) bool {
		ki := items[i].Scope.Level + "\x00" + items[i].Name + "\x00" + items[i].ID
		kj := items[j].Scope.Level + "\x00" + items[j].Name + "\x00" + items[j].ID
		return ki < kj
	})
}

func readBoundedNoSymlink(path string, maxBytes int) (string, bool, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	buf := make([]byte, maxBytes+1)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", false, false
	}
	truncated := n > maxBytes
	if truncated {
		return proxysdk.TruncateUTF8Bytes(string(buf[:n]), maxBytes), true, true
	}
	return string(buf[:n]), false, true
}
