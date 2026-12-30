package eventorder

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestR10_OrderedSinkHardening verifies Round 10 P2-2.
func TestR10_OrderedSinkHardening(t *testing.T) {
	t.Run("rejects_late_duplicate", func(t *testing.T) {
		var got []int
		sink := NewOrderedStreamSink(func(_ string, params any) {
			got = append(got, params.(proxysdk.SessionNotificationParams).Sequence)
		})
		for _, sq := range []int{1, 2, 1, 2, 3} {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-dup", Sequence: sq})
		}
		if !slices.Equal(got, []int{1, 2, 3}) {
			t.Fatalf("P2-2 violation: expected [1 2 3], got %v", got)
		}
		if n := len(sink.pending["st-dup"]); n != 0 {
			t.Fatalf("%d late events are kept", n)
		}
	})
	t.Run("bounds_missing_seq_gap", func(t *testing.T) {
		sink := NewOrderedStreamSink(func(string, any) {})
		for sq := 2; sq <= 5001; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-gap", Sequence: sq})
		}
		sink.mu.Lock()
		pendLen := len(sink.pending["st-gap"])
		isBroken := sink.broken["st-gap"]
		sink.mu.Unlock()
		if !isBroken || pendLen != 0 {
			t.Fatalf("P2-2 violation: expected broken=true and pending=0 behind missing seq 1, got broken=%v pending=%d", isBroken, pendLen)
		}
	})
	t.Run("recovers_after_dest_panic", func(t *testing.T) {
		var gotPanic []int
		var gotHealthy []int
		panicked := false
		sink := NewOrderedStreamSink(func(_ string, params any) {
			p := params.(proxysdk.SessionNotificationParams)
			if p.StreamID == "st-panic" {
				if p.Sequence == 1 && !panicked {
					panicked = true
					panic("simulated dest panic")
				}
				gotPanic = append(gotPanic, p.Sequence)
				return
			}
			gotHealthy = append(gotHealthy, p.Sequence)
		})
		func() {
			defer func() { _ = recover() }()
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-panic", Sequence: 1})
		}()
		for sq := 2; sq <= 1001; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-panic", Sequence: sq})
		}
		sink.mu.Lock()
		isBroken := sink.broken["st-panic"]
		isFlushing := sink.flushing["st-panic"]
		pendLen := len(sink.pending["st-panic"])
		delSeq := sink.deliveredSeq["st-panic"]
		sink.mu.Unlock()
		if !isBroken || isFlushing || pendLen != 0 || delSeq != 0 || len(gotPanic) != 0 {
			t.Fatalf("R12-P2-1 violation: panicked stream state invalid: broken=%v flushing=%v pending=%d delivered=%d gotPanic=%v",
				isBroken, isFlushing, pendLen, delSeq, gotPanic)
		}
		for sq := 1; sq <= 10; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-healthy", Sequence: sq})
		}
		if len(gotHealthy) != 10 || gotHealthy[0] != 1 || gotHealthy[9] != 10 {
			t.Fatalf("P2-2 violation: sibling stream wedged after panic: got=%v", gotHealthy)
		}
	})
}

// TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock reproduces Round 11 P2-1:
// A destination callback synchronously calling Delete on its own flushing stream MUST NOT
// deadlock on sync.Cond.Wait and MUST leave zero leaked map entries once draining finishes.
func TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock(t *testing.T) {
	var sink *OrderedStreamSink
	var got []int
	sink = NewOrderedStreamSink(func(_ string, params any) {
		sq := params.(proxysdk.SessionNotificationParams).Sequence
		got = append(got, sq)
		if sq == 1 {
			sink.Delete("st-reentrant")
		}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-reentrant", Sequence: 1})
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("R11-P2-1 violation: reentrant OrderedStreamSink.Delete deadlocked")
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("R11-P2-1 violation: expected [1], got %v", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.nextSeq) != 0 || len(sink.deliveredSeq) != 0 || len(sink.maxAcceptedSeq) != 0 ||
		len(sink.pending) != 0 || len(sink.flushing) != 0 || len(sink.broken) != 0 || len(sink.deletePending) != 0 {
		t.Fatalf("R11-P2-1 violation: leaked sink maps after reentrant Delete: nextSeq=%d delivered=%d maxAcc=%d pending=%d flushing=%d broken=%d delPend=%d",
			len(sink.nextSeq), len(sink.deliveredSeq), len(sink.maxAcceptedSeq), len(sink.pending), len(sink.flushing), len(sink.broken), len(sink.deletePending))
	}
}

// TestR12_P1_1_OrderedSinkFrameLimit reproduces Round 12 P1-1: a line of exactly 16777216 bytes,
// '\n' included, passes; one byte more fails the stream closed, for every type of event.
func TestR12_P1_1_OrderedSinkFrameLimit(t *testing.T) {
	t.Run("exact_16777216_vs_16777217_newline_accounting", func(t *testing.T) {
		makeAct := func(streamID string, seq, titleLen int) proxysdk.TurnNotificationParams {
			return proxysdk.TurnNotificationParams{
				SessionID: "s-1", StreamID: streamID, TurnID: "t-1", SourceTurnID: "t-1",
				EventID: "e-1", Sequence: seq, EmittedAt: "2026-12-13T00:00:00Z",
				Data: proxysdk.ActivityUpdatedData{
					ActivityID: "a-1", Kind: "tool", Title: strings.Repeat("x", titleLen), Status: "running",
					Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{}},
				},
			}
		}
		baseRaw, err := proxysdk.MarshalCompactJSON(struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  any    `json:"params"`
		}{JSONRPC: proxysdk.JSONRPCVersion, Method: proxysdk.NotifyActivityUpdated, Params: makeAct("st-exact", 1, 0)})
		if err != nil {
			t.Fatalf("MarshalCompactJSON: %v", err)
		}
		exactTitleLen := proxysdk.MaxNDJSONLineBytes - 1 - len(baseRaw)

		var gotOK []int
		sinkOK := NewOrderedStreamSink(func(_ string, params any) {
			gotOK = append(gotOK, params.(proxysdk.TurnNotificationParams).Sequence)
		})
		sinkOK.Emit(proxysdk.NotifyActivityUpdated, makeAct("st-exact", 1, exactTitleLen))
		sinkOK.Emit(proxysdk.NotifyActivityUpdated, makeAct("st-exact", 2, 1))
		if !slices.Equal(gotOK, []int{1, 2}) {
			t.Fatalf("R12-P1-1: exact 16777216-byte frame failed: got=%v", gotOK)
		}

		var gotOver []int
		sinkOver := NewOrderedStreamSink(func(_ string, params any) {
			switch p := params.(type) {
			case proxysdk.TurnNotificationParams:
				gotOver = append(gotOver, p.Sequence)
			case proxysdk.SessionNotificationParams:
				gotOver = append(gotOver, p.Sequence)
			}
		})
		sinkOver.Emit(proxysdk.NotifyActivityUpdated, makeAct("st-over1", 1, exactTitleLen+1))
		sinkOver.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over1", Sequence: 2})
		if len(gotOver) != 0 {
			t.Fatalf("R12-P1-1 violation: 16777217-byte frame emitted or skipped to seq 2: got=%v", gotOver)
		}
		sinkOver.mu.Lock()
		broken := sinkOver.broken["st-over1"]
		nextSeq := sinkOver.nextSeq["st-over1"]
		sinkOver.mu.Unlock()
		if !broken || nextSeq != 1 {
			t.Fatalf("R12-P1-1 violation: expected broken=true nextSeq=1, got broken=%v nextSeq=%d", broken, nextSeq)
		}
	})
}

