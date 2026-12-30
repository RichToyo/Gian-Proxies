// Package ordertest shows for one connector that its events go through package eventorder.
package ordertest

import (
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// Check sends three events of one stream the way the connector does. The second is too long for
// a line. Only the event order stops the stream there; without it all three would go out.
func Check(t *testing.T, connect func(emit proxysdk.NotificationSink) (*proxysdk.Notifier, error)) {
	t.Helper()
	var got []int
	notifier, err := connect(func(_ string, params any) {
		got = append(got, params.(proxysdk.SessionNotificationParams).Sequence)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"running", strings.Repeat("x", proxysdk.MaxNDJSONLineBytes), "idle"} {
		notifier.SessionUpdated(proxysdk.SessionScope{SessionID: "s", StreamID: "st"}, proxysdk.SessionUpdatedData{State: state})
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("events %v went out, want only the first", got)
	}
}
