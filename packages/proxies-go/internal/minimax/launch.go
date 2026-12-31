package minimax

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type object = map[string]any

const authHint = "MiniMax Code authentication required. Run mcode login --region cn or mcode login --region global (optionally --no-browser), use mcode acp login, or configure MCODE_PROVIDER_API_KEY."

type connection struct {
	client *acp.Client
	gen    int64
	info   *acp.InitializeResponse
	apiKey bool
}

func (c *connection) call(ctx context.Context, method string, params object) (json.RawMessage, error) {
	return c.client.CallOnGeneration(ctx, c.gen, method, params, 30*time.Second)
}

func (c *connection) extension(method string) bool {
	ext, _ := c.info.Meta["minimax-code/extensions"].(map[string]any)
	methods, _ := ext["methods"].([]any)
	return slices.Contains(methods, any(method))
}

func (c *connection) supportsImage() bool {
	return c != nil && c.info != nil && c.info.AgentCapabilities != nil &&
		c.info.AgentCapabilities.PromptCapabilities != nil &&
		c.info.AgentCapabilities.PromptCapabilities.Image
}

func (c *connection) supportsLoadSession() bool {
	return c != nil && c.info != nil && c.info.AgentCapabilities != nil &&
		c.info.AgentCapabilities.LoadSession
}

func (c *connection) supportsFork() bool {
	return c != nil && c.info != nil && c.info.AgentCapabilities != nil &&
		c.info.AgentCapabilities.SessionCapabilities != nil &&
		c.info.AgentCapabilities.SessionCapabilities.Fork != nil
}

func launch(ctx context.Context, path, cwd string, env func(string) string, p *Proxy) (*connection, error) {
	home := configHome(env)
	if !filepath.IsAbs(home) {
		return nil, invalid("An absolute MiniMax data directory is required.")
	}
	args := []string{"acp"}
	if raw := env("GIAN_AGENT_CUSTOM_ARGS"); raw != "" {
		var extra []string
		if json.Unmarshal([]byte(raw), &extra) != nil || len(extra) > 128 {
			return nil, invalid("Invalid MiniMax Code arguments.")
		}
		for _, arg := range extra {
			if arg == "login" || arg == "--profile" || strings.HasPrefix(arg, "--profile=") || strings.ContainsRune(arg, 0) {
				return nil, invalid("Use the agent home and login terminal to select a MiniMax profile.")
			}
		}
		args = append(args, extra...)
	}
	childEnv := sdk.EnvSlice(os.Environ(), map[string]*string{
		"MINIMAX_DATA_DIR": &home, sdk.HostBindingKeyEnv: nil, "GIAN_AGENT_CUSTOM_ARGS": nil,
	})
	// The npm launcher uses /usr/bin/env node. The managed launcher always
	// uses its adjacent ABI-matched executable, independent of this PATH.
	if node := env("GIAN_NODE_BIN"); filepath.IsAbs(node) {
		childEnv = sdk.EnvSlice(childEnv, map[string]*string{"PATH": sdk.StrPtr(filepath.Dir(node) + string(os.PathListSeparator) + env("PATH"))})
	}
	c := &connection{apiKey: slices.ContainsFunc(childEnv, func(v string) bool {
		return strings.HasPrefix(v, "MCODE_PROVIDER_API_KEY=") && v != "MCODE_PROVIDER_API_KEY="
	})}
	opts := acp.ClientOptions{BinaryPath: path, Args: args, CWD: cwd, Env: childEnv,
		ClientInfo:         acp.ClientInfo{Name: "gian-minimax-proxy", Version: PluginVersion},
		ClientCapabilities: object{"auth": object{"terminal": true}, "elicitation": object{"form": object{}}}}
	if p != nil {
		opts.OnSessionUpdate = func(n acp.SessionNotification) { p.update(c, n) }
		opts.PermissionHandler = func(r acp.PermissionRequest) acp.PermissionResponse { return p.permission(c, r) }
		opts.RequestHandler = func(method string, params json.RawMessage) (any, error) { return p.elicit(c, method, params) }
		opts.OnRuntimeStopped = func(error, string) { p.stopped(c) }
	}
	c.client = acp.NewClient(opts)
	info, err := c.client.EnsureStarted(ctx)
	if err != nil {
		c.client.Stop()
		return nil, runtimeError(err)
	}
	if info.AgentInfo == nil || info.AgentInfo.Name != "minimax-code" || info.AgentInfo.Version != runtimeVersion || info.AgentCapabilities == nil {
		c.client.Stop()
		return nil, sdk.ErrRuntimeUnavailable("Expected MiniMax Code "+runtimeVersion+" with ACP v1.", false)
	}
	c.gen, c.info = c.client.ActiveGeneration(), info
	return c, nil
}

