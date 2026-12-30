//go:build darwin || linux

package cmd_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/zcode"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type proxy struct{ name, cli, id, scope string }

var proxies = []proxy{
	{"antigravity-proxy", "agy", "io.gian.antigravity", "shared"},
	{"cc-proxy", "claude", "claude", "session"},
	{"codex-proxy", "codex", "codex", "shared"},
	{"dsh-proxy", "dsh", "ai.deepseek.harness", "shared"},
	{"grok-proxy", "grok", "grok", "session"},
	{"kimi-proxy", "kimi", "kimi", "shared"},
	{"zcode-proxy", "zcode", "com.zhipu.zcode", "shared"},
	{"minimax-proxy", "mcode", "io.minimax.code", "session"},
	{"pi-proxy", "pi", "works.earendil.pi", "session"},
}

var binDir string

func TestArtifactProxyCoverage(t *testing.T) {
	// Use the builder's discovery rules rather than duplicating them in Go.
	cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", `
		import { proxyDefinitions } from './scripts/build-proxy-artifacts.mjs';
		console.log(JSON.stringify(proxyDefinitions.map(p => p.goBinaryName)));
	`)
	cmd.Dir = "../../.."
	cmd.Stderr = os.Stderr
	raw, err := cmd.Output()
	check(t, err)
	var binaries []string
	check(t, json.Unmarshal(raw, &binaries))
	covered := make(map[string]bool)
	for _, pr := range proxies {
		covered[pr.name] = true
	}
	for _, name := range binaries {
		if !covered[name] {
			t.Errorf("artifact %s has no compiled conformance tests", name)
		}
		delete(covered, name)
	}
	for name := range covered {
		t.Errorf("non-artifact %s must be tested separately", name)
	}
}

func TestMain(m *testing.M) {
	// TestMain has no testing.T; share one temporary build across all -count runs.
	var err error
	binDir, err = os.MkdirTemp("", "proxy-binaries-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(binDir)
	args := []string{"build", "-o", binDir}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "-race" && setting.Value == "true" {
				args = append(args, "-race")
			}
		}
	}
	args = append(args, "./testdata/cli", "../internal/cmd/pack-ustar")
	for _, pr := range proxies {
		args = append(args, "./"+pr.name)
	}
	cmd := exec.Command("go", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		panic(err)
	}
	m.Run()
}

type obj = map[string]any
type frame struct {
	JSONRPC string
	ID      string
	Method  string
	Params  sdk.TurnNotificationParams
	Result  obj
	Error   *sdk.JSONRPCErrorObject
}
type client struct {
	*testing.T
	proxy
	dir          string
	cmd          *exec.Cmd
	in           io.WriteCloser
	stderr       bytes.Buffer
	done         chan struct{}
	drained      chan struct{}
	frames       chan frame
	pending      []frame
	err, readErr error
	seq          int
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func command(t *testing.T, dir, name string, args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, name), args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=" + dir, "GORACE=atexit_sleep_ms=0"}
	return cmd
}

func launch(t *testing.T, pr proxy, bootstrap bool) *client {
	t.Helper()
	dir := t.TempDir()
	stub := filepath.Join(dir, pr.cli)
	script := fmt.Sprintf("#!/bin/sh\nexec '%s/cli' '%s' %s \"$@\"\n", strings.ReplaceAll(binDir, "'", "'\\''"), strings.ReplaceAll(dir, "'", "'\\''"), pr.cli)
	check(t, os.WriteFile(stub, []byte(script), 0700))
	cmd := command(t, dir, pr.name)
	entry := stub
	if pr.cli == "zcode" {
		// The fake Node executable still receives a complete pinned CLI layout.
		root := filepath.Join(dir, "runtime")
		entry = filepath.Join(root, zcode.CertifiedSource.EntryRelativePath)
		check(t, os.MkdirAll(filepath.Join(filepath.Dir(entry), "provider"), 0700))
		check(t, os.WriteFile(entry, []byte("// fixture"), 0600))
		check(t, os.WriteFile(filepath.Join(filepath.Dir(entry), "provider/zcode-builtin.json"), []byte("{}"), 0600))
		source, err := os.ReadFile("../../proxies/zcode-proxy/src/runtime/source.json")
		check(t, err)
		check(t, os.WriteFile(filepath.Join(root, "zcode/gian-source.json"), source, 0600))
		integration, err := json.Marshal(obj{
			"schemaVersion":              zcode.CertifiedSource.IntegrationVersion,
			"upstreamEntrypointSha256":   zcode.CertifiedSource.ProtocolEntrypointSHA256,
			"integratedEntrypointSha256": strings.Repeat("1", 64), "catalogProjectionSha256": strings.Repeat("2", 64),
		})
		check(t, err)
		check(t, os.WriteFile(filepath.Join(root, "zcode/gian-integration.json"), integration, 0600))
	}
	cmd.Env = append(cmd.Env, "GIAN_RUNTIME_BIN="+entry, "GIAN_NODE_BIN="+stub, "GIAN_DSH_HOST_ENTRY="+stub, "GIAN_PLUGIN_DATA_DIR="+dir)
	if bootstrap {
		cmd.Env = append(cmd.Env, "GIAN_RUNTIME_BOOTSTRAP=1")
	}
	c := &client{T: t, proxy: pr, dir: dir, cmd: cmd, done: make(chan struct{}), drained: make(chan struct{}), frames: make(chan frame, 128)}
	cmd.Stderr = &c.stderr
	in, err := cmd.StdinPipe()
	check(t, err)
	c.in = in
	r, w, err := os.Pipe()
	check(t, err)
	cmd.Stdout = w
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	go func() {
		defer close(c.drained)
		defer close(c.frames)
		scanner := bufio.NewScanner(r)
		scanner.Buffer(nil, sdk.MaxNDJSONLineBytes)
		for scanner.Scan() {
			var f frame
			if err := json.Unmarshal(scanner.Bytes(), &f); err != nil || f.JSONRPC != "2.0" {
				c.readErr = fmt.Errorf("invalid response %q: %v", scanner.Bytes(), err)
				return
			}
			select {
			case c.frames <- f:
			case <-t.Context().Done():
				return
			}
		}
		c.readErr = scanner.Err()
	}()
	go func() { c.err = cmd.Wait(); close(c.done) }()
	t.Cleanup(func() {
		select {
		case <-c.done:
		default:
			in.Close()
			select {
			case <-c.done:
			case <-time.After(3 * time.Second):
				cmd.Process.Kill()
				<-c.done
			}
		}
		for _, tr := range c.trees() {
			if tr.group == tr.pid && tr.pid > 1 && alive(-tr.group) {
				syscall.Kill(-tr.group, syscall.SIGKILL)
				t.Errorf("leaked group %+v", tr)
			}
		}
		r.Close()
		<-c.drained
		if c.readErr != nil {
			t.Error(c.readErr)
		}
		if t.Failed() {
			t.Logf("exit: %v, stderr: %s", c.err, c.stderr.String())
		}
	})
	res := c.call("initialize", obj{"protocol": obj{"name": "gian.proxy", "versions": []string{"2.3", "2.2"}}, "host": obj{"name": "conformance", "version": "0.8.4"}})
	version := "2.3"
	if bootstrap {
		version = "2.2"
	}
	plugin := res["plugin"].(obj)
	pluginVersion, _ := plugin["version"].(string)
	protocol := res["protocol"].(obj)
	if plugin["id"] != pr.id || pluginVersion == "" || protocol["name"] != "gian.proxy" || protocol["version"] != version || res["process"].(obj)["scope"] != pr.scope {
		t.Fatalf("unexpected handshake: %v", res)
	}
	return c
}

type tree struct{ pid, child, group int }

func (c *client) trees() []tree {
	files, err := filepath.Glob(filepath.Join(c.dir, "tree-*"))
	check(c.T, err)
	var trees []tree
	for _, file := range files {
		data, err := os.ReadFile(file)
		check(c.T, err)
		var tr tree
		_, err = fmt.Sscan(string(data), &tr.pid, &tr.child, &tr.group)
		check(c.T, err)
		trees = append(trees, tr)
	}
	return trees
}

func alive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
func (c *client) exit(sig os.Signal) {
	c.Helper()
	deadline := time.Now().Add(3 * time.Second)
	if sig == nil {
		check(c.T, c.in.Close())
	} else {
		check(c.T, c.cmd.Process.Signal(sig))
	}
	select {
	case <-c.done:
		check(c.T, c.err)
	case <-time.After(time.Until(deadline)):
		c.Fatal("proxy exit timeout")
	}
	select {
	case <-c.drained:
	case <-time.After(time.Until(deadline)):
		c.Fatal("stdout still open")
	}
	for _, tr := range c.trees() {
		if tr.group != tr.pid {
			c.Fatalf("runtime is not a group leader: %+v", tr)
		}
		for alive(tr.pid) || alive(tr.child) || alive(-tr.group) {
			if time.Now().After(deadline) {
				c.Fatalf("runtime tree survived: %+v", tr)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func (c *client) write(line string) {
	c.Helper()
	_, err := io.WriteString(c.in, line+"\n")
	check(c.T, err)
}

func (c *client) send(method string, p obj) string {
	c.Helper()
	c.seq++
	id := fmt.Sprint(c.seq)
	b, err := json.Marshal(obj{"jsonrpc": "2.0", "id": id, "method": method, "params": p})
	check(c.T, err)
	c.write(string(b))
	return id
}

func (c *client) wait(label string, match func(frame) bool) frame {
	c.Helper()
	for i, f := range c.pending {
		if match(f) {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			return f
		}
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-c.frames:
			if !ok {
				c.Fatalf("unexpected EOF waiting for %s, pending: %+v", label, c.pending)
			}
			if match(f) {
				return f
			}
			if f.Method == "turn.failed" || f.Error != nil {
				c.Fatalf("unexpected frame: %+v, error: %+v", f, f.Error)
			}
			c.pending = append(c.pending, f)
		case <-timeout:
			c.Fatalf("timeout waiting for %s, pending: %+v", label, c.pending)
		}
	}
}

func (c *client) response(id string, code int) obj {
	c.Helper()
	f := c.wait("response "+id, func(f frame) bool { return f.Method == "" && f.ID == id })
	if code != 0 {
		if f.Error == nil || f.Error.Code != code || f.Error.Message == "" || f.Result != nil {
			c.Fatalf("expected %d, got %+v", code, f)
		}
	} else if f.Error != nil || f.Result == nil {
		c.Fatalf("request %s failed: %+v", id, f.Error)
	}
	return f.Result
}

func (c *client) call(method string, p obj) obj {
	c.Helper()
	return c.response(c.send(method, p), 0)
}

func (c *client) create(sid string) obj {
	c.Helper()
	p := obj{"sessionId": sid, "workspace": obj{"cwd": c.dir, "roots": []string{c.dir}}, "config": obj{}}
	if c.cli == "kimi" {
		// Select the stdio ACP lane. The fake runtime never connects to this URL.
		p["hostServices"] = []obj{{"id": "gian", "protocol": "mcp", "transport": obj{"type": "streamable-http", "url": "http://127.0.0.1:1/mcp"}}}
	}
	session := c.call("session.create", p)["session"].(obj)
	stream, ok := session["streamId"].(string)
	if !ok || stream == "" {
		c.Fatalf("no stream: %v", session)
	}
	return obj{"sessionId": sid, "streamId": stream}
}

func (c *client) event(method string, p obj) frame {
	c.Helper()
	return c.wait(method, func(f frame) bool {
		return f.Method == method && f.Params.SessionID == p["sessionId"] && f.Params.StreamID == p["streamId"] && f.Params.TurnID == p["turnId"]
	})
}

func (c *client) start(sid string) obj {
	c.Helper()
	p := c.create(sid)
	p["turnId"] = "turn-" + sid
	p["input"] = []obj{{"type": "text", "text": "stream"}}
	p["config"] = obj{}
	if c.cli == "dsh" {
		p["config"] = obj{"provider": "deepseek-official", "model": "deepseek-flash", "effort": "medium"}
	}
	c.call("turn.start", p)
	delete(p, "input")
	delete(p, "config")
	f := c.event("content.delta", p)
	if !strings.Contains(fmt.Sprint(f.Params.Data), "streaming") {
		c.Fatalf("wrong delta: %+v", f)
	}
	return p
}

func TestCompiled(t *testing.T) {
	for _, pr := range proxies {
		t.Run(pr.name, func(t *testing.T) {
			t.Run("health", func(t *testing.T) {
				cmd := command(t, t.TempDir(), pr.name, "--self-test")
				b, err := cmd.Output()
				check(t, err)
				var info struct {
					SchemaVersion     int
					ID, PluginVersion string
					OK                bool
				}
				check(t, json.Unmarshal(b, &info))
				if info.SchemaVersion != 4 || info.ID != pr.id || info.PluginVersion == "" || !info.OK {
					t.Fatalf("self-test: %s", b)
				}
				launch(t, pr, true).exit(nil)
				launch(t, pr, false).exit(nil)
			})
			for _, stop := range []struct {
				name string
				sig  os.Signal
			}{{"SIGTERM", syscall.SIGTERM}, {"SIGINT", syscall.SIGINT}, {"activeEOF", nil}} {
				t.Run(stop.name, func(t *testing.T) {
					c := launch(t, pr, false)
					c.start("active")
					live := false
					for _, tr := range c.trees() {
						if alive(tr.pid) && alive(tr.child) {
							group, err := syscall.Getpgid(tr.child)
							check(t, err)
							if group != tr.pid || tr.group != tr.pid {
								t.Fatalf("invalid group: %+v", tr)
							}
							live = true
						}
					}
					if !live {
						t.Fatal("no active runtime tree")
					}
					c.exit(stop.sig)
				})
			}
			t.Run("frames", func(t *testing.T) {
				c := launch(t, pr, false)
				session := c.create("health")
				ping := func() {
					res := c.call("session.get", session)
					if res["session"].(obj)["streamId"] != session["streamId"] {
						t.Fatalf("lost session: %v", res)
					}
				}
				for _, bad := range []string{"not-json", `{"jsonrpc":"2.0","id":`} {
					c.write(bad)
					c.response("", -32700)
					ping()
				}
				c.response(c.send("unknown.method", obj{}), -32601)
				ping()
				// Exercise both overflow on the final fragment and before the delimiter.
				// A valid-looking suffix must never be dispatched as a second request.
				for _, extra := range []int{1, 128 * 1024} {
					c.write(strings.Repeat(" ", sdk.MaxNDJSONLineBytes+extra) + `{"jsonrpc":"2.0","id":"tail","method":"shutdown"}`)
					c.response("", -32700)
					ping()
				}
				c.exit(nil)
			})
			t.Run("restart", func(t *testing.T) {
				c := launch(t, pr, false)
				other := c
				// A session-scoped plugin gets one process per concurrent session.
				if pr.scope == "session" {
					other = launch(t, pr, false)
				}
				clients := []*client{c, other}
				for cycle := 0; cycle < 3; cycle++ {
					active := []obj{c.start(fmt.Sprintf("a%d", cycle)), other.start(fmt.Sprintf("b%d", cycle))}
					var ids []string
					for i, p := range active {
						ids = append(ids, clients[i].send("turn.interrupt", p))
					}
					for i, p := range active {
						c := clients[i]
						c.response(ids[i], 0)
						f := c.event("turn.completed", p)
						reason := f.Params.Data.(obj)["stopReason"]
						if reason != "interrupted" && reason != "cancelled" {
							t.Fatalf("unexpected terminal: %+v", f)
						}
						delete(p, "turnId")
						session := c.call("session.get", p)["session"].(obj)
						if session["state"] != "idle" || session["streamId"] != p["streamId"] {
							t.Fatalf("session did not return to idle: %v", session)
						}
						c.call("session.close", p)
					}
				}
				c.exit(nil)
				if c != other {
					other.exit(nil)
				}
			})
		})
	}
}
