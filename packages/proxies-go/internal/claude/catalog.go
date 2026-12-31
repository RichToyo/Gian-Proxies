package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// ModelInfo describes a Claude model discovered without starting a paid turn.
type ModelInfo struct {
	ID               string
	Model            string // CLI --model argument ("" means configured default)
	DisplayName      string
	Description      string
	IsDefault        bool
	Hidden           bool
	DefaultEffort    string
	SupportedEfforts []string
}

// DiscoveredCapabilities holds billing-safe capability probe results.
type DiscoveredCapabilities struct {
	Models                      []ModelInfo
	PermissionModes             []string
	BuiltinFallbackActive       bool
	SupportsForwardSubagentText bool
}

const (
	claudeDefaultModelID       = "claude-default"
	scriptProbeBytes           = 16 * 1024
	gatewayModelsCacheMaxBytes = 1024 * 1024
	gatewayModelsMaxEntries    = 1000
	gatewayModelTextMaxLength  = 512
	currentSettingsModelDesc   = "From the current Claude settings configuration."
	builtinFallbackAliasDesc   = "Unverified alias from the built-in list."
)

var (
	effortHelpRe       = regexp.MustCompile(`(?s)--effort\s+<level>.*?\(([^)]*)\)`)
	permHelpRe         = regexp.MustCompile(`(?s)--permission-mode\s+<mode>.*?\(choices:\s*([^)]*)\)`)
	quotedModeRe       = regexp.MustCompile(`"([^"]+)"`)
	scriptHomeRe       = regexp.MustCompile(`(?:^|[\n;])\s*(?:export\s+)?HOME\s*=\s*("[^"\n]*"|'[^'\n]*'|[^\s;#]+)`)
	scriptConfigDirRe  = regexp.MustCompile(`CLAUDE_CONFIG_DIR\s*=\s*("[^"\n]*"|'[^'\n]*'|[^\s;]+)`)
	scriptVarDefaultRe = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*:?-([^}]*)\}`)
	scriptBaseURLRe    = regexp.MustCompile(`ANTHROPIC_BASE_URL\s*=\s*("[^"\n]*"|'[^'\n]*'|[^\s;]+)`)
	controlCharsRe     = regexp.MustCompile(`[\x00-\x1F\x7F]`)
	httpSchemeRe       = regexp.MustCompile(`(?i)^https?://`)
	builtinFallbackSet = map[string]bool{"opus": true, "sonnet": true, "haiku": true}
)

var fallbackPermissionModes = []string{"manual", "acceptEdits", "bypassPermissions", "plan", "dontAsk", "auto"}

var permissionModeCopy = map[string][2]string{
	"plan":              {"Plan", "Plan changes before applying them."},
	"manual":            {"Ask (manual)", "Ask before actions that require permission."},
	"default":           {"Ask (default)", "Ask before risky actions."},
	"acceptEdits":       {"Accept edits", "Auto-accept file edits; ask for other tools."},
	"bypassPermissions": {"Bypass permissions", "Skip permission prompts for this turn."},
	"auto":              {"Auto", "Let Claude review actions automatically."},
	"dontAsk":           {"Don't ask", "Deny risky actions without asking."},
}

// ParseEffortLevelsFromHelp extracts --effort choices from `claude --help`.
func ParseEffortLevelsFromHelp(helpText string) []string {
	m := effortHelpRe.FindStringSubmatch(helpText)
	if len(m) < 2 {
		return nil
	}
	seen := make(map[string]bool)
	var levels []string
	for _, raw := range strings.Split(m[1], ",") {
		lvl := strings.TrimSpace(raw)
		if lvl == "" || seen[lvl] {
			continue
		}
		seen[lvl] = true
		levels = append(levels, lvl)
	}
	return levels
}

// ParsePermissionModesFromHelp extracts `--permission-mode` choices from `claude --help`.
func ParsePermissionModesFromHelp(helpText string) []string {
	m := permHelpRe.FindStringSubmatch(helpText)
	if len(m) < 2 {
		return nil
	}
	seen := make(map[string]bool)
	var modes []string
	for _, q := range quotedModeRe.FindAllStringSubmatch(m[1], -1) {
		mode := strings.TrimSpace(q[1])
		if mode == "" || seen[mode] {
			continue
		}
		seen[mode] = true
		modes = append(modes, mode)
	}
	return modes
}