// TestR11_P1_1_OrderedSinkFailsClosed reproduces Round 11 P1-1: an event that is too long in the
// middle of a stream stops it there, without a gap.
func TestR11_P1_1_OrderedSinkFailsClosed(t *testing.T) {
	bigPayload := strings.Repeat("k", 16*1024*1024+2)
	t.Run("ordered_sink_fails_closed_on_oversized_frame", func(t *testing.T) {
		var got []int
		sink := NewOrderedStreamSink(func(_ string, params any) {
			switch p := params.(type) {
			case proxysdk.SessionNotificationParams:
				got = append(got, p.Sequence)
			case proxysdk.TurnNotificationParams:
				got = append(got, p.Sequence)
			}
		})
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over", Sequence: 1})
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over", Sequence: 2})
		sink.Emit(proxysdk.NotifyContentDelta, proxysdk.TurnNotificationParams{
			StreamID: "st-over",
			Sequence: 3,
			Data:     proxysdk.ContentDeltaData{ContentID: "c-1", Kind: "text", Delta: bigPayload},
		})
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over", Sequence: 4})

		if !slices.Equal(got, []int{1, 2}) {
			t.Fatalf("R11-P1-1 violation: expected fail-closed [1 2] with no gap to 4, got %v", got)
		}
		sink.mu.Lock()
		isBroken := sink.broken["st-over"]
		nextSeq := sink.nextSeq["st-over"]
		sink.mu.Unlock()
		if !isBroken || nextSeq != 3 {
			t.Fatalf("R11-P1-1 violation: expected broken=true and nextSeq=3, got broken=%v nextSeq=%d", isBroken, nextSeq)
		}
	})
}

// TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished reproduces Round 12 P2-1.
func TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished(t *testing.T) {
	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var mu sync.Mutex
	var saw []int

	sink := NewOrderedStreamSink(func(_ string, params any) {
		sq := params.(proxysdk.SessionNotificationParams).Sequence
		if sq == 1 {
			close(entered1)
			<-release1
			panic("simulated dest panic on seq 1")
		}
		mu.Lock()
		saw = append(saw, sq)
		mu.Unlock()
	})

	emit1Done := make(chan struct{})
	go func() {
		defer close(emit1Done)
		defer func() { _ = recover() }()
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-p21", Sequence: 1})
	}()
	<-entered1
	sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-p21", Sequence: 2})

	waitPubDone := make(chan struct{})
	go func() {
		defer close(waitPubDone)
		sink.WaitPublished("st-p21")
	}()
	waitDrainDone := make(chan struct{})
	go func() {
		defer close(waitDrainDone)
		sink.WaitDrained("st-p21")
	}()
	time.Sleep(25 * time.Millisecond)

	close(release1)
	<-emit1Done

	select {
	case <-waitPubDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: WaitPublished stranded after recovered destination panic")
	}
	select {
	case <-waitDrainDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: WaitDrained stranded after recovered destination panic")
	}

	sink.mu.Lock()
	delSeq := sink.deliveredSeq["st-p21"]
	broken := sink.broken["st-p21"]
	flushing := sink.flushing["st-p21"]
	pendLen := len(sink.pending["st-p21"])
	sink.mu.Unlock()
	mu.Lock()
	gotSaw := append([]int(nil), saw...)
	mu.Unlock()
	if delSeq != 0 || !broken || flushing || pendLen != 0 || len(gotSaw) != 0 {
		t.Fatalf("R12-P2-1 violation: expected deliveredSeq=0 broken=true flushing=false pending=0 saw=[], got del=%d broken=%v flushing=%v pending=%d saw=%v",
			delSeq, broken, flushing, pendLen, gotSaw)
	}
}

// TestEarlyEventsWaitForTheMissingOne holds the order itself and the exact size of the buffer.
func TestEarlyEventsWaitForTheMissingOne(t *testing.T) {
	for _, tc := range []struct {
		name  string
		early int
		want  int
	}{
		{"buffer exactly full", maxOrderedPendingGap, maxOrderedPendingGap + 1},
		{"one more than fits", maxOrderedPendingGap + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []int
			sink := NewOrderedStreamSink(func(_ string, params any) {
				got = append(got, params.(proxysdk.SessionNotificationParams).Sequence)
			})
			emit := func(seq int) {
				sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st", Sequence: seq})
			}
			for seq := tc.early + 1; seq > 1; seq-- {
				emit(seq)
			}
			if len(got) != 0 {
				t.Fatalf("%d events overtook the first one", len(got))
			}
			emit(1)
			if len(got) != tc.want || !slices.IsSorted(got) {
				t.Fatalf("got %d events, want %d in order", len(got), tc.want)
			}
		})
	}
}
