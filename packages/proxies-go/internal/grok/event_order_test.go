package grok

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
		p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), BinaryPath: makeFakeGrokWrapper(t, ""), Env: append(os.Environ(), "GROK_HOME="+t.TempDir()), Emit: emit})
		if err != nil {
			t.Fatal(err)
		}
		return ordertest.Connector{Handler: p, Close: p.Close, Turn: func(id string) (*acp.Client, int64, string, int, bool) {
			p.mu.Lock()
			defer p.mu.Unlock()
			s := p.sessions[id]
			if s.activeTurn == nil {
				return s.client, s.clientGen, s.nativeSessionID, 0, false
			}
			return s.client, s.clientGen, s.nativeSessionID, len(s.activeTurn.interactions), true
		}}
	})
}
