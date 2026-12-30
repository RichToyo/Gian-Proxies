package minimax

import (
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

var serviceName = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$")
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// Keep credentials only in the attachment request, never in a catalog,
// persisted session, child arguments or diagnostic.
func mcpServers(services []sdk.HostServiceDescriptor) ([]object, error) {
	out := make([]object, 0, len(services))
	seen := map[string]bool{}
	for _, s := range services {
		t := s.Transport
		if s.Protocol != "mcp" || t.Type != "streamable-http" {
			return nil, sdk.ErrCapabilityNotSupported("MiniMax requires Streamable HTTP MCP.")
		}
		u, err := url.Parse(t.URL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || !serviceName.MatchString(s.ID) || seen[s.ID] {
			return nil, invalid("Invalid or duplicate MiniMax MCP server.")
		}
		seen[s.ID] = true
		headers := make([]object, 0, len(t.Headers))
		names := map[string]bool{}
		for _, key := range slices.Sorted(maps.Keys(t.Headers)) {
			value := t.Headers[key]
			lower := strings.ToLower(key)
			if !headerName.MatchString(key) || names[lower] || strings.ContainsAny(value, "\r\n\x00") {
				return nil, invalid("Invalid MiniMax MCP header.")
			}
			names[lower] = true
			headers = append(headers, object{"name": key, "value": value})
		}
		out = append(out, object{"type": "http", "name": s.ID, "url": t.URL, "headers": headers})
	}
	return out, nil
}
