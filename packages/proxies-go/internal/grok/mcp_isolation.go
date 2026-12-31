package grok

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// MCPTurnedOffURL replaces configured MCP servers so Grok never connects to them.
	MCPTurnedOffURL = "http://127.0.0.1:0/gian-mcp-turned-off"

	maxHostMCPServers = 8
	maxHostMCPNameLen = 64
	maxHostMCPURLLen  = 2048
	maxHostMCPHeaders = 16
)

var (
	hostMCPNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	tomlMCPTblRe  = regexp.MustCompile(`(?m)^\s*\[\s*mcp_servers\s*\.\s*(?:"([^"\]]+)"|([^\]\s"#]+))\s*\]\s*$`)
)

// AdmittedHostMCP holds validated Host Streamable HTTP MCP servers for Grok ACP.
type AdmittedHostMCP struct {
	Servers []map[string]any
	Names   []string
}

// AdmitHostStreamableHTTP validates hostServices for Grok's 3-layer MCP boundary.
func AdmitHostStreamableHTTP(services []proxysdk.HostServiceDescriptor) (*AdmittedHostMCP, error) {
	if len(services) == 0 {
		return nil, nil
	}
	if len(services) > maxHostMCPServers {
		return nil, &proxysdk.WireRequestError{
			Code:    proxysdk.CodeInvalidParams,
			Message: fmt.Sprintf("Host MCP injection is limited to %d servers per session.", maxHostMCPServers),
		}
	}
	seen := make(map[string]bool)
	servers := make([]map[string]any, 0, len(services))
	names := make([]string, 0, len(services))
	for _, svc := range services {
		if svc.ID == "" || svc.Protocol != "mcp" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "Each Host MCP service requires id and protocol \"mcp\"."}
		}
		if svc.Transport.Type != "streamable-http" {
			return nil, &proxysdk.WireRequestError{
				Code:    proxysdk.CodeInvalidParams,
				Message: fmt.Sprintf("Host MCP service %s: only transport type \"streamable-http\" is supported.", svc.ID),
			}
		}
		if !hostMCPNameRe.MatchString(svc.ID) || len(svc.ID) > maxHostMCPNameLen {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host MCP service id %q is invalid.", svc.ID)}
		}
		if seen[svc.ID] {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host MCP service id %q was sent twice.", svc.ID)}
		}
		u, err := url.Parse(svc.Transport.URL)
		if err != nil || len(svc.Transport.URL) > maxHostMCPURLLen || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host MCP service %s: transport.url must be an absolute http(s) URL.", svc.ID)}
		}
		if len(svc.Transport.Headers) > maxHostMCPHeaders {
			return nil, &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: fmt.Sprintf("Host MCP service %s: at most %d headers are allowed.", svc.ID, maxHostMCPHeaders)}
		}
		hdrs := make([]map[string]string, 0, len(svc.Transport.Headers))
		for k, v := range svc.Transport.Headers {
			hdrs = append(hdrs, map[string]string{"name": k, "value": v})
		}
		seen[svc.ID] = true
		names = append(names, svc.ID)
		servers = append(servers, map[string]any{
			"type":    "http",
			"name":    svc.ID,
			"url":     svc.Transport.URL,
			"headers": hdrs,
		})
	}
	return &AdmittedHostMCP{Servers: servers, Names: names}, nil
}

// MCPNamesToTurnOff returns deduplicated non-admitted MCP server names.
func MCPNamesToTurnOff(sources [][]string, admitted *AdmittedHostMCP) []string {
	approved := make(map[string]bool)
	if admitted != nil {
		for _, n := range admitted.Names {
			approved[n] = true
		}
	}
	var out []string
	seen := make(map[string]bool)
	for _, src := range sources {
		for _, name := range src {
			if name == "" || approved[name] || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// TurnedOffMCPServers produces client-side shadow server entries pointing to port 0.
func TurnedOffMCPServers(names []string) []map[string]any {
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]any{
			"type":    "http",
			"name":    n,
			"url":     MCPTurnedOffURL,
			"headers": []any{},
		})
	}
	return out
}

