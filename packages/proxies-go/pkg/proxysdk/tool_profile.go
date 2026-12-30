package proxysdk

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Full is normalized to the zero value so existing fingerprints and wire
// snapshots do not change when callers opt into the default explicitly.
type ToolProfile string

const (
	Full                  ToolProfile = "full"
	HostOnly              ToolProfile = "host_only"
	CapSessionToolProfile             = "session.toolProfile"
	Strict                            = "strict"
	BestEffort                        = "best_effort"
)

func WithToolProfile(caps map[string]int, tier string, residual ...string) map[string]int {
	caps[CapSessionToolProfile] = 1
	caps[CapSessionToolProfile+".host_only."+tier] = 1
	for _, name := range residual {
		caps[CapSessionToolProfile+".host_only.residual."+name] = 1
	}
	return caps
}

func ParseToolProfile(params map[string]any) (ToolProfile, error) {
	v, present := params["toolProfile"]
	if !present || v == string(Full) {
		return "", nil
	}
	if v != string(HostOnly) {
		return "", &WireRequestError{Code: CodeInvalidParams, Message: "toolProfile must be full or host_only."}
	}
	if params["nativeSession"] != nil {
		return "", &WireRequestError{Code: CodeInvalidParams, Message: "host_only requires a fresh session."}
	}
	return HostOnly, nil
}

func DecodeSessionCreate(raw json.RawMessage, params *SessionCreateParams) error {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || json.Unmarshal(raw, params) != nil {
		return &WireRequestError{Code: CodeInvalidParams, Message: "Invalid session.create params or toolProfile."}
	}
	profile, err := ParseToolProfile(obj)
	if err != nil {
		return err
	}
	if profile == HostOnly && params.NativeSession != nil {
		return &WireRequestError{Code: CodeInvalidParams, Message: "host_only requires a fresh session."}
	}
	params.ToolProfile = profile
	return nil
}

var toolIdentifier = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Match one unambiguous MCP namespace. Never accept a substring of a command,
// a nested server name or a description appended to an otherwise valid name.
func HostMCPName(name, server string) bool {
	prefix := "mcp__" + server + "__"
	suffix, ok := strings.CutPrefix(name, prefix)
	return ok && toolIdentifier.MatchString(server) && !strings.Contains(server, "__") && toolIdentifier.MatchString(suffix) && !strings.Contains(suffix, "__")
}

// Only a structured, provider-supplied MCP identity is authoritative.
// Never match a title, description, command text or user-controlled arguments.
func HostMCPCall(call map[string]any, server string) bool {
	if kind := call["kind"]; kind != "other" && kind != "mcp" {
		return false
	}
	meta, _ := call["_meta"].(map[string]any)
	name, _ := meta["toolName"].(string)
	if meta["mcpServerName"] != nil {
		return server != "" && meta["mcpServerName"] == server && toolIdentifier.MatchString(name)
	}
	return HostMCPName(name, server)
}
