package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	hostGreetingTries    = 2
	hostGreetingTimeout  = 5 * time.Second
	hostGreetingMaxBytes = 256 * 1024
	// The first words of Gian's greeting for everyone but a bot, which gets its own text.
	hostGreetingGeneral = "Gian Tool MCP Server."
	// Gian tells only those who may use it about this tool. A bot's Worker never may.
	hostGreetingSchedules = "schedule.create"
)

// hostWantsNoQuestions reports whether nobody would see a question of this session: it
// belongs to a bot or to one of its Workers. Gian gives its tools to every session, so
// their presence says nothing. Gian's tool server greets each kind of session in its own
// way, and every Gian app that takes this connector does (the Host's
// TestGreetingTellsSessionKinds keeps it so). Only the greeting of an ordinary session
// gives the choice to the user. Every other greeting means "never ask", because a question
// in a bot's session would block it for good. Without an answer the session doesn't start:
// both guesses would be wrong for somebody.
func (p *Proxy) hostWantsNoQuestions(ctx context.Context, params proxysdk.SessionCreateParams) (bool, error) {
	if params.ToolProfile == proxysdk.HostOnly {
		return false, nil
	}
	var gian []proxysdk.HostServiceDescriptor
	for _, svc := range params.HostServices {
		if svc.ID == "gian" {
			gian = append(gian, svc)
		}
	}
	if len(gian) == 0 {
		return false, nil
	}
	p.mu.Lock()
	canRelay := !p.nativeHttpAllowedLocked() && p.canRelayLocked()
	p.mu.Unlock()
	if !canRelay {
		// Not an agy that can have Gian's tools: prepareMCPServers refuses it, and a
		// standalone ACP server has no launch options.
		return true, nil
	}
	url, auth, err := validateRelayDescriptor("", gian)
	if err != nil {
		return false, err
	}
	for try := 1; ; try++ {
		greeting, err := askHostGreeting(ctx, url, auth)
		if err == nil {
			return !isOrdinaryGreeting(greeting), nil
		}
		if try == hostGreetingTries || ctx.Err() != nil {
			return false, proxysdk.ErrRuntimeUnavailable("Gian's tools didn't answer, so Antigravity wasn't started. Try again.", true)
		}
	}
}

func isOrdinaryGreeting(greeting string) bool {
	return strings.HasPrefix(greeting, hostGreetingGeneral) && strings.Contains(greeting, hostGreetingSchedules)
}

// askHostGreeting sends one MCP `initialize` and returns the server's instructions.
func askHostGreeting(ctx context.Context, url, auth string) (string, error) {
	body := []byte(`{"jsonrpc":"2.0","id":"greeting","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"antigravity-proxy","version":"1"}}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := newRelayHTTPClient(hostGreetingTimeout).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	var reply struct {
		Result *struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, hostGreetingMaxBytes)).Decode(&reply); err != nil {
		return "", err
	}
	if reply.Result == nil {
		return "", fmt.Errorf("no result")
	}
	return reply.Result.Instructions, nil
}
