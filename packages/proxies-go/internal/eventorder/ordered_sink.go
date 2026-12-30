package eventorder

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// maxOrderedPendingGap bounds out-of-order notifications retained behind a
	// missing sequence so a lost producer cannot grow memory unboundedly.
	maxOrderedPendingGap = 1024

	// MaxContentFrameJSONBytes bounds each content block's JSON-encoded payload
	// well below proxysdk.MaxNDJSONLineBytes (16 MiB) so no content.delta or
	// content.completed frame can exceed the wire limit and create a seq gap.
	MaxContentFrameJSONBytes = 12 * 1024 * 1024

	maxWireIDBytes                 = 512
	MaxWireLabelBytes              = 4096
	MaxWireDescBytes               = 16384
	MaxWireDiffBytes               = 2 * 1024 * 1024
	MaxPlanPayloadJSONBytes        = 512 * 1024
	MaxInteractionPayloadJSONBytes = 1024 * 1024
)

type queuedNotification struct {
	method string
	params any
}

// OrderedStreamSink serializes per-stream notification publication strictly by
// allocated Sequence number (1, 2, 3, ...), rejects late/duplicate sequences,
// bounds pending gaps, fails closed on oversized frames without skipping a
// sequence, recovers flushing state cleanly on destination panics, supports
// WaitPublished / WaitDrained barriers, and handles reentrant Delete without
// deadlocking.
type OrderedStreamSink struct {
	dest           proxysdk.NotificationSink
	mu             sync.Mutex
	cond           *sync.Cond
	nextSeq        map[string]int
	deliveredSeq   map[string]int
	maxAcceptedSeq map[string]int
	pending        map[string]map[int]queuedNotification
	flushing       map[string]bool
	broken         map[string]bool
	deletePending  map[string]bool
}

func NewOrderedStreamSink(dest proxysdk.NotificationSink) *OrderedStreamSink {
	o := &OrderedStreamSink{
		dest:           dest,
		nextSeq:        make(map[string]int),
		deliveredSeq:   make(map[string]int),
		maxAcceptedSeq: make(map[string]int),
		pending:        make(map[string]map[int]queuedNotification),
		flushing:       make(map[string]bool),
		broken:         make(map[string]bool),
		deletePending:  make(map[string]bool),
	}
	o.cond = sync.NewCond(&o.mu)
	return o
}

func (o *OrderedStreamSink) Emit(method string, params any) {
	if o == nil || o.dest == nil {
		return
	}
	var streamID string
	var seq int
	switch p := params.(type) {
	case proxysdk.SessionNotificationParams:
		streamID = p.StreamID
		seq = p.Sequence
	case proxysdk.TurnNotificationParams:
		streamID = p.StreamID
		seq = p.Sequence
	default:
		o.dest(method, params)
		return
	}
	if streamID == "" || seq <= 0 {
		o.dest(method, params)
		return
	}

	o.mu.Lock()
	if o.broken[streamID] || o.deletePending[streamID] {
		o.mu.Unlock()
		return
	}
	if o.nextSeq[streamID] == 0 {
		o.nextSeq[streamID] = 1
	}
	// P2-2: Reject late / duplicate sequence numbers instead of re-emitting.
	if seq < o.nextSeq[streamID] {
		o.mu.Unlock()
		return
	}
	pend := o.pending[streamID]
	if pend != nil {
		if _, dup := pend[seq]; dup {
			o.mu.Unlock()
			return
		}
	}
	// P2-2: Enforce bounded pending-gap capacity; fail closed if exceeded.
	if seq > o.nextSeq[streamID] && len(pend) >= maxOrderedPendingGap {
		o.broken[streamID] = true
		delete(o.pending, streamID)
		o.cond.Broadcast()
		o.mu.Unlock()
		return
	}
	if pend == nil {
		pend = make(map[int]queuedNotification)
		o.pending[streamID] = pend
	}
	pend[seq] = queuedNotification{method: method, params: params}
	if seq > o.maxAcceptedSeq[streamID] {
		o.maxAcceptedSeq[streamID] = seq
	}
	if o.flushing[streamID] {
		o.mu.Unlock()
		return
	}
	o.flushing[streamID] = true
	o.drainLocked(streamID)
}

