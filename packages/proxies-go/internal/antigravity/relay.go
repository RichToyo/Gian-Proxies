package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	agyCallMCPTool        = "call_mcp_tool"
	relayChannelEnv       = "GIAN_ACP_CHANNEL"
	relayChannelKeyEnv    = "GIAN_ACP_CHANNEL_KEY"
	relayMaxFrameBytes    = 1 * 1024 * 1024 // 1 MiB request cap
	relayMaxReplyBytes    = 4 * 1024 * 1024 // 4 MiB reply cap
	relayMaxProofBytes    = 64
	relayMaxInflight      = 16
	relayMaxConns         = 4
	maxSafeUnixSocketPath = 92
	relayHTTPTimeout      = 70 * time.Second
)

var (
	relayTargetURLRe  = regexp.MustCompile(`^http://(127\.0\.0\.1|\[::1\]):([1-9]\d{0,4})/internal/mcp$`)
	relayBearerRe     = regexp.MustCompile(`^Bearer gian_mcp_v1\.[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}\.[A-Za-z0-9_-]{43}$`)
	relayServerNameRe = regexp.MustCompile(`^gian(?:_[1-9][0-9]{0,5})?$`)
	relayToolIdentRe  = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	stdioToolFullRe   = regexp.MustCompile(`^stdio_[0-9a-fA-F]{6,32}_([a-zA-Z0-9_-]+?)_[0-9a-fA-F]{6,32}$`)
	stdioToolPrefixRe = regexp.MustCompile(`^stdio_[0-9a-fA-F]{6,32}_([a-zA-Z0-9_-]+)$`)
)

// compactRelayToolAlias returns a deterministic, collision-resistant alias for
// origName such that len("mcp_"+cacheName+"_"+alias) <= 64. Short standard Gian
// tools keep their exact "mcp_<serverName>_<origName>" format; long Host-bridged
// stdio_<serverhash>_<label>_<hash> tools preserve their readable <label> segment
// with an 8-hex digest suffix instead of degrading to an opaque hash.
func compactRelayToolAlias(serverName, cacheName, origName string) string {
	alias := "mcp_" + serverName + "_" + origName
	if len("mcp_"+cacheName+"_"+alias) <= 64 {
		return alias
	}
	maxAlias := 64 - len("mcp_"+cacheName+"_")
	if maxAlias < 16 {
		maxAlias = 16
	}
	sum := sha256.Sum256([]byte(origName))
	hashSuffix := hex.EncodeToString(sum[:])[:8]

	prefix := "gian_"
	label := origName
	if strings.HasPrefix(origName, "stdio_") {
		prefix = "stdio_"
		if m := stdioToolFullRe.FindStringSubmatch(origName); len(m) == 2 {
			label = m[1]
		} else if m := stdioToolPrefixRe.FindStringSubmatch(origName); len(m) == 2 {
			label = m[1]
		} else {
			label = strings.TrimPrefix(origName, "stdio_")
		}
	}

	budget := maxAlias - len(prefix) - 1 - len(hashSuffix)
	if budget <= 0 {
		return prefix + hashSuffix
	}
	if len(label) > budget {
		label = label[:budget]
	}
	label = strings.Trim(label, "_-")
	if label == "" {
		return prefix + hashSuffix
	}
	return prefix + label + "_" + hashSuffix
}

// RelayToolPolicy authorizes a `tools/call` against an active session.
// Receives request context, exact native conversation ID, original Host tool
// name, and raw arguments (matching TS a6d3a11:stdio-relay.ts:218-224).
type RelayToolPolicy func(ctx context.Context, nativeConversationID, toolName string, arguments any) bool

// StdioMCPRelay bridges a local Unix domain socket stdio MCP helper
// (`antigravity-proxy --gian-mcp-stdio`) to the Host's loopback streamable-HTTP
// `/internal/mcp` endpoint without exposing the Host bearer token to agy.
// Matches a6d3a11:packages/proxies/antigravity-proxy/src/core/stdio-relay.ts.
type StdioMCPRelay struct {
	serverName string
	cacheName  string
	url        string
	authHeader string
	sockDir    string
	sockPath   string
	proof      string
	listener   net.Listener
	httpClient *http.Client
	policy     RelayToolPolicy

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	branches    map[*StdioMCPRelay]struct{}
	branchSeq   int
	listedTools map[string]bool
	aliases     map[string]string
	closed      bool
}

