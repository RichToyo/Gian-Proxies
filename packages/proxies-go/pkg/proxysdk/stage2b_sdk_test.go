package proxysdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSDKP21_LeakedDescendantFailsClosedOnExitZero verifies SDK-P2-1:
// an exit-0 command that leaks a surviving descendant past the 100ms grace
// window is reaped and fails closed with ReapFailed=true.
func TestSDKP21_LeakedDescendantFailsClosedOnExitZero(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process-group test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Spawn a background descendant that sleeps 5s while parent exits 0 immediately.
	_, err := RunBoundedCommand(ctx, "/bin/sh", []string{"-c", "sleep 5 </dev/null >/dev/null 2>&1 & exit 0"}, "", nil, 5*time.Second, 64*1024)
	var bErr *BoundedCommandError
	if !errors.As(err, &bErr) || !bErr.ReapFailed {
		t.Fatalf("expected ReapFailed BoundedCommandError on leaked descendant, got err=%v", err)
	}
}

// TestSDKP23_ShutdownDrainsConcurrentHandlersBeforeCancel verifies SDK-P2-3:
// shutdown stops reading new frames and lets in-flight concurrent handlers finish
// before cancelling runCtx.
type drainCheckHandler struct {
	mu          sync.Mutex
	inFlight    chan struct{}
	releaseWork chan struct{}
	ctxErrSeen  error
}

func (h *drainCheckHandler) Dispatch(ctx context.Context, req WireRequest, respond RespondFunc) error {
	switch req.Method {
	case "test.slow":
		close(h.inFlight)
		<-h.releaseWork
		h.mu.Lock()
		h.ctxErrSeen = ctx.Err()
		h.mu.Unlock()
		respond(map[string]bool{"ok": true}, nil)
	case MethodShutdown:
		respond(map[string]bool{"ok": true}, nil)
	default:
		respond(nil, &WireRequestError{Code: CodeMethodNotFound, Message: "not found"})
	}
	return nil
}

func (h *drainCheckHandler) Close() error { return nil }

func TestSDKP23_ShutdownDrainsConcurrentHandlersBeforeCancel(t *testing.T) {
	inR, inW := io.Pipe()
	var outBuf bytes.Buffer
	var errBuf bytes.Buffer

	h := &drainCheckHandler{
		inFlight:    make(chan struct{}),
		releaseWork: make(chan struct{}),
	}

	done := make(chan int, 1)
	go func() {
		done <- RunServer(context.Background(), ServerOptions{
			Tag:              "test-drain",
			Input:            inR,
			Output:           &outBuf,
			Stderr:           &errBuf,
			PipelinedMethods: map[string]bool{"test.slow": true},
			OvertakeMethods:  map[string]bool{MethodShutdown: true},
			CreateHandler: func(_, _ NotificationSink) (Handler, error) {
				return h, nil
			},
		})
	}()

	writeReq := func(id, method string) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{}})
		_, _ = inW.Write(append(b, '\n'))
	}

	writeReq("1", "test.slow")
	<-h.inFlight
	writeReq("2", MethodShutdown)

	// Give shutdown time to respond and enter scheduler.drain().
	time.Sleep(80 * time.Millisecond)
	close(h.releaseWork)
	_ = inW.Close()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("expected exit code 0, got %d (stderr=%s)", code, errBuf.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not finish after shutdown drain")
	}

	h.mu.Lock()
	ctxErr := h.ctxErrSeen
	h.mu.Unlock()
	if ctxErr != nil {
		t.Fatalf("expected in-flight handler context to remain uncancelled during shutdown drain, got %v", ctxErr)
	}
}

