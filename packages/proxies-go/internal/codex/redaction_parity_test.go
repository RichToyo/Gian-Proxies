package codex

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestCodexCommandExecutionOutputAndDeltaRedaction(t *testing.T) {
	const (
		secretKey    = "sk-codex1234567890abcdef123456"
		secretBearer = "Bearer codex_secret_token_12345678"
		safeURL      = "https://pkg.go.dev/net/http?tab=doc"
	)

	// 1. Streaming outputDelta redacts both inline and cross-chunk split secrets while preserving safe output/URLs.
	var emitted []proxysdk.ActivityUpdatedData
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyActivityUpdated {
				return
			}
			raw, _ := json.Marshal(params)
			var env struct {
				Data proxysdk.ActivityUpdatedData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil {
				emitted = append(emitted, env.Data)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	w := startProcWriter(&discardWriteCloser{})
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = w
	p.client.started = true
	p.client.mu.Unlock()
	defer func() {
		p.client.mu.Lock()
		p.client.writer = nil
		p.client.started = false
		p.client.mu.Unlock()
		w.CloseWithError(errors.New("done"))
	}()
	sess := &codexSession{
		id:       "s-codex-redact",
		streamID: "stream-codex",
		threadID: "thr-redact",
		state:    "running",
		activeTurn: &activeTurn{
			turnID:         "t-1",
			sourceTurnID:   "pt-1",
			providerTurnID: "pt-1",
			runtimeGen:     1,
			startedEmitted: true,
			commandOutput:  make(map[string]string),
			activityOpen:   make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		},
	}
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess

	// Split a secret across two outputDelta chunks.
	chunk1, _ := json.Marshal(map[string]any{
		"threadId": "thr-redact",
		"turnId":   "pt-1",
		"itemId":   "cmd-stream-1",
		"command":  "curl -H 'Authorization: " + secretBearer + "' " + safeURL,
		"delta":    "fetched " + safeURL + "\nOPENAI_KEY=sk-codex123456",
	})
	chunk2, _ := json.Marshal(map[string]any{
		"threadId": "thr-redact",
		"turnId":   "pt-1",
		"itemId":   "cmd-stream-1",
		"command":  "curl -H 'Authorization: " + secretBearer + "' " + safeURL,
		"delta":    "7890abcdef123456\nstatus=200 ok\n",
	})
	p.processNotification(AppServerNotification{Gen: 1, Method: "item/commandExecution/outputDelta", Params: chunk1})
	p.processNotification(AppServerNotification{Gen: 1, Method: "item/commandExecution/outputDelta", Params: chunk2})

	if len(emitted) != 2 {
		t.Fatalf("expected 2 outputDelta activity events, got %d", len(emitted))
	}
	lastRaw, _ := proxysdk.MarshalCompactJSON(emitted[1])
	lastBlob := string(lastRaw)
	if strings.Contains(lastBlob, secretKey) || strings.Contains(lastBlob, "codex_secret_token_12345678") {
		t.Fatalf("secret leaked in Codex outputDelta event: %s", lastBlob)
	}
	if !strings.Contains(lastBlob, proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in Codex outputDelta event: %s", lastBlob)
	}
	if !strings.Contains(lastBlob, safeURL) || !strings.Contains(lastBlob, "status=200 ok") {
		t.Fatalf("expected non-secret output and URL preserved in Codex outputDelta event: %s", lastBlob)
	}

	// 2. Final commandExecution item (buildActivityFromItem) redacts command & aggregatedOutput.
	act := buildActivityFromItem("cmd-final-1", "commandExecution", "succeeded", map[string]any{
		"type":             "commandExecution",
		"command":          "curl -H 'Authorization: " + secretBearer + "' " + safeURL,
		"aggregatedOutput": "ok " + safeURL + "\nAPI_KEY=" + secretKey,
		"exitCode":         0,
	})
	rawFinal, _ := proxysdk.MarshalCompactJSON(act)
	finalBlob := string(rawFinal)
	if strings.Contains(finalBlob, secretKey) || strings.Contains(finalBlob, "codex_secret_token_12345678") {
		t.Fatalf("secret leaked in Codex final commandExecution activity: %s", finalBlob)
	}
	if !strings.Contains(finalBlob, proxysdk.RedactedPlaceholder) || !strings.Contains(finalBlob, safeURL) {
		t.Fatalf("expected redaction and preserved safe URL in Codex final commandExecution activity: %s", finalBlob)
	}
}