func validateRelayDescriptor(serverName string, services []proxysdk.HostServiceDescriptor) (string, string, error) {
	if len(services) != 1 {
		return "", "", proxysdk.ErrConfigValueInvalid("Unsupported stdio relay descriptor.")
	}
	svc := services[0]
	if svc.ID != "gian" || svc.Protocol != "mcp" || svc.Transport.Type != "streamable-http" {
		return "", "", proxysdk.ErrConfigValueInvalid("Unsupported stdio relay descriptor.")
	}
	if serverName == "" {
		serverName = "gian"
	}
	if !relayServerNameRe.MatchString(serverName) {
		return "", "", proxysdk.ErrConfigValueInvalid("Invalid stdio relay server name.")
	}
	m := relayTargetURLRe.FindStringSubmatch(svc.Transport.URL)
	if len(m) != 3 {
		return "", "", proxysdk.ErrConfigValueInvalid("Stdio relay requires loopback /internal/mcp destination.")
	}
	port, err := strconv.Atoi(m[2])
	if err != nil || port <= 0 || port > 65535 {
		return "", "", proxysdk.ErrConfigValueInvalid("Invalid stdio relay loopback port.")
	}
	if len(svc.Transport.Headers) != 1 {
		return "", "", proxysdk.ErrConfigValueInvalid("Stdio relay requires exactly one Authorization header.")
	}
	var authVal string
	for k, v := range svc.Transport.Headers {
		if !strings.EqualFold(k, "authorization") || !relayBearerRe.MatchString(v) {
			return "", "", proxysdk.ErrConfigValueInvalid("Stdio relay requires a valid Gian MCP Bearer token.")
		}
		authVal = v
	}
	return svc.Transport.URL, authVal, nil
}

func newRelayHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		// Never follow HTTP redirects: loopback /internal/mcp must answer directly.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             nil,
		},
	}
}

func relaySocketBaseDir() string {
	base := os.TempDir()
	// Avoid macOS 104-byte sockaddr_un.sun_path overflow when $TMPDIR is long.
	if runtime.GOOS == "darwin" || len(filepath.Join(base, "gian-acp-0000000000", "channel")) > maxSafeUnixSocketPath {
		if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
			return "/tmp"
		}
	}
	return base
}

// NewStdioMCPRelay starts a strict Unix-socket relay for the single admitted
// loopback Gian MCP descriptor.
func NewStdioMCPRelay(serverName string, services []proxysdk.HostServiceDescriptor, policy RelayToolPolicy) (*StdioMCPRelay, error) {
	if serverName == "" {
		serverName = "gian"
	}
	targetURL, authVal, err := validateRelayDescriptor(serverName, services)
	if err != nil {
		return nil, err
	}

	sockDir, err := os.MkdirTemp(relaySocketBaseDir(), "gian-acp-")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(sockDir, 0o700)
	sockPath := filepath.Join(sockDir, "channel")

	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, err
	}
	proof := base64.RawURLEncoding.EncodeToString(keyBytes)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return nil, err
	}
	_ = os.Chmod(sockPath, 0o600)

	cacheName := serverName
	if policy != nil {
		randSuffix := make([]byte, 8)
		_, _ = rand.Read(randSuffix)
		cacheName = "gian_" + hex.EncodeToString(randSuffix)
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &StdioMCPRelay{
		serverName:  serverName,
		cacheName:   cacheName,
		url:         targetURL,
		authHeader:  authVal,
		sockDir:     sockDir,
		sockPath:    sockPath,
		proof:       proof,
		listener:    ln,
		policy:      policy,
		ctx:         ctx,
		cancel:      cancel,
		conns:       make(map[net.Conn]struct{}),
		branches:    make(map[*StdioMCPRelay]struct{}),
		listedTools: make(map[string]bool),
		aliases:     make(map[string]string),
		httpClient:  newRelayHTTPClient(relayHTTPTimeout),
	}
	go r.acceptLoop()
	return r, nil
}

func (r *StdioMCPRelay) nextBranchServerNameLocked() string {
	for {
		r.branchSeq++
		cand := fmt.Sprintf("gian_%d", r.branchSeq+1)
		if cand != r.serverName {
			return cand
		}
	}
}