func (o *OrderedStreamSink) cleanupStreamLocked(streamID string) {
	delete(o.nextSeq, streamID)
	delete(o.deliveredSeq, streamID)
	delete(o.maxAcceptedSeq, streamID)
	delete(o.pending, streamID)
	delete(o.flushing, streamID)
	delete(o.broken, streamID)
	delete(o.deletePending, streamID)
}

// notificationExceedsFrameLimit validates the complete serialized JSON-RPC
// notification envelope including its terminating '\n' against
// proxysdk.MaxNDJSONLineBytes for every notification type (R12-P1-1).
func notificationExceedsFrameLimit(method string, params any) bool {
	raw, err := proxysdk.MarshalCompactJSON(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{
		JSONRPC: proxysdk.JSONRPCVersion,
		Method:  method,
		Params:  params,
	})
	return err != nil || len(raw)+1 > proxysdk.MaxNDJSONLineBytes
}

func (o *OrderedStreamSink) drainLocked(streamID string) {
	inDest := false
	inFlightSeq := 0
	defer func() {
		if r := recover(); r != nil {
			if inDest {
				o.mu.Lock()
			}
			// R12-P2-1: Never record a panicked delivery as delivered; fail the
			// stream closed (or clean up if Delete was called reentrantly), drop
			// queued items so no later sequence can skip past the failed frame,
			// and wake all WaitPublished / WaitDrained waiters.
			if o.deletePending[streamID] {
				o.cleanupStreamLocked(streamID)
			} else {
				o.broken[streamID] = true
				delete(o.pending, streamID)
				o.flushing[streamID] = false
			}
			o.cond.Broadcast()
			o.mu.Unlock()
			panic(r)
		}
	}()
	for {
		if o.deletePending[streamID] {
			o.cleanupStreamLocked(streamID)
			o.cond.Broadcast()
			o.mu.Unlock()
			return
		}
		if o.broken[streamID] {
			delete(o.pending, streamID)
			o.flushing[streamID] = false
			o.cond.Broadcast()
			o.mu.Unlock()
			return
		}
		next := o.nextSeq[streamID]
		q, ok := o.pending[streamID][next]
		if !ok {
			o.flushing[streamID] = false
			o.cond.Broadcast()
			o.mu.Unlock()
			return
		}
		// R11-P1-1: Never advance nextSeq past a notification that would be rejected
		// by the NDJSON frame writer; fail closed on the stream instead.
		if notificationExceedsFrameLimit(q.method, q.params) {
			o.broken[streamID] = true
			delete(o.pending, streamID)
			o.flushing[streamID] = false
			o.cond.Broadcast()
			o.mu.Unlock()
			return
		}
		delete(o.pending[streamID], next)
		o.nextSeq[streamID] = next + 1
		inFlightSeq = next
		inDest = true
		o.mu.Unlock()

		o.dest(q.method, q.params)

		o.mu.Lock()
		inDest = false
		if !o.deletePending[streamID] && inFlightSeq > o.deliveredSeq[streamID] {
			o.deliveredSeq[streamID] = inFlightSeq
		}
		o.cond.Broadcast()
	}
}

// WaitPublished blocks until every notification accepted on streamID prior to
// this call has actually completed delivery to the destination callback (or the
// stream becomes broken/deleted). Callers MUST NOT hold session mutexes when
// calling WaitPublished.
func (o *OrderedStreamSink) WaitPublished(streamID string) {
	if o == nil || streamID == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	target := o.maxAcceptedSeq[streamID]
	if target <= 0 {
		return
	}
	for !o.broken[streamID] && !o.deletePending[streamID] && o.nextSeq[streamID] > 0 && o.deliveredSeq[streamID] < target {
		if !o.flushing[streamID] && len(o.pending[streamID]) == 0 {
			return
		}
		o.cond.Wait()
	}
}