// DiscoverCapabilities defaults to billing-safe discovery (`claude --help`,
// local settings, gateway discovery cache, wrapper resolution, and metadata-only
// `initialize` control handshake) matching legacy claude-discovery.ts priority:
//  1. settings.availableModels (+ settings.model if absent)
//  2. cache/gateway-models.json (+ settings.model if absent)
//  3. native initialize.models (+ settings.model if absent)
//  4. settings.model alone
//  5. built-in fallback aliases (claude-alias-opus/sonnet/haiku)
func DiscoverCapabilities(ctx context.Context, binaryPath string, env []string, getenv func(string) string) DiscoveredCapabilities {
	if getenv == nil {
		getenv = os.Getenv
	}
	if binaryPath == "" {
		binaryPath = "claude"
	}

	var helpText string
	if res, err := proxysdk.RunBoundedCommand(ctx, binaryPath, []string{"--help"}, "", LaunchEnv(env, getenv), 8*time.Second, 256*1024); err == nil {
		helpText = res.Stdout + "\n" + res.Stderr
	}
	helpEfforts := ParseEffortLevelsFromHelp(helpText)
	permModes := ParsePermissionModesFromHelp(helpText)
	supportsForwardSubagentText := ParseForwardSubagentTextFromHelp(helpText)

	var settingsModels []string
	var gatewayModels []claudeGatewayModel
	var configuredModel string

	settingsPath := resolveClaudeSettingsPath(binaryPath, getenv)
	wrapperBaseURL := readWrapperAnthropicBaseURL(binaryPath)
	if settingsPath != "" {
		settings := readMergedSettings(filepath.Dir(settingsPath))
		if settings == nil {
			settings = readSettingsObject(settingsPath)
		}
		settingsModels = parseAvailableModels(settings)
		configuredModel = parseSettingsModel(settings)
		if len(settingsModels) == 0 {
			gatewayModels = readGatewayModelsCache(settingsPath, settings, wrapperBaseURL)
		}
	}

	var nativeModels []nativeModelEntry
	if len(settingsModels) == 0 && len(gatewayModels) == 0 {
		nativeModels = probeNativeModels(ctx, binaryPath, LaunchEnv(env, getenv))
	}

	nativeEfforts := func(nm nativeModelEntry) []string {
		if !nm.SupportsEffort {
			return nil
		}
		if len(nm.SupportedEffortLevels) > 0 {
			return append([]string(nil), nm.SupportedEffortLevels...)
		}
		return append([]string(nil), helpEfforts...)
	}

	defaultEntry := ModelInfo{
		ID:               claudeDefaultModelID,
		Model:            "",
		DisplayName:      "Default",
		Description:      "Uses Claude Code's configured default model.",
		IsDefault:        true,
		SupportedEfforts: append([]string(nil), helpEfforts...),
	}
	if getenv("GIAN_ALLOW_CLAUDE_PRINT_PROBE") == "1" {
		if model := probePrintModel(ctx, binaryPath, LaunchEnv(env, getenv)); model != "" {
			defaultEntry.DisplayName = "Default · " + model
		}
	}
	for _, nm := range nativeModels {
		if nm.Value == "default" {
			defaultEntry.DisplayName = nm.DisplayName
			defaultEntry.Description = nm.Description
			defaultEntry.SupportedEfforts = nativeEfforts(nm)
			break
		}
	}

	type menuEntry struct {
		idPrefix         string
		model            string
		displayName      string
		description      string
		hasCustomEfforts bool
		supportedEfforts []string
	}
	configuredEntry := func(model string) menuEntry {
		return menuEntry{
			idPrefix:    "claude-settings",
			model:       model,
			displayName: model,
			description: currentSettingsModelDesc,
		}
	}

	var menu []menuEntry
	hasMenu := false
	switch {
	case len(settingsModels) > 0:
		hasMenu = true
		for _, m := range settingsModels {
			menu = append(menu, menuEntry{
				idPrefix:    "claude-settings",
				model:       m,
				displayName: m,
				description: "From Claude settings availableModels.",
			})
		}
		if configuredModel != "" && !slices.Contains(settingsModels, configuredModel) {
			menu = append(menu, configuredEntry(configuredModel))
		}
	case len(gatewayModels) > 0:
		hasMenu = true
		hasConfigured := false
		for _, gm := range gatewayModels {
			if gm.ID == configuredModel {
				hasConfigured = true
			}
			menu = append(menu, menuEntry{
				idPrefix:    "claude-gateway",
				model:       gm.ID,
				displayName: gm.DisplayName,
				description: "From Claude gateway model discovery cache.",
			})
		}
		if configuredModel != "" && !hasConfigured {
			menu = append(menu, configuredEntry(configuredModel))
		}
	case len(nativeModels) > 0:
		hasMenu = true
		hasConfigured := false
		for _, nm := range nativeModels {
			if nm.Value == configuredModel {
				hasConfigured = true
			}
			if nm.Value == "default" {
				continue
			}
			prefix := "claude-native"
			if nm.Value == configuredModel {
				prefix = "claude-settings"
			} else if builtinFallbackSet[nm.Value] {
				prefix = "claude-alias"
			}
			menu = append(menu, menuEntry{
				idPrefix:         prefix,
				model:            nm.Value,
				displayName:      nm.DisplayName,
				description:      nm.Description,
				hasCustomEfforts: true,
				supportedEfforts: nativeEfforts(nm),
			})
		}
		if configuredModel != "" && configuredModel != "default" && !hasConfigured {
			menu = append(menu, configuredEntry(configuredModel))
		}
	case configuredModel != "":
		hasMenu = true
		menu = []menuEntry{configuredEntry(configuredModel)}
	}

	if hasMenu {
		usedIDs := make(map[string]bool, len(menu))
		models := make([]ModelInfo, 0, 1+len(menu))
		models = append(models, defaultEntry)
		for _, entry := range menu {
			slug := slugifyModelID(entry.model)
			id := entry.idPrefix + "-" + slug
			for n := 2; usedIDs[id]; n++ {
				id = fmt.Sprintf("%s-%s-%d", entry.idPrefix, slug, n)
			}
			usedIDs[id] = true
			efforts := append([]string(nil), helpEfforts...)
			if entry.hasCustomEfforts {
				efforts = entry.supportedEfforts
			}
			models = append(models, ModelInfo{
				ID:               id,
				Model:            entry.model,
				DisplayName:      entry.displayName,
				Description:      entry.description,
				SupportedEfforts: efforts,
			})
		}
		return DiscoveredCapabilities{
			Models:                      models,
			PermissionModes:             permModes,
			BuiltinFallbackActive:       false,
			SupportsForwardSubagentText: supportsForwardSubagentText,
		}
	}

	return DiscoveredCapabilities{
		Models: []ModelInfo{
			defaultEntry,
			{
				ID:               "claude-alias-opus",
				Model:            "opus",
				DisplayName:      "Opus",
				Description:      "Most capable for complex work. " + builtinFallbackAliasDesc,
				SupportedEfforts: append([]string(nil), helpEfforts...),
			},
			{
				ID:               "claude-alias-sonnet",
				Model:            "sonnet",
				DisplayName:      "Sonnet",
				Description:      "Best for everyday tasks. " + builtinFallbackAliasDesc,
				SupportedEfforts: append([]string(nil), helpEfforts...),
			},
			{
				ID:               "claude-alias-haiku",
				Model:            "haiku",
				DisplayName:      "Haiku",
				Description:      "Fastest for quick answers. " + builtinFallbackAliasDesc,
				SupportedEfforts: append([]string(nil), helpEfforts...),
			},
		},
		PermissionModes:             permModes,
		BuiltinFallbackActive:       true,
		SupportsForwardSubagentText: supportsForwardSubagentText,
	}
}