// Branch creates a revocable child relay sharing the same validated loopback
// Host endpoint and bearer token, bound to its own Side Chat policy. Closing
// the parent relay also closes all branched child relays.
func (r *StdioMCPRelay) Branch(policy RelayToolPolicy) (*StdioMCPRelay, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, proxysdk.ErrRuntimeUnavailable("Parent MCP relay is closed.", false)
	}
	if r.policy != nil && policy == nil {
		r.mu.Unlock()
		return nil, proxysdk.ErrConfigValueInvalid("A private scoped MCP relay branch requires its own policy.")
	}
	serverName := "gian"
	if policy == nil {
		serverName = r.nextBranchServerNameLocked()
	}
	svc := []proxysdk.HostServiceDescriptor{{
		ID:       "gian",
		Protocol: "mcp",
		Transport: proxysdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     r.url,
			Headers: map[string]string{"Authorization": r.authHeader},
		},
	}}
	r.mu.Unlock()

	child, err := NewStdioMCPRelay(serverName, svc, policy)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = child.Close()
		return nil, proxysdk.ErrRuntimeUnavailable("Parent MCP relay is closed.", false)
	}
	r.branches[child] = struct{}{}
	r.mu.Unlock()
	return child, nil
}

// ACPServerDescriptor returns the ACP stdio MCP server entry pointing to selfExe.
func (r *StdioMCPRelay) ACPServerDescriptor(selfExe string) map[string]any {
	name := r.cacheName
	if name == "" {
		name = r.serverName
	}
	return map[string]any{
		"name":    name,
		"command": selfExe,
		"args":    []string{"--gian-mcp-stdio"},
		"env": []map[string]any{
			{"name": relayChannelEnv, "value": r.sockPath},
			{"name": relayChannelKeyEnv, "value": r.proof},
		},
	}
}

// ListsTool reports whether the Host's latest tools/list advertised fullName (`mcp_<server>_<tool>`).
func (r *StdioMCPRelay) ListsTool(fullName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	return r.listedTools[fullName]
}

// asksAboutRelayTool reports whether agy's question is about a tool that this relay lists.
// Older agy names the tool itself. agy 1.6 asks about its own `call_mcp_tool` and names
// server and tool in the input (recorded from 1.6.4); there the server has to be this
// relay's, because an outside server can give its tool any name.
func asksAboutRelayTool(call map[string]any, r *StdioMCPRelay) bool {
	meta, _ := call["_meta"].(map[string]any)
	name, _ := meta[agyToolNameMetaKey].(string)
	title, _ := call["title"].(string)
	kind, _ := call["kind"].(string)
	if name == agyCallMCPTool {
		input, _ := call["rawInput"].(map[string]any)
		server, _ := input["ServerName"].(string)
		tool, _ := input["ToolName"].(string)
		return server != "" && server == r.cacheName && kind == "execute" && title == "MCP Tool "+tool && r.ListsTool(tool)
	}
	return name != "" && kind == "other" && title == "Run "+name && r.ListsTool(name)
}

// Close cancels in-flight HTTP requests, forcibly closes ALL already-accepted
// client connections, closes the listener, and removes the socket directory.
func (r *StdioMCPRelay) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	conns := make([]net.Conn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.conns = make(map[net.Conn]struct{})
	branches := make([]*StdioMCPRelay, 0, len(r.branches))
	for b := range r.branches {
		branches = append(branches, b)
	}
	r.branches = make(map[*StdioMCPRelay]struct{})
	r.mu.Unlock()

	r.cancel()
	for _, b := range branches {
		_ = b.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	_ = r.listener.Close()
	return os.RemoveAll(r.sockDir)
}

func (r *StdioMCPRelay) acceptLoop() {
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			return
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			_ = conn.Close()
			return
		}
		if len(r.conns) >= relayMaxConns {
			r.mu.Unlock()
			_ = conn.Close()
			continue
		}
		r.conns[conn] = struct{}{}
		r.mu.Unlock()
		go r.handleConn(conn)
	}
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			// The payload budget excludes LF and an optional preceding CR.
			if len(buf)+len(frag) > maxBytes+2 {
				return nil, errors.New("frame exceeds maximum size")
			}
			buf = append(buf, frag...)
		}
		if err == nil {
			line := buf[:len(buf)-1]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) > maxBytes {
				return nil, errors.New("frame exceeds maximum size")
			}
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return nil, err
	}
}