// OAuth is completed in the terminal. For an explicitly configured API
// key the CLI alone consumes the variable; only its method ID crosses ACP.
func (c *connection) authenticate(ctx context.Context, region string) error {
	if !c.apiKey && region == "" {
		return nil
	}
	id := "minimax-code-login"
	if c.apiKey {
		id = "minimax-code-api-key"
	}
	switch region {
	case "global":
		id += "-global"
	case "", "cn":
	default:
		return sdk.ErrConfigValueInvalid("MCODE_REGION must be cn or global.")
	}
	if !slices.ContainsFunc(c.info.AuthMethods, func(m acp.AuthMethod) bool { return m.ID == id }) {
		return sdk.ErrRuntimeAuthRequired(authHint)
	}
	_, err := c.call(ctx, "authenticate", object{"methodId": id})
	if err != nil {
		return sdk.ErrRuntimeAuthRequired(authHint)
	}
	return nil
}

func isRPC(err error, code int) bool {
	var rpc *acp.RPCError
	return errors.As(err, &rpc) && rpc.Code == code
}

var providerStatus = regexp.MustCompile("(?i)\\b(401|403|429|5[0-9]{2})\\b")

func providerFailure(err error) (int, string) {
	var rpc *acp.RPCError
	message := err.Error()
	if errors.As(err, &rpc) {
		message = rpc.Message
		var info struct{ Status, StatusCode, Code int }
		_ = json.Unmarshal(rpc.Data, &info)
		for _, code := range []int{rpc.Code, info.Status, info.StatusCode, info.Code} {
			if code >= 400 && code <= 599 {
				return code, strings.ToLower(message)
			}
		}
	}
	status, _ := strconv.Atoi(providerStatus.FindString(message))
	return status, strings.ToLower(message)
}

// ACP error data and subprocess stderr can contain credentials or headers.
func runtimeError(err error) *sdk.DomainError {
	if isRPC(err, -32000) {
		return sdk.ErrRuntimeAuthRequired(authHint)
	}
	if isRPC(err, -32002) {
		return sdk.ErrNativeSessionNotFound("MiniMax Code did not find the native session.")
	}
	if isRPC(err, -32601) {
		return sdk.ErrCapabilityNotSupported("Unsupported MiniMax Code operation.")
	}
	if errors.Is(err, context.Canceled) {
		return sdk.ErrCancelled("")
	}
	var domain *sdk.DomainError
	if errors.Is(err, acp.ErrGenerationRetired) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		(errors.As(err, &domain) && domain.Code == sdk.DomainRuntimeUnavailable) {
		return sdk.ErrSessionStale("MiniMax Code connection closed. Reconnect the session.")
	}
	if err != nil {
		status, message := providerFailure(err)
		switch {
		case status == 401 || status == 403 || strings.Contains(message, "invalid api key"):
			return sdk.ErrRuntimeAuthRequired("MiniMax Code authentication failed. Check your API key or sign in again.")
		case status == 429 || strings.Contains(message, "rate limit"):
			return sdk.ErrRuntimeError("MiniMax Code provider rate limit reached. Try again later.", true)
		case status >= 500 && status <= 599:
			return sdk.ErrRuntimeError("MiniMax Code provider server error. Try again later.", true)
		case strings.Contains(message, "upstream error: terminated"), strings.Contains(message, "disconnect"), strings.Contains(message, "connection closed"), strings.Contains(message, "connection reset"), strings.Contains(message, "connection lost"), strings.Contains(message, "writer closed"):
			return sdk.ErrRuntimeError("MiniMax Code lost its connection. Try again.", true)
		}
	}
	return sdk.ErrRuntimeError("MiniMax Code ACP request failed.", false)
}
func invalid(msg string) error {
	return &sdk.WireRequestError{Code: sdk.CodeInvalidParams, Message: msg}
}