// TestSDKP24_RedactionEdgeCases verifies SDK-P2-4:
// nested braces in resumeRef, short Bearer/Basic tokens in shell commands, and RedactCredentialArgs.
func TestSDKP24_RedactionEdgeCases(t *testing.T) {
	// Nested braces inside resumeRef fragment.
	frag := `prefix resumeRef: {"id": {"nested": "top-secret-value"}, "extra": 1} suffix`
	got := RedactSensitiveText(frag)
	if strings.Contains(got, "top-secret-value") {
		t.Fatalf("expected nested resumeRef secret redacted, got %q", got)
	}
	if !strings.Contains(got, `{"id":"[REDACTED]"}`) || !strings.Contains(got, "suffix") {
		t.Fatalf("unexpected nested resumeRef output: %q", got)
	}

	// Short Bearer / Basic tokens (<8 chars) in shell commands.
	cmd := `curl -H "Authorization: Bearer abc" -H "Authorization: Basic xyz" https://example.com`
	redactedCmd := RedactShellCommandText(cmd)
	if strings.Contains(redactedCmd, "Bearer abc") || strings.Contains(redactedCmd, "Basic xyz") {
		t.Fatalf("expected short Bearer/Basic tokens redacted in shell command, got %q", redactedCmd)
	}

	// RedactCredentialArgs.
	args := []string{"--token", "tok123", "--api-key=secret456", "MY_PASSWORD=pw", "--verbose", "plain"}
	redArgs := RedactCredentialArgs(args)
	want := []string{"--token", RedactedPlaceholder, "--api-key=" + RedactedPlaceholder, "MY_PASSWORD=" + RedactedPlaceholder, "--verbose", "plain"}
	if len(redArgs) != len(want) {
		t.Fatalf("RedactCredentialArgs len mismatch: got %v want %v", redArgs, want)
	}
	for i := range want {
		if redArgs[i] != want[i] {
			t.Fatalf("arg[%d]: got %q want %q", i, redArgs[i], want[i])
		}
	}
}

func TestRedactShellCommandTextFlagBoundaries(t *testing.T) {
	for _, text := range []string{
		".page-header .title", "multi-token model", "Co-Authored-By: Ada",
		"git log --author Ada", "git log --author=Ada", "-token = read()", "-token := read()",
	} {
		if got := RedactShellCommandText(text); got != text {
			t.Errorf("changed %q to %q", text, got)
		}
	}
	for command, want := range map[string]string{
		"--token abc":     "--token [REDACTED]",
		"--password=x":    "--password=[REDACTED]",
		"--api-key 'a b'": "--api-key '[REDACTED]'",
		"--auth abc":      "--auth [REDACTED]",
		"a;--token abc":   "a;--token [REDACTED]",
		"a;--token=abc":   "a;--token=[REDACTED]",
	} {
		if got := RedactShellCommandText(command); got != want {
			t.Errorf("%q: got %q, want %q", command, got, want)
		}
	}
}

func TestRedactToolText(t *testing.T) {
	const key = "ab12cd34ef"
	for _, text := range []string{
		`curl -H "X-Api-Key: ` + key + `" https://a.example/x`,
		`curl -H 'PRIVATE-TOKEN: ` + key + `' https://a.example/x`,
		`curl -H "Cookie: sid=` + key + `; x=1" https://a.example/x`,
		`sh -c "curl -H \"X-Api-Key: ` + key + `\" https://a.example"`,
		"STRIPE_API_KEY=" + key + " node x.js",
		"A=1\nDB_PASSWORD=" + key + "\nB=2",
		`{"code":0,"out":"A=1\nDB_PASSWORD=` + key + `\nB=2"}`,
		`{"out":"A=1\nDB_PASSWORD=` + key + `\nB`, // cut, so it can't be read as JSON
		"password: " + key + "\nuser: ada",
		"config:\n{\"api_key\": \"" + key + "\"}\n",
		"token ghp_" + key + "klmnopqrstuvwxyz",
		"curl https://ada:" + key + "@a.example/x?q=1",
		`curl "https://a.example/x?access_token=` + key + `&q=1"`,
	} {
		if got := RedactToolText(text); strings.Contains(got, key) || !strings.Contains(got, RedactedPlaceholder) {
			t.Errorf("%q: got %q", text, got)
		}
	}
	for _, text := range []string{
		`echo "open https://example.com/search?q=token&page=2&sort=asc#top now"`,
		`curl -H "Accept: application/json" https://example.com/a?b=1#c`,
		"interface Login { password: string; token: string | null }",
		"token: required", "max_tokens: 4096", "Refresh the token cache; the password field is required",
		"{\n  \"version\": \"1.0.0\",\n  \"name\": \"demo\"\n}\n",
	} {
		if got := RedactToolText(text); got != text {
			t.Errorf("changed %q to %q", text, got)
		}
	}
}
