package proxysdk

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openSidechatStore(t *testing.T, dir string) *OpaqueSidechatResumeStore {
	t.Helper()
	store, err := NewOpaqueSidechatResumeStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func sealSidechat(t *testing.T, store *OpaqueSidechatResumeStore, id string) string {
	t.Helper()
	token, err := store.Seal(SidechatResumeRecord{SidechatID: id})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestSidechatStoreHelper(t *testing.T) {
	id := os.Getenv("GIAN_TEST_SIDECHAT_ID")
	if id == "" {
		t.Skip("subprocess only")
	}
	wait := func() {
		fmt.Println("ready")
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	closeChat := os.Getenv("GIAN_TEST_SIDECHAT_ACTION") == "close"
	if !closeChat {
		wait()
	}
	store := openSidechatStore(t, os.Getenv("GIAN_TEST_SIDECHAT_DIR"))
	token := sealSidechat(t, store, id)
	if closeChat {
		// Both processes must have loaded the same snapshot before either writes.
		wait()
		if err := store.MarkClosed(token, id, id == "a"); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println(token)
}

func runSidechatPair(t *testing.T, dir, action string) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type worker struct {
		cmd *exec.Cmd
		in  io.WriteCloser
		out *bufio.Scanner
	}
	workers := map[string]worker{}
	for _, id := range []string{"a", "b"} {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSidechatStoreHelper$")
		cmd.Env = append(os.Environ(), "GIAN_TEST_SIDECHAT_ID="+id, "GIAN_TEST_SIDECHAT_DIR="+dir,
			"GIAN_TEST_SIDECHAT_ACTION="+action, "GORACE=atexit_sleep_ms=0")
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Wait()
			}
		})
		scanner := bufio.NewScanner(out)
		if !scanner.Scan() || scanner.Text() != "ready" {
			t.Fatalf("worker %s did not reach barrier: %s (%v)", id, scanner.Text(), scanner.Err())
		}
		workers[id] = worker{cmd, in, scanner}
	}
	for _, w := range workers {
		if _, err := w.in.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	tokens := map[string]string{}
	for id, w := range workers {
		for w.out.Scan() {
			if strings.HasPrefix(w.out.Text(), "v1.") {
				tokens[id] = w.out.Text()
			} else {
				t.Log(w.out.Text())
			}
		}
		if err := w.cmd.Wait(); err != nil || tokens[id] == "" || w.out.Err() != nil {
			t.Fatalf("worker %s failed: %v (stdout: %v)", id, err, w.out.Err())
		}
	}
	return tokens
}

func TestSidechatConcurrentInitialization(t *testing.T) {
	dir := t.TempDir()
	tokens := runSidechatPair(t, dir, "initialize")
	store := openSidechatStore(t, dir)
	for id, token := range tokens {
		if rec, _, err := store.Unseal(token); err != nil || rec.SidechatID != id {
			t.Errorf("worker %s used a different resume key: %v", id, err)
		}
	}
}

func TestSidechatConcurrentClose(t *testing.T) {
	dir := t.TempDir()
	reader := openSidechatStore(t, dir)
	tokens := runSidechatPair(t, dir, "close")
	for name, store := range map[string]*OpaqueSidechatResumeStore{"reopened": openSidechatStore(t, dir), "live": reader} {
		for id, token := range tokens {
			if ok, deleted, got := store.IsClosed(token); !ok || deleted != (id == "a") || got != id {
				t.Errorf("%s store lost tombstone %s: got (%v, %v, %q)", name, id, ok, deleted, got)
			}
			if _, closed, err := store.Unseal(token); !closed || err == nil {
				t.Errorf("%s store did not reject closed token %s", name, id)
			}
		}
	}
}

func TestSidechatCorruptLedger(t *testing.T) {
	for _, raw := range []string{
		`{"closed":`, `null`, `{"schemaVersion":2,"closed":{}}`, `{"schemaVersion":1,"closed":null}`,
		`{"schemaVersion":1,"closed":{"bad":null}}`,
		`{"schemaVersion":1,"closed":{"` + strings.Repeat("a", 64) + `":{"sidechatId":"a"}}}`,
	} {
		dir := t.TempDir()
		store := openSidechatStore(t, dir)
		token := sealSidechat(t, store, "a")
		path := filepath.Join(dir, "sidechat-closed.json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewOpaqueSidechatResumeStore(dir); err == nil {
			t.Errorf("opened invalid ledger %s", raw)
		}
		if _, _, err := store.Unseal(token); err == nil {
			t.Errorf("resumed with invalid ledger %s", raw)
		}
		if err := store.MarkClosed(token, "a", false); err == nil {
			t.Errorf("accepted close with invalid ledger %s", raw)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != raw {
			t.Errorf("invalid ledger %s was not preserved: %v", raw, err)
		}
	}
}

func TestSidechatDuplicateClose(t *testing.T) {
	dir := t.TempDir()
	first, second := openSidechatStore(t, dir), openSidechatStore(t, dir)
	token := sealSidechat(t, first, "a")
	if err := first.MarkClosed(token, "a", true); err != nil {
		t.Fatal(err)
	}
	if err := second.MarkClosed(token, "a", false); err != nil {
		t.Fatal(err)
	}
	if err := second.MarkClosed(token, "b", false); err == nil {
		t.Fatal("accepted conflicting Side Chat identity")
	}
	if ok, deleted, id := openSidechatStore(t, dir).IsClosed(token); !ok || !deleted || id != "a" {
		t.Fatal("duplicate close downgraded the original tombstone")
	}
}