func (r *StdioMCPRelay) handleConn(conn net.Conn) {
	defer func() {
		r.mu.Lock()
		delete(r.conns, conn)
		r.mu.Unlock()
		_ = conn.Close()
	}()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	br := bufio.NewReaderSize(conn, 64*1024)
	authLine, err := readBoundedLine(br, relayMaxProofBytes)
	if err != nil || subtle.ConstantTimeCompare(authLine, []byte(r.proof)) != 1 {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var writeMu sync.Mutex
	sem := make(chan struct{}, relayMaxInflight)
	sendLine := func(data []byte) {
		writeMu.Lock()
		_, _ = conn.Write(data)
		writeMu.Unlock()
	}

	for {
		line, err := readBoundedLine(br, relayMaxFrameBytes)
		if err != nil {
			return
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var reqObj struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(trimmed, &reqObj); err != nil || reqObj.JSONRPC != "2.0" || reqObj.Method == "" {
			continue
		}
		hasID := len(reqObj.ID) > 0 && string(reqObj.ID) != "null"

		select {
		case sem <- struct{}{}:
		case <-r.ctx.Done():
			return
		}
		rawCopy := append([]byte(nil), trimmed...)
		idCopy := append(json.RawMessage(nil), reqObj.ID...)
		method := reqObj.Method
		paramsCopy := append(json.RawMessage(nil), reqObj.Params...)

		go func() {
			defer func() { <-sem }()
			reply, ferr := r.dispatchRPC(rawCopy, method, idCopy, hasID, paramsCopy)
			if ferr != nil {
				if hasID {
					var parsedID any
					_ = json.Unmarshal(idCopy, &parsedID)
					errFrame, _ := proxysdk.MarshalCompactJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      parsedID,
						"error":   map[string]any{"code": -32001, "message": "Local Gian MCP request failed."},
					})
					sendLine(append(errFrame, '\n'))
				}
				return
			}
			if len(reply) > 0 {
				sendLine(append(reply, '\n'))
			}
		}()
	}
}

func (r *StdioMCPRelay) dispatchRPC(raw []byte, method string, rawID json.RawMessage, hasID bool, rawParams json.RawMessage) ([]byte, error) {
	forwardBody := raw
	isFreshList := false
	if method == "tools/list" {
		isFreshList = true
		if len(rawParams) > 0 && string(rawParams) != "null" {
			var lp map[string]any
			if json.Unmarshal(rawParams, &lp) == nil {
				if cur, exists := lp["cursor"]; exists && cur != nil {
					isFreshList = false
				}
			}
		}
	}

	replyLimit := relayMaxReplyBytes
	if r.policy != nil {
		switch method {
		case "initialize", "notifications/initialized", "tools/list", "ping":
			// allowed control/discovery methods
		case "tools/call":
			if !hasID {
				return nil, errors.New("tools/call requires id")
			}
			var callParams struct {
				Name      string         `json:"name"`
				Arguments any            `json:"arguments"`
				Meta      map[string]any `json:"_meta"`
			}
			if err := json.Unmarshal(rawParams, &callParams); err != nil || callParams.Name == "" {
				return nil, errors.New("invalid tools/call params")
			}
			// R2-P0-1: Require exact advertised tool alias AND exact non-empty native conversation ID!
			r.mu.Lock()
			origTool, knownAlias := r.aliases[callParams.Name]
			r.mu.Unlock()
			if !knownAlias || origTool == "" {
				return nil, errors.New("Gian tool call not admitted: unlisted tool alias")
			}
			nativeConv, ok := callParams.Meta["antigravity.google/conversation_id"].(string)
			if !ok || nativeConv == "" {
				return nil, errors.New("Gian tool call not admitted: missing native conversation id")
			}
			if !r.policy(r.ctx, nativeConv, origTool, callParams.Arguments) || r.ctx.Err() != nil {
				return nil, errors.New("Gian tool call not admitted by active session policy")
			}
			// Window screenshots can exceed the normal text reply cap.
			target := origTool
			if origTool == "gian_pa_call" || origTool == "gian_call" {
				args, _ := callParams.Arguments.(map[string]any)
				target, _ = args["method"].(string)
			}
			if strings.HasPrefix(target, "cua_") {
				replyLimit = 17 << 20
			}
			// Reconstruct clean admitted JSON-RPC request matching TS stdio-relay.ts:221-222.
			var parsedID any
			_ = json.Unmarshal(rawID, &parsedID)
			rebuilt, err := proxysdk.MarshalCompactJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      origTool,
					"arguments": callParams.Arguments,
				},
			})
			if err != nil {
				return nil, err
			}
			forwardBody = rebuilt
		default:
			return nil, errors.New("unsupported Gian MCP method")
		}
	}

	reply, err := r.forwardHTTP(forwardBody, rawID, hasID, replyLimit)
	if err != nil {
		return nil, err
	}
	// Populate listedTools & aliases ONLY from fresh `tools/list` responses.
	if method == "tools/list" && len(reply) > 0 {
		reply = r.rememberListedTools(reply, isFreshList)
	}
	return reply, nil
}

