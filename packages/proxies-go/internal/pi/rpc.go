package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type object = map[string]any
type response struct {
	Type, ID, Command string
	Success           bool
	Data              json.RawMessage
}

// Pi records have no JSON-RPC envelope. One reader preserves event order;
// replies can arrive in any order, even after events for the same prompt.
type rpc struct {
	process *sdk.SupervisedProcess
	writes  sync.Mutex
	mu      sync.Mutex
	pending map[string]chan response
	done    chan struct{}
}

func launch(binary, cwd string, onEvent func(*rpc, event), onExit func()) (*rpc, error) {
	return launchWithArgs(binary, cwd, []string{"--mode", "rpc"}, onEvent, onExit)
}

func launchWithArgs(binary, cwd string, args []string, onEvent func(*rpc, event), onExit func()) (*rpc, error) {
	env := childEnv()
	if cwd != "" {
		env = sdk.EnvSlice(env, map[string]*string{"PWD": &cwd})
	}
	return launchWithEnvArgs(binary, cwd, args, env, onEvent, onExit)
}

func launchWithEnv(binary, cwd string, env []string, onEvent func(*rpc, event), onExit func()) (*rpc, error) {
	return launchWithEnvArgs(binary, cwd, []string{"--mode", "rpc"}, env, onEvent, onExit)
}

func launchWithEnvArgs(binary, cwd string, args []string, env []string, onEvent func(*rpc, event), onExit func()) (*rpc, error) {
	process, err := sdk.StartProcess(sdk.ProcessSpec{
		Binary: binary, Args: args, Dir: cwd, Env: env, Stdin: true, Stdout: true,
	})
	if err != nil {
		return nil, sdk.ErrRuntimeUnavailable("Failed to launch Pi RPC.", true)
	}
	r := &rpc{process: process, pending: map[string]chan response{}, done: make(chan struct{})}
	go process.ReapOnExit(time.Second)
	go func() {
		defer process.CloseOutput()
		defer process.Stop(time.Second)
		defer onExit()
		defer close(r.done)
		reader := bufio.NewScanner(process.Stdout)
		reader.Buffer(nil, 64<<20)
		for reader.Scan() {
			// Fork-specific events may use non-string IDs and unrelated
			// response-shaped fields. Decode reply fields only on replies.
			var header struct{ Type string }
			if json.Unmarshal(reader.Bytes(), &header) != nil || header.Type == "" {
				return
			}
			if header.Type == "response" {
				var record response
				if json.Unmarshal(reader.Bytes(), &record) != nil {
					return
				}
				r.mu.Lock()
				ch := r.pending[record.ID]
				delete(r.pending, record.ID)
				r.mu.Unlock()
				if ch != nil {
					ch <- record
				}
				continue
			}
			var e event
			if json.Unmarshal(reader.Bytes(), &e) == nil {
				onEvent(r, e)
			}
		}
	}()
	return r, nil
}

func (r *rpc) close() error {
	err := r.process.Stop(time.Second)
	r.process.CloseOutput()
	return err
}

func (r *rpc) exited() bool {
	select {
	case <-r.done:
	case <-r.process.Done():
	default:
		return false
	}
	return true
}

func (r *rpc) write(frame object) error {
	r.writes.Lock()
	defer r.writes.Unlock()
	if r.exited() {
		return sdk.ErrSessionStale("Pi RPC exited.")
	}
	// Bound a stalled stdin independently of the stdout reader.
	timer := time.AfterFunc(10*time.Second, func() { _ = r.process.Stop(time.Second) })
	defer timer.Stop()
	if err := json.NewEncoder(r.process.Stdin).Encode(frame); err != nil {
		if r.exited() || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE) {
			return sdk.ErrSessionStale("Pi RPC exited.")
		}
		return sdk.ErrRuntimeError("Pi RPC write failed.", true)
	}
	return nil
}

func (r *rpc) call(ctx context.Context, command string, fields object, result any) error {
	wait, err := r.send(command, fields)
	if err != nil {
		return err
	}
	return wait(ctx, result)
}

func (r *rpc) send(command string, fields object) (func(context.Context, any) error, error) {
	if fields == nil {
		fields = object{}
	}
	id := sdk.NewUUID()
	fields["type"], fields["id"] = command, id
	ch := make(chan response, 1)
	r.mu.Lock()
	r.pending[id] = ch
	r.mu.Unlock()
	forget := func() { r.mu.Lock(); delete(r.pending, id); r.mu.Unlock() }
	if err := r.write(fields); err != nil {
		forget()
		return nil, err
	}
	return func(ctx context.Context, result any) error {
		defer forget()
		select {
		case reply := <-ch:
			if reply.Command != command || !reply.Success {
				return sdk.ErrRuntimeError("Pi rejected "+command+".", false)
			}
			// Older Pi forks acknowledge prompts without disposition data.
			if command == "prompt" && len(reply.Data) == 0 {
				return nil
			}
			if result != nil && json.Unmarshal(reply.Data, result) != nil {
				return sdk.ErrRuntimeError("Invalid Pi "+command+" result.", false)
			}
			return nil
		case <-r.done:
			return sdk.ErrSessionStale("Pi RPC exited.")
		case <-ctx.Done():
			return sdk.ErrRuntimeError("Pi "+command+" timed out or was cancelled.", true)
		}
	}, nil
}