// WaitDrained blocks until any active drain on streamID completes. Callers MUST
// NOT call WaitDrained reentrantly from inside the destination callback.
func (o *OrderedStreamSink) WaitDrained(streamID string) {
	if o == nil || streamID == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for o.flushing[streamID] {
		o.cond.Wait()
	}
}

// Delete retires streamID and frees all bookkeeping maps. If called reentrantly
// while streamID is actively flushing inside dest, Delete marks deferred cleanup
// and returns immediately without deadlocking; drainLocked cleans up all maps
// as soon as dest returns.
func (o *OrderedStreamSink) Delete(streamID string) {
	if o == nil || streamID == "" {
		return
	}
	o.mu.Lock()
	if o.flushing[streamID] {
		o.deletePending[streamID] = true
		delete(o.pending, streamID)
		o.cond.Broadcast()
		o.mu.Unlock()
		return
	}
	o.cleanupStreamLocked(streamID)
	o.cond.Broadcast()
	o.mu.Unlock()
}

// jsonEncodedRuneLen returns the byte count encoding/json uses for rune r of UTF-8 width w.
func jsonEncodedRuneLen(r rune, w int) int {
	switch r {
	case '"', '\\', '\n', '\r', '\t':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	}
	if r < 0x20 {
		return 6
	}
	if r == utf8.RuneError && w == 1 {
		return 3
	}
	return w
}

// JsonEncodedStringLen returns the exact JSON-encoded byte length of s (including quotes).
func JsonEncodedStringLen(s string) int {
	total := 2
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			total += jsonEncodedRuneLen(rune(b), 1)
			i++
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		total += jsonEncodedRuneLen(r, w)
		i += w
	}
	return total
}