func (r *StdioMCPRelay) forwardHTTP(body []byte, rawID json.RawMessage, hasID bool, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", r.authHeader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Host refused MCP request (status %d)", resp.StatusCode)
	}
	if !hasID {
		return nil, nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "application/json") {
		return nil, errors.New("Host MCP reply is not application/json")
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("Host MCP reply exceeded %d MiB limit", limit>>20)
	}

	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.JSONRPC != "2.0" {
		return nil, errors.New("Invalid Host MCP JSON-RPC reply")
	}
	if normalizeACPID(envelope.ID) != normalizeACPID(rawID) {
		return nil, errors.New("Mismatched Host MCP JSON-RPC reply id")
	}
	if len(envelope.Result) == 0 && len(envelope.Error) == 0 {
		return nil, errors.New("Host MCP reply missing result/error")
	}
	return bytes.TrimSpace(data), nil
}

func (r *StdioMCPRelay) rememberListedTools(reply []byte, fresh bool) []byte {
	var doc map[string]any
	if err := json.Unmarshal(reply, &doc); err != nil {
		return reply
	}
	resObj, _ := doc["result"].(map[string]any)
	if resObj == nil {
		return reply
	}
	toolsArr, ok := resObj["tools"].([]any)
	if !ok {
		return reply
	}

	r.mu.Lock()
	if fresh {
		r.listedTools = make(map[string]bool, len(toolsArr))
		r.aliases = make(map[string]string, len(toolsArr))
	}
	for _, rawTool := range toolsArr {
		tm, _ := rawTool.(map[string]any)
		if tm == nil {
			continue
		}
		origName, ok := tm["name"].(string)
		if !ok || origName == "" || len(origName) > 128 {
			continue
		}
		alias := "mcp_" + r.serverName + "_" + origName
		if r.policy != nil && relayToolIdentRe.MatchString(origName) && len("mcp_"+r.cacheName+"_"+alias) > 64 {
			alias = compactRelayToolAlias(r.serverName, r.cacheName, origName)
		}
		r.listedTools[alias] = true
		if r.policy != nil {
			if r.cacheName != "" && r.cacheName != r.serverName {
				r.listedTools["mcp_"+r.cacheName+"_"+alias] = true
			}
			r.aliases[alias] = origName
			tm["name"] = alias
		}
	}
	r.mu.Unlock()

	if r.policy != nil {
		if rewritten, err := proxysdk.MarshalCompactJSON(doc); err == nil {
			return rewritten
		}
	}
	return reply
}

// RunStdioHelper implements `--gian-mcp-stdio`, connecting stdin/stdout to the
// proxy's authenticated Unix domain socket channel.
func RunStdioHelper() error {
	sockPath := os.Getenv(relayChannelEnv)
	proof := os.Getenv(relayChannelKeyEnv)
	if sockPath == "" || proof == "" {
		return errors.New("missing Gian MCP relay channel environment")
	}
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		return fmt.Errorf("connect relay socket: %w", err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, proof+"\n"); err != nil {
		return err
	}

	errCh := make(chan error, 2)
	go func() {
		_, e := io.Copy(conn, os.Stdin)
		errCh <- e
	}()
	go func() {
		_, e := io.Copy(os.Stdout, conn)
		errCh <- e
	}()
	<-errCh
	return nil
}
