package proxysdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ProcessSpec configures a PGID-supervised child CLI process.
type ProcessSpec struct {
	Binary string
	Args   []string
	Dir    string
	Env    []string
	Stdin  bool
	Stdout bool
	Stderr bool
}

// SupervisedProcess owns a child CLI process in its own process group
// (Setpgid: true on Unix) and guarantees bounded group teardown (SIGTERM ->
// grace -> SIGKILL -> ESRCH check). It uses explicit os.Pipe() descriptors so
// parent readers can never race with cmd.Wait().
type SupervisedProcess struct {
	Cmd    *exec.Cmd
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser

	pid  int
	done chan struct{}

	mu       sync.Mutex
	waitErr  error
	exited   bool
	stopOnce sync.Once
	stopErr  error
}

// StartProcess spawns a child process in a dedicated process group.
func StartProcess(spec ProcessSpec) (*SupervisedProcess, error) {
	if spec.Binary == "" {
		return nil, errors.New("binary path is required")
	}
	cmd := exec.Command(spec.Binary, spec.Args...)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	if spec.Env != nil {
		cmd.Env = spec.Env
	}
	configureProcessGroup(cmd)

	sp := &SupervisedProcess{
		Cmd:  cmd,
		done: make(chan struct{}),
	}

	var childFiles []*os.File
	var parentFiles []*os.File
	cleanupAll := func() {
		for _, f := range childFiles {
			_ = f.Close()
		}
		for _, f := range parentFiles {
			_ = f.Close()
		}
	}

	if spec.Stdin {
		r, w, err := os.Pipe()
		if err != nil {
			cleanupAll()
			return nil, fmt.Errorf("stdin pipe: %w", err)
		}
		cmd.Stdin = r
		sp.Stdin = w
		childFiles = append(childFiles, r)
		parentFiles = append(parentFiles, w)
	}
	if spec.Stdout {
		r, w, err := os.Pipe()
		if err != nil {
			cleanupAll()
			return nil, fmt.Errorf("stdout pipe: %w", err)
		}
		cmd.Stdout = w
		sp.Stdout = r
		childFiles = append(childFiles, w)
		parentFiles = append(parentFiles, r)
	}
	if spec.Stderr {
		r, w, err := os.Pipe()
		if err != nil {
			cleanupAll()
			return nil, fmt.Errorf("stderr pipe: %w", err)
		}
		cmd.Stderr = w
		sp.Stderr = r
		childFiles = append(childFiles, w)
		parentFiles = append(parentFiles, r)
	}

	if err := cmd.Start(); err != nil {
		cleanupAll()
		return nil, err
	}
	// Close child-side pipe ends immediately in the parent so EOF fires as soon
	// as the child (and any descendants inheriting the fds) exits, with zero
	// race against cmd.Wait().
	for _, f := range childFiles {
		_ = f.Close()
	}

	sp.pid = cmd.Process.Pid

	go func() {
		err := cmd.Wait()
		sp.mu.Lock()
		sp.waitErr = err
		sp.exited = true
		sp.mu.Unlock()
		close(sp.done)
	}()

	return sp, nil
}

// PID returns the OS process ID (which is also the PGID on Unix).
func (sp *SupervisedProcess) PID() int {
	return sp.pid
}

// Done returns a channel closed once the leader process has exited.
func (sp *SupervisedProcess) Done() <-chan struct{} {
	return sp.done
}

// Wait blocks until the leader exits and returns its exit error.
func (sp *SupervisedProcess) Wait() error {
	<-sp.done
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.waitErr
}

// ReapOnExit runs alongside an RPC reader. A descendant holding the pipe
// open must not prevent the reader from observing the leader's exit.
func (sp *SupervisedProcess) ReapOnExit(grace time.Duration) {
	<-sp.done
	_ = sp.Stop(grace)
}