// LabelDefaultModel updates the empty-model Default catalog entry with the
// detected model ID reported by `system:init`. Returns true only when changed.
func LabelDefaultModel(models []ModelInfo, detectedModelID string) bool {
	id := strings.TrimSpace(detectedModelID)
	if id == "" {
		return false
	}
	for i := range models {
		if models[i].IsDefault && models[i].Model == "" {
			dn := "Default · " + id
			if models[i].DisplayName == dn {
				return false
			}
			models[i].DisplayName = dn
			return true
		}
	}
	return false
}

type nativeModelEntry struct {
	Value                 string   `json:"value"`
	DisplayName           string   `json:"displayName"`
	Description           string   `json:"description"`
	SupportsEffort        bool     `json:"supportsEffort"`
	SupportedEffortLevels []string `json:"supportedEffortLevels"`
}

func probeNativeModels(ctx context.Context, binaryPath string, env []string) []nativeModelEntry {
	tmpDir, err := os.MkdirTemp("", "gian-claude-model-catalog-*")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(tmpDir)

	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
		Binary: binaryPath,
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
	})
	if err != nil {
		return nil
	}
	defer func() {
		_ = sp.Stop(500 * time.Millisecond)
		sp.CloseOutput()
	}()

	reqID := "gian-model-catalog"
	frame, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    map[string]any{"subtype": "initialize", "hooks": map[string]any{}},
	})
	if _, err := sp.Stdin.Write(append(frame, '\n')); err != nil {
		return nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	resCh := make(chan []nativeModelEntry, 1)
	go func() {
		fr := proxysdk.NewFrameReader(sp.Stdout, 1024*1024)
		for {
			line, rerr := fr.ReadLine()
			if rerr != nil {
				resCh <- nil
				return
			}
			var ev struct {
				Type     string `json:"type"`
				Response struct {
					Subtype   string `json:"subtype"`
					RequestID string `json:"request_id"`
					Response  struct {
						Models []nativeModelEntry `json:"models"`
					} `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			if ev.Type == "control_response" && ev.Response.RequestID == reqID {
				if ev.Response.Subtype == "success" {
					resCh <- filterValidNativeModels(ev.Response.Response.Models)
				} else {
					resCh <- nil
				}
				return
			}
		}
	}()

	select {
	case models := <-resCh:
		return models
	case <-probeCtx.Done():
		return nil
	}
}

func filterValidNativeModels(raw []nativeModelEntry) []nativeModelEntry {
	if len(raw) == 0 || len(raw) > 1000 {
		return nil
	}
	seen := make(map[string]bool)
	out := make([]nativeModelEntry, 0, len(raw))
	for _, m := range raw {
		if strings.TrimSpace(m.Value) == "" || strings.TrimSpace(m.DisplayName) == "" {
			return nil
		}
		if seen[m.Value] {
			continue
		}
		seen[m.Value] = true
		out = append(out, m)
	}
	return out
}

func readSettingsObject(p string) map[string]any {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func readMergedSettings(dir string) map[string]any {
	base := readSettingsObject(filepath.Join(dir, "settings.json"))
	local := readSettingsObject(filepath.Join(dir, "settings.local.json"))
	if base == nil && local == nil {
		return nil
	}
	out := make(map[string]any)
	for k, v := range base {
		out[k] = v
	}
	for k, v := range local {
		out[k] = v
	}
	return out
}

func preferredSettingsFile(dir string) string {
	for _, name := range []string{"settings.local.json", "settings.json"} {
		p := filepath.Join(dir, name)
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			return p
		}
	}
	return ""
}

func expandHomePath(raw, home string) string {
	if raw == "~" {
		return home
	}
	if strings.HasPrefix(raw, "~/") {
		return filepath.Join(home, raw[2:])
	}
	return raw
}

func stripMatchingQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func extractHomeFromScript(scriptText string) string {
	m := scriptHomeRe.FindStringSubmatch(scriptText)
	if len(m) < 2 {
		return ""
	}
	val := strings.TrimSpace(stripMatchingQuotes(m[1]))
	if val == "" || strings.Contains(val, "$") || !filepath.IsAbs(val) {
		return ""
	}
	return val
}

func extractClaudeConfigDirFromScript(scriptText, home string) string {
	m := scriptConfigDirRe.FindStringSubmatch(scriptText)
	if len(m) < 2 {
		return ""
	}
	val := stripMatchingQuotes(m[1])
	val = scriptVarDefaultRe.ReplaceAllString(val, "$1")
	val = strings.ReplaceAll(val, "$HOME", home)
	val = expandHomePath(val, home)
	if val == "" || strings.Contains(val, "$") || !filepath.IsAbs(val) {
		return ""
	}
	return val
}

func extractAnthropicBaseURLFromScript(scriptText string) string {
	m := scriptBaseURLRe.FindStringSubmatch(scriptText)
	if len(m) < 2 {
		return ""
	}
	val := strings.TrimSpace(stripMatchingQuotes(m[1]))
	if val == "" || strings.Contains(val, "$") || len(val) > 2048 {
		return ""
	}
	if controlCharsRe.MatchString(val) || !httpSchemeRe.MatchString(val) {
		return ""
	}
	return val
}

func readFileHead(path string, maxBytes int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, maxBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil
	}
	return buf[:n]
}

func resolveExecutablePath(binaryPath string) string {
	if binaryPath == "" {
		return ""
	}
	if filepath.IsAbs(binaryPath) {
		return binaryPath
	}
	if resolved, err := exec.LookPath(binaryPath); err == nil {
		return resolved
	}
	return binaryPath
}

func readWrapperAnthropicBaseURL(binaryPath string) string {
	head := readFileHead(resolveExecutablePath(binaryPath), scriptProbeBytes)
	if len(head) == 0 || bytes.IndexByte(head, 0) >= 0 {
		return ""
	}
	return extractAnthropicBaseURLFromScript(string(head))
}

func resolveClaudeSettingsPath(binaryPath string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	if fromEnv := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); fromEnv != "" {
		expanded := expandHomePath(fromEnv, home)
		if !filepath.IsAbs(expanded) {
			return ""
		}
		return preferredSettingsFile(expanded)
	}

	var dirs []string
	var scriptHome string
	if head := readFileHead(resolveExecutablePath(binaryPath), scriptProbeBytes); len(head) > 0 && bytes.IndexByte(head, 0) < 0 {
		script := string(head)
		scriptHome = extractHomeFromScript(script)
		effectiveHome := home
		if scriptHome != "" {
			effectiveHome = scriptHome
		}
		if dir := extractClaudeConfigDirFromScript(script, effectiveHome); dir != "" {
			dirs = append(dirs, dir)
		}
	}
	effectiveHome := home
	if scriptHome != "" {
		effectiveHome = scriptHome
	}
	if effectiveHome != "" {
		dirs = append(dirs, filepath.Join(effectiveHome, ".claude"))
	}
	for _, dir := range dirs {
		if found := preferredSettingsFile(dir); found != "" {
			return found
		}
	}
	return ""
}

type claudeGatewayModel struct {
	ID          string
	DisplayName string
}

func isSafeGatewayText(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || len(s) == 0 || len(s) > gatewayModelTextMaxLength || strings.TrimSpace(s) == "" {
		return "", false
	}
	if controlCharsRe.MatchString(s) {
		return "", false
	}
	return s, true
}

func isGatewayModelDiscoveryEnabled(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	norm := strings.ToLower(strings.TrimSpace(s))
	return norm == "1" || norm == "true"
}

func gatewayDiscoveryExplicitlyDisabled(settings map[string]any) bool {
	if settings == nil {
		return false
	}
	envObj, ok := settings["env"].(map[string]any)
	if !ok {
		return false
	}
	val, exists := envObj["CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"]
	if !exists {
		return false
	}
	return !isGatewayModelDiscoveryEnabled(val)
}

func enabledSettingsGatewayBaseURL(settings map[string]any) string {
	if settings == nil {
		return ""
	}
	envObj, ok := settings["env"].(map[string]any)
	if !ok {
		return ""
	}
	if !isGatewayModelDiscoveryEnabled(envObj["CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY"]) {
		return ""
	}
	raw, ok := envObj["ANTHROPIC_BASE_URL"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(raw)
}

func parseGatewayModelsCache(settings map[string]any, cache map[string]any, wrapperBaseURL string) []claudeGatewayModel {
	if gatewayDiscoveryExplicitlyDisabled(settings) || cache == nil {
		return nil
	}
	expected := make(map[string]bool)
	if settingsURL := enabledSettingsGatewayBaseURL(settings); settingsURL != "" {
		expected[settingsURL] = true
	}
	if w := strings.TrimSpace(wrapperBaseURL); w != "" {
		expected[w] = true
	}
	if len(expected) == 0 {
		return nil
	}
	rawCacheURL, ok := cache["baseUrl"].(string)
	if !ok {
		return nil
	}
	cacheURL := strings.TrimSpace(rawCacheURL)
	if cacheURL == "" || !expected[cacheURL] {
		return nil
	}
	rawModels, ok := cache["models"].([]any)
	if !ok || len(rawModels) == 0 || len(rawModels) > gatewayModelsMaxEntries {
		return nil
	}
	seen := make(map[string]bool, len(rawModels))
	models := make([]claudeGatewayModel, 0, len(rawModels))
	for _, rm := range rawModels {
		m, ok := rm.(map[string]any)
		if !ok {
			return nil
		}
		id, ok1 := isSafeGatewayText(m["id"])
		dn, ok2 := isSafeGatewayText(m["display_name"])
		if !ok1 || !ok2 {
			return nil
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, claudeGatewayModel{ID: id, DisplayName: dn})
	}
	return models
}

func readGatewayModelsCache(settingsPath string, settings map[string]any, wrapperBaseURL string) []claudeGatewayModel {
	cachePath := filepath.Join(filepath.Dir(settingsPath), "cache", "gateway-models.json")
	raw := readFileHead(cachePath, gatewayModelsCacheMaxBytes+1)
	if len(raw) == 0 || len(raw) > gatewayModelsCacheMaxBytes {
		return nil
	}
	var cache map[string]any
	if json.Unmarshal(raw, &cache) != nil {
		return nil
	}
	return parseGatewayModelsCache(settings, cache, wrapperBaseURL)
}

func parseAvailableModels(settings map[string]any) []string {
	if settings == nil {
		return nil
	}
	raw, ok := settings["availableModels"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		if s, ok := item.(string); ok && len(s) > 0 {
			out = append(out, s)
		}
	}
	return out
}

func parseSettingsModel(settings map[string]any) string {
	if settings == nil {
		return ""
	}
	s, ok := settings["model"].(string)
	if !ok {
		return ""
	}
	m := strings.TrimSpace(s)
	if m == "" || len(m) > gatewayModelTextMaxLength || controlCharsRe.MatchString(m) {
		return ""
	}
	return m
}

func slugifyModelID(model string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(model) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "model"
	}
	return s
}

func filterPermissionModes(discovered []string) []string {
	src := discovered
	if len(src) == 0 {
		src = fallbackPermissionModes
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(src))
	for _, m := range src {
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

// BuildCatalog constructs the gian.proxy CatalogResult for Claude Code.
func BuildCatalog(
	caps DiscoveredCapabilities,
	draft proxysdk.ConfigMap,
	slashCommands []proxysdk.SlashCommand,
) proxysdk.CatalogResult {
	var visible []ModelInfo
	for _, m := range caps.Models {
		if !m.Hidden {
			visible = append(visible, m)
		}
	}
	var defaultModel *ModelInfo
	for i := range visible {
		if visible[i].IsDefault {
			defaultModel = &visible[i]
			break
		}
	}
	if defaultModel == nil && len(visible) > 0 {
		defaultModel = &visible[0]
	}

	options := make([]proxysdk.ConfigOption, 0, 3)
	special := &proxysdk.SpecialCatalogs{}

	if len(visible) > 0 {
		choices := make([]proxysdk.ConfigChoice, 0, len(visible))
		for _, m := range visible {
			dn := m.DisplayName
			if dn == "" {
				dn = m.ID
			}
			choices = append(choices, proxysdk.ConfigChoice{
				Value:       m.ID,
				DisplayName: dn,
				Description: m.Description,
			})
		}
		var defVal any
		if defaultModel != nil {
			defVal = defaultModel.ID
		}
		options = append(options, proxysdk.ConfigOption{
			ID:           "model",
			DisplayName:  "Model",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: defVal,
			Choices:      choices,
		})
		special.Model = "model"
	}

	selectedModel := defaultModel
	if draftModel, ok := draft["model"].(string); ok && draftModel != "" {
		for i := range visible {
			if visible[i].ID == draftModel {
				selectedModel = &visible[i]
				break
			}
		}
	}

	var effortIDs []string
	seenEffort := make(map[string]bool)
	if selectedModel != nil && len(selectedModel.SupportedEfforts) > 0 {
		for _, e := range selectedModel.SupportedEfforts {
			if !seenEffort[e] {
				seenEffort[e] = true
				effortIDs = append(effortIDs, e)
			}
		}
	} else {
		for _, m := range visible {
			for _, e := range m.SupportedEfforts {
				if !seenEffort[e] {
					seenEffort[e] = true
					effortIDs = append(effortIDs, e)
				}
			}
		}
	}

	if len(effortIDs) > 0 {
		choices := make([]proxysdk.ConfigChoice, 0, len(effortIDs))
		for _, e := range effortIDs {
			choices = append(choices, proxysdk.ConfigChoice{Value: e, DisplayName: e})
		}
		defEffort := effortIDs[0]
		if selectedModel != nil && selectedModel.DefaultEffort != "" && slices.Contains(effortIDs, selectedModel.DefaultEffort) {
			defEffort = selectedModel.DefaultEffort
		}
		var effortModels []any
		for _, m := range visible {
			if len(m.SupportedEfforts) > 0 {
				effortModels = append(effortModels, m.ID)
			}
		}
		opt := proxysdk.ConfigOption{
			ID:           "effort",
			DisplayName:  "Effort",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: defEffort,
			Choices:      choices,
		}
		if len(effortModels) > 0 && len(effortModels) < len(visible) {
			opt.EnabledWhen = []proxysdk.ConfigCondition{{OptionID: "model", OneOf: effortModels}}
		}
		options = append(options, opt)
		special.Thinking = "effort"
	}

	permModes := filterPermissionModes(caps.PermissionModes)
	if len(permModes) > 0 {
		choices := make([]proxysdk.ConfigChoice, 0, len(permModes))
		for _, mode := range permModes {
			copyEntry, ok := permissionModeCopy[mode]
			dn := mode
			desc := ""
			if ok {
				dn = copyEntry[0]
				desc = copyEntry[1]
			}
			choices = append(choices, proxysdk.ConfigChoice{
				Value:       mode,
				DisplayName: dn,
				Description: desc,
			})
		}
		defPerm := "default"
		if slices.Contains(permModes, "manual") {
			defPerm = "manual"
		} else if slices.Contains(permModes, "default") {
			defPerm = "default"
		}
		options = append(options, proxysdk.ConfigOption{
			ID:           "permission_mode",
			DisplayName:  "Permission mode",
			Description:  "Claude CLI --permission-mode for this turn.",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: defPerm,
			Choices:      choices,
		})
		special.ApprovalMode = "permission_mode"
	}

	if slashCommands == nil {
		slashCommands = []proxysdk.SlashCommand{}
	}
	res := proxysdk.CatalogResult{
		Input: []proxysdk.InputDescriptor{
			{Type: "text"},
			{Type: "localFile"},
			{Type: "localImage"},
		},
		ConfigOptions:   options,
		SpecialCatalogs: special,
		Actions: []proxysdk.CatalogActionDescriptor{
			{ID: "sidechat.create", Supported: true},
			{ID: "session.fork", Supported: true},
			{ID: "session.fork.atTurn", Supported: true},
		},
		SlashCommands: slashCommands,
	}
	res.CatalogRevision = stableHashID("catalog", map[string]any{
		"input":           res.Input,
		"configOptions":   res.ConfigOptions,
		"specialCatalogs": res.SpecialCatalogs,
		"actions":         res.Actions,
		"slashCommands":   res.SlashCommands,
	}, 20)
	return res
}

func stableHashID(prefix string, v any, hexLen int) string {
	raw, _ := proxysdk.MarshalCompactJSON(v)
	sum := sha256.Sum256(raw)
	h := hex.EncodeToString(sum[:])
	if hexLen > 0 && hexLen < len(h) {
		h = h[:hexLen]
	}
	return fmt.Sprintf("%s-%s", prefix, h)
}