// ScanDiskConfiguredMCPServers enumerates MCP server names from Grok and vendor config files.
func ScanDiskConfiguredMCPServers(cwd string, getenv func(string) string) []string {
	gHome := ResolveGrokHome(getenv)
	uHome := userHomeDir(getenv)
	type src struct {
		path string
		toml bool
	}
	sources := []src{
		{path: filepath.Join(gHome, "config.toml"), toml: true},
		{path: filepath.Join(gHome, "mcp.json")},
		{path: filepath.Join(uHome, ".claude.json")},
	}
	if cwd != "" {
		sources = append(sources,
			src{path: filepath.Join(cwd, ".mcp.json")},
			src{path: filepath.Join(cwd, ".claude.json")},
		)
	}
	seen := make(map[string]bool)
	var names []string
	for _, s := range sources {
		data, st := customscan.ReadBoundedNoSymlink(s.path, 4*1024*1024)
		if st != customscan.FileOK {
			continue
		}
		var found []string
		if s.toml {
			for _, m := range tomlMCPTblRe.FindAllStringSubmatch(string(data), -1) {
				n := strings.TrimSpace(m[1])
				if n == "" {
					n = strings.TrimSpace(m[2])
				}
				if n != "" {
					found = append(found, n)
				}
			}
		} else {
			var root map[string]any
			if json.Unmarshal(data, &root) == nil {
				m, _ := root["mcpServers"].(map[string]any)
				if m == nil {
					m, _ = root["servers"].(map[string]any)
				}
				for k := range m {
					if k != "" {
						found = append(found, k)
					}
				}
			}
		}
		for _, n := range found {
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	return names
}

// hostOnlyDisallowedBuiltinTools lists Grok built-in tools removed in strict
// host_only sessions alongside `--tools __gian_host_only_none__`.
const hostOnlyDisallowedBuiltinTools = "run_terminal_cmd,run_terminal_command,write_file,write,search_replace,edit_file,delete_file,read_file,list_dir,grep,glob,find_files,web_search,web_fetch,spawn_subagent,kill_command_or_subagent,wait_commands_or_subagents,enter_plan_mode,exit_plan_mode,ask_user_question,Shell,Await,Execute,StrReplace,EditNotebook,Delete,Agent"

// BuildSpawnArgs builds defense-in-depth `--deny` and `--disallowed-tools` flags
// for `grok agent --no-leader stdio`. When restrictUserMCP is true (Host MCP
// boundary sessions, host_only sessions, sidechats, and auxiliary clients),
// non-admitted disk/user MCP servers are denied. Standard interactive sessions
// without Host MCP injection omit `--deny MCPTool(*)` so user and project MCP
// servers configured in Grok remain usable.
func BuildSpawnArgs(admitted *AdmittedHostMCP, diskNames []string, restrictUserMCP bool) []string {
	return BuildSpawnArgsWithProfile(admitted, diskNames, restrictUserMCP, false)
}

// BuildSpawnArgsWithProfile extends BuildSpawnArgs with strict host_only
// built-in tool removal (`--tools`, `--disallowed-tools`, `--no-subagents`,
// `--disable-web-search`, `--no-plan`, `--no-memory`) while keeping admitted
// Host MCP servers usable and preserving standard sessions untouched.
func BuildSpawnArgsWithProfile(admitted *AdmittedHostMCP, diskNames []string, restrictUserMCP bool, hostOnly bool) []string {
	var args []string
	if hostOnly {
		args = append(args,
			"--tools", "__gian_host_only_none__",
			"--disallowed-tools", hostOnlyDisallowedBuiltinTools,
			"--no-subagents",
			"--disable-web-search",
			"--no-plan",
			"--no-memory",
		)
	}
	if restrictUserMCP {
		if admitted == nil || len(admitted.Servers) == 0 {
			args = append(args, "--deny", "MCPTool(*)", "--disallowed-tools", "search_tool,use_tool")
		} else {
			for _, name := range diskNames {
				if !slices.Contains(admitted.Names, name) {
					args = append(args, "--deny", fmt.Sprintf("MCPTool(%s__*)", name))
				}
			}
		}
	}
	args = append(args, "agent", "--no-leader", "stdio")
	return args
}

// ListedMCPServer models one entry returned by `_x.ai/mcp/list`.
type ListedMCPServer struct {
	Name         string
	Type         string
	URL          string
	SourceLabel  string
	Executable   bool
	Initializing bool
	ToolCount    int
}

// MCPListReading holds the parsed `_x.ai/mcp/list` snapshot including resolution state.
type MCPListReading struct {
	Resolved     *bool
	Initializing bool
	Servers      []ListedMCPServer
}

// ParseMCPListPayload unwraps and parses `_x.ai/mcp/list` matching TS mcp-isolation.ts.
func ParseMCPListPayload(raw json.RawMessage) (MCPListReading, error) {
	bodyRaw, err := UnwrapExtMethodResult("x.ai/mcp/list", raw)
	if err != nil {
		return MCPListReading{}, err
	}
	var body struct {
		SessionMCPResolved  *bool `json:"sessionMcpResolved"`
		SessionMCPResolved2 *bool `json:"session_mcp_resolved"`
		Servers             []struct {
			Name        string `json:"name"`
			Type        string `json:"type"`
			URL         string `json:"url"`
			SourceLabel string `json:"sourceLabel"`
			SourceLbl2  string `json:"source_label"`
			Config      *struct {
				Type    string `json:"type"`
				URL     string `json:"url"`
				Command string `json:"command"`
			} `json:"config"`
			Session *struct {
				Enabled *bool  `json:"enabled"`
				Status  string `json:"status"`
				Tools   []any  `json:"tools"`
			} `json:"session"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(bodyRaw, &body); err != nil || body.Servers == nil {
		return MCPListReading{}, errors.New("x.ai/mcp/list did not return a server catalog.")
	}
	resolved := body.SessionMCPResolved
	if resolved == nil {
		resolved = body.SessionMCPResolved2
	}
	initializing := false
	out := make([]ListedMCPServer, 0, len(body.Servers))
	for _, s := range body.Servers {
		enabled := true
		status := ""
		toolCount := 0
		if s.Session != nil {
			if s.Session.Enabled != nil && !*s.Session.Enabled {
				enabled = false
			}
			status = s.Session.Status
			toolCount = len(s.Session.Tools)
		}
		if status == "initializing" {
			initializing = true
		}
		srcLabel := s.SourceLabel
		if srcLabel == "" {
			srcLabel = s.SourceLbl2
		}
		srvType := s.Type
		srvURL := s.URL
		if s.Config != nil {
			if srvType == "" {
				srvType = s.Config.Type
			}
			if srvURL == "" {
				srvURL = s.Config.URL
			}
			if srvType == "" && s.Config.Command != "" {
				srvType = "stdio"
			}
		}
		out = append(out, ListedMCPServer{
			Name:         s.Name,
			Type:         srvType,
			URL:          srvURL,
			SourceLabel:  srcLabel,
			Executable:   enabled && s.Name != "",
			Initializing: status == "initializing",
			ToolCount:    toolCount,
		})
	}
	return MCPListReading{
		Resolved:     resolved,
		Initializing: initializing,
		Servers:      out,
	}, nil
}

// VerifyMCPBoundary fails closed if resolution is incomplete, any server is still
// initializing, any admitted server is missing or plugin-backed, any turned-off
// server still offers tools, or any unapproved/unshadowed server is executable.
// Real Grok CLI (1.0.98-1.0.112) lists client-provided HTTP servers as
// type "stdio" with an empty command and retains configured type/url for
// shadowed names, so type and url are not compared on admitted servers.
func VerifyMCPBoundary(reading MCPListReading, admitted *AdmittedHostMCP, turnedOff ...string) error {
	if admitted == nil || len(admitted.Names) == 0 {
		return nil
	}
	if reading.Resolved != nil && !*reading.Resolved {
		return proxysdk.ErrRuntimeError("Grok MCP catalog did not finish resolving session MCP servers.", true)
	}
	if reading.Initializing {
		return proxysdk.ErrRuntimeError("Grok MCP catalog still has initializing servers after timeout.", true)
	}
	approved := make(map[string]bool, len(admitted.Names))
	for _, name := range admitted.Names {
		if name != "" {
			approved[name] = true
		}
	}
	off := make(map[string]bool, len(turnedOff))
	for _, name := range turnedOff {
		if name != "" {
			off[name] = true
		}
	}
	for _, srv := range reading.Servers {
		if !srv.Executable || srv.Initializing {
			continue
		}
		if approved[srv.Name] {
			if strings.HasPrefix(srv.SourceLabel, "plugin:") {
				return proxysdk.ErrRuntimeError(fmt.Sprintf("MCP server %q is provided by a plugin, not the admitted Host server.", srv.Name), false)
			}
			continue
		}
		if off[srv.Name] {
			if srv.ToolCount > 0 {
				return proxysdk.ErrRuntimeError(fmt.Sprintf("MCP server %q still offers tools after Gian turned it off for this session.", srv.Name), false)
			}
			continue
		}
		return proxysdk.ErrRuntimeError(fmt.Sprintf("MCP server %q is executable and was not admitted by the Host.", srv.Name), false)
	}
	for _, name := range admitted.Names {
		found := false
		for _, srv := range reading.Servers {
			if srv.Name == name && srv.Executable && !srv.Initializing {
				found = true
				break
			}
		}
		if !found {
			return proxysdk.ErrRuntimeError(fmt.Sprintf("Admitted Host MCP server %q is not executable in the Grok catalog.", name), true)
		}
	}
	return nil
}

// ToWireExtMethod adds the ACP `_` prefix for `x.ai/*` custom methods.
func ToWireExtMethod(method string) string {
	if strings.HasPrefix(method, "_") {
		return method
	}
	if strings.HasPrefix(method, "x.ai/") {
		return "_" + method
	}
	return method
}

// FromWireExtMethod strips a single leading `_` from `_x.ai/*`.
func FromWireExtMethod(method string) string {
	if strings.HasPrefix(method, "_x.ai/") {
		return method[1:]
	}
	return method
}

// UnwrapExtMethodResult unwraps `{result, error?}` envelopes from Grok extension RPCs.
func UnwrapExtMethodResult(method string, raw json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return raw, nil
	}
	for k := range m {
		if k != "result" && k != "error" {
			return raw, nil
		}
	}
	if errRaw, hasErr := m["error"]; hasErr && string(errRaw) != "null" && len(errRaw) > 0 {
		msg := "Grok extension call failed."
		var s string
		if json.Unmarshal(errRaw, &s) == nil && s != "" {
			msg = s
		} else {
			var obj struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(errRaw, &obj) == nil && obj.Message != "" {
				msg = obj.Message
			}
		}
		return nil, proxysdk.ErrRuntimeError(fmt.Sprintf("%s: %s", method, msg), false)
	}
	resRaw, hasRes := m["result"]
	if !hasRes {
		return nil, proxysdk.ErrRuntimeError(fmt.Sprintf("%s: missing result", method), false)
	}
	return resRaw, nil
}
