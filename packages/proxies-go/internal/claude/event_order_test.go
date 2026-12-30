package claude

import (
	"testing"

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
