package antigravity

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestQuotaOversizedComposedLabel(t *testing.T) {
	name := strings.Repeat("x", 128)
	payload := fmt.Sprintf(`{"status":"SUCCESS","usage":{},"command":{"name":"usage","data":{"groups":[{"name":%q,"buckets":[{"name":%q,"remaining_fraction":0.5}]}]}}}`, name, name)
	if _, err := NormalizeCLIQuota(payload); err == nil {
		t.Fatal("accepted composed label over 256 characters")
	}
}

func TestQuotaLastWaiterDetachesCanceledFlight(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	q := NewCLIQuotaReader(bin, func(string) string { return home })
	q.osUserHome = home
	// Hold completion open to model a helper still draining after cancellation.
	helper, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &quotaFlight{done: make(chan struct{}), cancel: cancel}
	q.inflight = f
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	q.Read(ctx)
	if helper.Err() == nil || q.inflight == f {
		t.Fatal("a retry can join a canceled quota flight")
	}
}
