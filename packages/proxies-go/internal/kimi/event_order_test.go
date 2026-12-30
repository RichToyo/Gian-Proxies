package kimi

import (
	"os"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/internal/eventorder/ordertest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestEventsGoThroughTheSharedOrder(t *testing.T) {
	ordertest.Check(t, func(emit proxysdk.NotificationSink) (*proxysdk.Notifier, error) {
		p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), BinaryPath: "unused", Emit: emit})
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = p.Close() })
		return p.notifier, nil
	})
}

func TestTurnStartsBeforeItsFirstText(t *testing.T) {
	ordertest.CheckEarly(t, func(t *testing.T, emit proxysdk.NotificationSink) ordertest.Connector {
		p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), BinaryPath: makeFakeKimiWrapper(t), Env: append(os.Environ(), "KIMI_CODE_HOME="+t.TempDir()), Emit: emit})
		if err != nil {
			t.Fatal(err)
		}
		return ordertest.Connector{
			Handler: p, Close: p.Close,
			// Only with a service of the Host does a session run in the ACP lane.
			HostServices: []map[string]any{{"id": "gian", "protocol": "mcp", "transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"}}},
			Turn: func(id string) (*acp.Client, int64, string, int, bool) {
				p.acp.mu.Lock()
				defer p.acp.mu.Unlock()
				s := p.acp.sessions[id]
				if s.turn == nil {
					return s.client, s.clientGen, s.nativeSessionID, 0, false
				}
				return s.client, s.clientGen, s.nativeSessionID, len(s.turn.perms), true
			},
		}
	})
}