// Stop terminates the entire process group cleanly: closes stdin, waits briefly,
// sends SIGTERM to -pgid, waits up to grace, escalates once to SIGKILL -pgid,
// and verifies via kill(-pgid, 0) == ESRCH that all descendants have exited.
func (sp *SupervisedProcess) Stop(grace time.Duration) error {
	if sp == nil {
		return nil
	}
	sp.stopOnce.Do(func() { sp.stopErr = sp.stop(grace) })
	return sp.stopErr
}

func (sp *SupervisedProcess) stop(grace time.Duration) error {
	if grace <= 0 {
		grace = 2 * time.Second
	}

	sp.mu.Lock()
	exited := sp.exited
	sp.mu.Unlock()

	if sp.Stdin != nil {
		_ = sp.Stdin.Close()
	}

	if !exited {
		eofGrace := grace / 4
		if eofGrace > 250*time.Millisecond {
			eofGrace = 250 * time.Millisecond
		}
		select {
		case <-sp.done:
			exited = true
		case <-time.After(eofGrace):
		}
	}

	if !exited {
		terminateProcessGroup(sp.pid)
		select {
		case <-sp.done:
			exited = true
		case <-time.After(grace):
		}
	}

	if !exited {
		killProcessGroup(sp.pid)
		select {
		case <-sp.done:
		case <-time.After(grace):
			return fmt.Errorf("process group %d did not exit after SIGKILL", sp.pid)
		}
	}

	return reapProcessGroup(sp.pid, grace)
}

// CloseOutput releases the parent pipe ends once output is no longer needed.
// Stop alone leaves them readable so callers can drain the last frames.
func (sp *SupervisedProcess) CloseOutput() {
	if sp.Stdout != nil {
		_ = sp.Stdout.Close()
	}
	if sp.Stderr != nil {
		_ = sp.Stderr.Close()
	}
}

// BoundedCommandError reports a failed bounded CLI invocation.
type BoundedCommandError struct {
	Message    string
	Stderr     string
	ExitCode   int
	TimedOut   bool
	Overflow   bool
	ReapFailed bool
}

func (e *BoundedCommandError) Error() string {
	return e.Message
}