// SplitContentForFrameBudget splits s on UTF-8 rune boundaries so every segment's
// JSON-encoded size (including quotes) fits within maxJSONBytes.
func SplitContentForFrameBudget(s string, maxJSONBytes int) []string {
	if s == "" || maxJSONBytes < 16 {
		return []string{s}
	}
	if JsonEncodedStringLen(s) <= maxJSONBytes {
		return []string{s}
	}
	var out []string
	start := 0
	acc := 2 // surrounding quotes
	for i := 0; i < len(s); {
		b := s[i]
		var r rune
		var w int
		if b < utf8.RuneSelf {
			r, w = rune(b), 1
		} else {
			r, w = utf8.DecodeRuneInString(s[i:])
		}
		n := jsonEncodedRuneLen(r, w)
		if acc+n > maxJSONBytes && i > start {
			out = append(out, s[start:i])
			start = i
			acc = 2
		}
		acc += n
		i += w
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// BoundWireString truncates s to at most maxBytes on a valid UTF-8 rune boundary.
func BoundWireString(s string, maxBytes int) string {
	return BoundWireStringJSON(s, maxBytes)
}

// BoundWireStringJSON truncates s on a valid UTF-8 rune boundary so its JSON-encoded
// string representation (including escape expansion like \u2028 = 6 bytes) fits within
// maxJSONBytes (R13-P1-1 / R13-P1-2).
func BoundWireStringJSON(s string, maxJSONBytes int) string {
	if maxJSONBytes <= 0 || JsonEncodedStringLen(s) <= maxJSONBytes {
		return s
	}
	const suffix = "...[truncated]"
	suffixJSON := len(suffix) // ASCII, no escapes
	budget := maxJSONBytes - 2
	if budget <= 0 {
		return ""
	}
	useSuffix := budget > suffixJSON
	if useSuffix {
		budget -= suffixJSON
	}
	acc := 0
	cut := 0
	for i := 0; i < len(s); {
		b := s[i]
		var r rune
		var w int
		if b < utf8.RuneSelf {
			r, w = rune(b), 1
		} else {
			r, w = utf8.DecodeRuneInString(s[i:])
		}
		n := jsonEncodedRuneLen(r, w)
		if acc+n > budget {
			break
		}
		acc += n
		i += w
		cut = i
	}
	if useSuffix {
		return s[:cut] + suffix
	}
	return s[:cut]
}

// EncodeInjectiveIDPart returns an unambiguous, length-prefixed (or tagged SHA-256
// for oversized/high-expansion IDs) encoding so tuple concatenations can never collide (R12-P1-2).
func EncodeInjectiveIDPart(s string) string {
	if len(s) > maxWireIDBytes || JsonEncodedStringLen(s) > maxWireIDBytes*2 {
		sum := sha256.Sum256([]byte(s))
		return "h:" + hex.EncodeToString(sum[:])
	}
	return fmt.Sprintf("r:%d:%s", len(s), s)
}

// EncodeDisjointWireID encodes EVERY nativeID (both short and long) into strictly
// disjoint tagged namespaces ("<prefix>:r:<len>:<raw>" vs "<prefix>:h:<sha256>")
// so no short literal can ever collide with a hashed long ID (R13-P1-3).
func EncodeDisjointWireID(prefix, nativeID string) string {
	return prefix + ":" + EncodeInjectiveIDPart(nativeID)
}

func boundWireContext(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	res := proxysdk.BoundPresentationData("interaction", m, proxysdk.MaxActivityJSONBytes)
	if out, ok := res.(map[string]any); ok {
		return out
	}
	return map[string]any{"truncated": true}
}

// BoundPlanSteps bounds each step text and enforces an aggregate serialized JSON
// byte budget across the entire step list so JSON escape expansion (e.g. \u2028)
// can never overflow the 16 MiB wire frame limit (R13-P1-1).
func BoundPlanSteps(steps []proxysdk.PlanStep, maxJSONBytes int) []proxysdk.PlanStep {
	if len(steps) == 0 {
		return steps
	}
	out := make([]proxysdk.PlanStep, 0, len(steps))
	used := 2 // "[]"
	for _, st := range steps {
		st.ID = BoundWireStringJSON(st.ID, maxWireIDBytes)
		st.Text = BoundWireStringJSON(st.Text, 8192)
		raw, err := proxysdk.MarshalCompactJSON(st)
		if err != nil {
			continue
		}
		extra := len(raw)
		if len(out) > 0 {
			extra++ // comma
		}
		if used+extra > maxJSONBytes {
			break
		}
		used += extra
		out = append(out, st)
	}
	return out
}

// BoundInteractionRequest enforces per-field JSON bounds and an aggregate serialized
// JSON byte budget on the complete InteractionRequestedData envelope WITHOUT EVER
// silently dropping decisions, actions, inputs, or choices (R13-P1-2 & R14-P1-3).
// Stage 1 progressively compacts descriptive/presentational metadata (context,
// descriptions, verbose labels) down to minimal non-empty strings while preserving
// 100% of actions, inputs, and choices. Stage 2 returns ok=false (strict fail-closed)
// if the complete set of decisions still cannot fit within maxJSONBytes.
func BoundInteractionRequest(data proxysdk.InteractionRequestedData, maxJSONBytes int) (proxysdk.InteractionRequestedData, bool) {
	if len(data.Actions) == 0 {
		return proxysdk.InteractionRequestedData{}, false
	}
	nonEmpty := func(s, fallback string) string {
		if strings.TrimSpace(s) != "" {
			return s
		}
		if strings.TrimSpace(fallback) != "" {
			return fallback
		}
		return "Option"
	}
	data.Title = nonEmpty(BoundWireStringJSON(data.Title, MaxWireLabelBytes), "Input required")
	data.Description = BoundWireStringJSON(data.Description, MaxWireDescBytes)
	for i := range data.Actions {
		data.Actions[i].Label = nonEmpty(BoundWireStringJSON(data.Actions[i].Label, MaxWireLabelBytes), data.Actions[i].ID)
	}
	for i := range data.Inputs {
		data.Inputs[i].Label = nonEmpty(BoundWireStringJSON(data.Inputs[i].Label, MaxWireLabelBytes), data.Inputs[i].ID)
		data.Inputs[i].Description = BoundWireStringJSON(data.Inputs[i].Description, MaxWireDescBytes)
		for j := range data.Inputs[i].Choices {
			data.Inputs[i].Choices[j].DisplayName = nonEmpty(BoundWireStringJSON(data.Inputs[i].Choices[j].DisplayName, MaxWireLabelBytes), data.Inputs[i].Choices[j].Value)
		}
	}
	if data.Context != nil {
		data.Context = boundWireContext(data.Context)
	}
	sizeOf := func(d proxysdk.InteractionRequestedData) int {
		raw, err := proxysdk.MarshalCompactJSON(d)
		if err != nil {
			return maxJSONBytes + 1
		}
		return len(raw)
	}
	if sizeOf(data) <= maxJSONBytes {
		return data, true
	}
	if data.Context != nil {
		data.Context = map[string]any{"truncated": true}
		if sizeOf(data) <= maxJSONBytes {
			return data, true
		}
		data.Context = nil
		if sizeOf(data) <= maxJSONBytes {
			return data, true
		}
	}
	// Stage 1a: Progressively compact optional descriptive text first.
	for _, descBudget := range []int{512, 128, 32, 0} {
		if descBudget == 0 {
			data.Description = ""
		} else {
			data.Description = BoundWireStringJSON(data.Description, descBudget)
		}
		for i := range data.Inputs {
			if descBudget == 0 {
				data.Inputs[i].Description = ""
			} else {
				data.Inputs[i].Description = BoundWireStringJSON(data.Inputs[i].Description, descBudget)
			}
		}
		if sizeOf(data) <= maxJSONBytes {
			return data, true
		}
	}
	// Stage 1b: Progressively compact presentational labels while preserving 100% of
	// decision options, questions, and choices.
	for _, labelBudget := range []int{512, 256, 128, 64, 32, 16, 8} {
		data.Title = nonEmpty(BoundWireStringJSON(data.Title, labelBudget), "Input")
		for i := range data.Actions {
			data.Actions[i].Label = nonEmpty(BoundWireStringJSON(data.Actions[i].Label, labelBudget), data.Actions[i].ID)
		}
		for i := range data.Inputs {
			data.Inputs[i].Label = nonEmpty(BoundWireStringJSON(data.Inputs[i].Label, labelBudget), data.Inputs[i].ID)
			for j := range data.Inputs[i].Choices {
				data.Inputs[i].Choices[j].DisplayName = nonEmpty(BoundWireStringJSON(data.Inputs[i].Choices[j].DisplayName, labelBudget), data.Inputs[i].Choices[j].Value)
			}
		}
		if sizeOf(data) <= maxJSONBytes {
			return data, true
		}
	}
	// Stage 1c: Minimal non-empty label floor (strictly preserves every decision ID/value).
	data.Title = "Input"
	for i := range data.Actions {
		data.Actions[i].Label = nonEmpty(data.Actions[i].ID, "Option")
	}
	for i := range data.Inputs {
		data.Inputs[i].Label = nonEmpty(data.Inputs[i].ID, "Input")
		for j := range data.Inputs[i].Choices {
			data.Inputs[i].Choices[j].DisplayName = nonEmpty(data.Inputs[i].Choices[j].Value, "Choice")
		}
	}
	if sizeOf(data) <= maxJSONBytes {
		return data, true
	}
	// Stage 2: Strict fail-closed — never emit a truncated interaction with dropped decisions.
	return proxysdk.InteractionRequestedData{}, false
}