// BoundedCommandResult holds bounded stdout/stderr output from RunBoundedCommand.
type BoundedCommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// RunBoundedCommand executes a short-lived CLI probe/query command in its own
// process group with strict timeout, output byte cap, complete pipe draining,
// and propagated PGID reap verification.
func RunBoundedCommand(
	ctx context.Context,
	binary string,
	args []string,
	dir string,
	env []string,
	timeout time.Duration,
	maxBytes int,
) (BoundedCommandResult, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if maxBytes <= 0 {
		maxBytes = 256 * 1024
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Both direct CLIs and Node script probes end in --version. They do
	// not need credentials, and their stderr can be retained in errors.
	if len(args) > 0 && args[len(args)-1] == "--version" {
		if env == nil {
			env = os.Environ()
		}
		filtered := make([]string, 0, len(env))
		for _, entry := range env {
			key, _, _ := strings.Cut(entry, "=")
			key = strings.ToUpper(key)
			if strings.HasSuffix(key, "_KEY") || strings.HasSuffix(key, "_TOKEN") ||
				strings.HasSuffix(key, "_SECRET") || strings.HasSuffix(key, "_PASSWORD") {
				continue
			}
			filtered = append(filtered, entry)
		}
		env = filtered
	}

	sp, err := StartProcess(ProcessSpec{
		Binary: binary,
		Args:   args,
		Dir:    dir,
		Env:    env,
		Stdin:  false,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return BoundedCommandResult{}, &BoundedCommandError{
			Message:  fmt.Sprintf("failed to spawn %s: %v", filepath.Base(binary), err),
			ExitCode: -1,
		}
	}
	defer sp.CloseOutput()
	// A detached descendant can retain both writers even after group reap.
	stopClosing := context.AfterFunc(runCtx, sp.CloseOutput)
	defer stopClosing()

	var (
		mu       sync.Mutex
		total    int
		overflow bool
		outBuf   bytes.Buffer
		errBuf   bytes.Buffer
	)
	readPipe := func(r io.Reader, dst *bytes.Buffer) {
		buf := make([]byte, 8192)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				mu.Lock()
				total += n
				if total > maxBytes {
					overflow = true
					mu.Unlock()
					_ = sp.Stop(time.Second)
					return
				}
				dst.Write(buf[:n])
				mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); readPipe(sp.Stdout, &outBuf) }()
	go func() { defer wg.Done(); readPipe(sp.Stderr, &errBuf) }()

	var timedOut bool
	select {
	case <-sp.Done():
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		_ = sp.Stop(time.Second)
	}

	var (
		leakedDescendants bool
		reapErr           error
	)
	if !timedOut && runCtx.Err() == nil {
		leakedDescendants, reapErr = reapProcessGroupAfterCleanExit(sp.PID(), 100*time.Millisecond, time.Second)
	} else {
		reapErr = reapProcessGroup(sp.PID(), time.Second)
	}
	if reapErr != nil {
		// Unblock readers if a surviving descendant held stdout/stderr open.
		sp.CloseOutput()
	}
	wg.Wait()

	timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
	mu.Lock()
	wasOverflow := overflow
	stdoutStr := outBuf.String()
	stderrStr := errBuf.String()
	mu.Unlock()

	if wasOverflow {
		return BoundedCommandResult{}, &BoundedCommandError{
			Message:  fmt.Sprintf("%s output exceeded %d bytes", filepath.Base(binary), maxBytes),
			Stderr:   stderrStr,
			Overflow: true,
		}
	}
	if timedOut {
		return BoundedCommandResult{}, &BoundedCommandError{
			Message:  fmt.Sprintf("%s timed out after %s", filepath.Base(binary), timeout),
			Stderr:   stderrStr,
			TimedOut: true,
		}
	}
	if runCtx.Err() != nil {
		return BoundedCommandResult{}, &BoundedCommandError{
			Message: fmt.Sprintf("%s cancelled", filepath.Base(binary)),
			Stderr:  stderrStr,
		}
	}
	if reapErr != nil {
		return BoundedCommandResult{}, &BoundedCommandError{
			Message:    fmt.Sprintf("%s process group cleanup failed: %v", filepath.Base(binary), reapErr),
			Stderr:     stderrStr,
			ReapFailed: true,
		}
	}

	waitErr := sp.Wait()
	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
		return BoundedCommandResult{
				Stdout:   stdoutStr,
				Stderr:   stderrStr,
				ExitCode: exitCode,
			}, &BoundedCommandError{
				Message:  fmt.Sprintf("%s exited with status %d", filepath.Base(binary), exitCode),
				Stderr:   stderrStr,
				ExitCode: exitCode,
			}
	}
	if leakedDescendants {
		return BoundedCommandResult{
				Stdout:   stdoutStr,
				Stderr:   stderrStr,
				ExitCode: 0,
			}, &BoundedCommandError{
				Message:    fmt.Sprintf("%s left surviving descendants after exit", filepath.Base(binary)),
				Stderr:     stderrStr,
				ReapFailed: true,
			}
	}

	return BoundedCommandResult{
		Stdout:   stdoutStr,
		Stderr:   stderrStr,
		ExitCode: 0,
	}, nil
}

// IsExecutableFile returns true if path exists, is a regular file (following
// symlinks), and has execute permission on POSIX.
func IsExecutableFile(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// EnvSlice converts a base environment plus key overrides into an exec.Cmd Env slice.
// A nil pointer value in overrides deletes the key.
func EnvSlice(base []string, overrides map[string]*string) []string {
	m := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	for k, v := range overrides {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = *v
		}
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// StrPtr returns a pointer to s.
func StrPtr(s string) *string { return &s }

// BoolPtr returns a pointer to b.
func BoolPtr(b bool) *bool { return &b }

// IntPtr returns a pointer to n.
func IntPtr(n int) *int { return &n }

// Int64Ptr returns a pointer to n.
func Int64Ptr(n int64) *int64 { return &n }

// Float64Ptr returns a pointer to f.
func Float64Ptr(f float64) *float64 { return &f }
