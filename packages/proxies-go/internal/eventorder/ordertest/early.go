package ordertest

import (
	"context"
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// Connector is a connector that runs its fake CLI.
type Connector struct {
	proxysdk.Handler
	Close func() error
	// Turn tells about the turn a session has under way: the connection to the
	// CLI, the session's name there and how many questions it holds.
	Turn func(session string) (cli *acp.Client, gen int64, native string, asked int, active bool)
	// HostServices is what session.create asks for.
	HostServices []map[string]any
}

// CheckEarly lets the CLI speak while the connector is still handing it the
// prompt. The turn has to start first all the same: until turn.started is out
// nothing of the turn may go out, and then all of it in the order it came.
//
// The fake CLI knows two more things for this: test/say sends lines, some of
// them many times, and with "refuse" it refuses the next prompt, with "exit" it
// goes away.
func CheckEarly(t *testing.T, connect func(t *testing.T, emit proxysdk.NotificationSink) Connector) {
	text := func(s string) map[string]any {
		return map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": s}}
	}
	thought := text("thinking")
	thought["sessionUpdate"] = "agent_thought_chunk"
	tool := map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc", "title": "Look", "status": "in_progress"}

	t.Run("in the order it came", func(t *testing.T) {
		s := open(t, connect).session("a")
		check(t, s.start("wait-cancel", func() {
			s.say(nil, thought, text("one"), tool)
			s.ask()
			s.say(nil, text("two"))
		}))
		s.starts("turn.started", "reasoning thinking", "text one", "activity.updated", "interaction.requested", "text two")
		check(t, s.interrupt())
		s.ends("turn.completed interrupted")
	})

	t.Run("a refused prompt", func(t *testing.T) {
		s := open(t, connect).session("a")
		check(t, s.start("hello", func() { s.say(map[string]any{"refuse": true}, text("one")) }))
		s.ends("turn.failed")
		s.starts("turn.started", "text one", "content.completed", "turn.failed")
	})

	// The prompt may still get into the queue of a CLI that is gone, or not: Go picks at random.
	gone := func(t *testing.T, leave func(c *conn, s *session)) {
		t.Run("", func(t *testing.T) {
			for range 6 {
				t.Run("", func(t *testing.T) {
					t.Parallel()
					c := open(t, connect)
					s := c.session("a")
					if err := s.start("hello", func() { s.say(nil, text("one")); s.ask(); leave(c, s) }); err != nil {
						if got := s.seen(); len(got) > 0 {
							t.Fatalf("the prompt failed with %v, but %q went out", err, got)
						}
						return
					}
					s.ends("turn.failed")
					s.starts("turn.started", "text one")
				})
			}
		})
		nobodyWaits(t)
	}
	t.Run("the CLI goes away", func(t *testing.T) {
		gone(t, func(_ *conn, s *session) {
			cli, gen, _, _, _ := s.Turn(s.id)
			s.say(map[string]any{"exit": true})
			wait(t, "the CLI to be gone", func() bool { return cli.ActiveGeneration() != gen })
		})
	})
	t.Run("the connector closes", func(t *testing.T) {
		gone(t, func(c *conn, _ *session) { check(t, c.Close()) })
	})

	t.Run("an interrupt in between", func(t *testing.T) {
		s := open(t, connect).session("a")
		check(t, s.start("hello", func() {
			s.say(nil, text("one"))
			s.ask()
			check(t, s.interrupt())
		}))
		s.ends("turn.completed interrupted")
		s.starts("turn.started", "text one")
		if slices.Contains(s.seen(), "interaction.requested") {
			t.Fatal("a question went out after the interrupt")
		}
		nobodyWaits(t)
	})

	t.Run("a session is not closed meanwhile", func(t *testing.T) {
		s := open(t, connect).session("a")
		check(t, s.start("wait-cancel", func() {
			s.say(nil, text("one"))
			if err := s.call(context.Background(), proxysdk.MethodSessionClose, nil); err == nil {
				t.Error("a session with a turn was closed")
			}
		}))
		s.starts("turn.started", "text one")
		check(t, s.interrupt())
		s.ends("turn.completed interrupted")
	})

	// The answer to the prompt comes while the early text still goes out, and has to wait, too.
	t.Run("a very long text", func(t *testing.T) {
		s := open(t, connect).session("a")
		long := strings.Repeat("x", 1<<20)
		check(t, s.start("hello", func() {
			s.say(map[string]any{"times": 3}, text(long))
			s.say(map[string]any{"times": 5000}, text("y"))
		}))
		s.starts("turn.started")
		if got, want := s.text(), strings.Repeat(long, 3)+strings.Repeat("y", 5000); !strings.HasPrefix(got, want) {
			t.Errorf("%d characters came out, not the %d early ones first", len(got), len(want))
		}
		s.ends("turn.completed completed")
		if got := s.text(); len(got) == 3<<20+5000 {
			t.Error("the answer to the prompt is missing")
		}
	})

	t.Run("two sessions at once", func(t *testing.T) {
		c := open(t, connect)
		var both, done sync.WaitGroup
		both.Add(2)
		for _, s := range []*session{c.session("a"), c.session("b")} {
			done.Go(func() {
				if err := s.start("wait-cancel", func() {
					both.Done()
					both.Wait()
					s.say(map[string]any{"times": 200}, text(s.id))
				}); err != nil {
					t.Error(err)
				}
				if got := s.seen(); len(got) == 0 || got[0] != "turn.started" || !strings.HasPrefix(s.text(), strings.Repeat(s.id, 200)) {
					t.Errorf("session %s: %q", s.id, got[:min(len(got), 3)])
				}
				if err := s.interrupt(); err != nil {
					t.Error(err)
				}
				s.ends("turn.completed interrupted")
			})
		}
		done.Wait()
	})
}

// conn is a connector and all that it sent.
type conn struct {
	Connector
	*testing.T
	mu     sync.Mutex
	events map[string][]event
}

type event struct {
	name     string
	sequence int
	delta    string
}

type session struct {
	*conn
	id, stream string
}

func open(t *testing.T, connect func(t *testing.T, emit proxysdk.NotificationSink) Connector) *conn {
	t.Helper()
	c := &conn{T: t, events: make(map[string][]event)}
	c.Connector = connect(t, c.record)
	t.Cleanup(func() { _ = c.Close() })
	_, err := c.dispatch(context.Background(), proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "1.0.0"},
	})
	check(t, err)
	return c
}

func (c *conn) record(method string, params any) {
	raw, err := json.Marshal(params)
	if err != nil {
		c.Error(err)
	}
	var p struct {
		SessionID string
		Sequence  int
		Data      struct{ Kind, Delta, StopReason string }
	}
	_ = json.Unmarshal(raw, &p)
	e := event{name: method, sequence: p.Sequence, delta: p.Data.Delta}
	switch method {
	case proxysdk.NotifyContentDelta:
		e.name = p.Data.Kind + " " + p.Data.Delta[:min(len(p.Data.Delta), 10)]
	case proxysdk.NotifyTurnCompleted:
		e.name += " " + p.Data.StopReason
	}
	c.mu.Lock()
	c.events[p.SessionID] = append(c.events[p.SessionID], e)
	c.mu.Unlock()
}

func (c *conn) dispatch(ctx context.Context, method string, params any) (res any, err error) {
	raw, _ := json.Marshal(params)
	_ = c.Dispatch(ctx, proxysdk.WireRequest{ID: "1", Method: method, Params: raw}, func(r any, e error) { res, err = r, e })
	return res, err
}

func (c *conn) session(id string) *session {
	c.Helper()
	dir := c.TempDir()
	res, err := c.dispatch(context.Background(), proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": id, "workspace": map[string]any{"cwd": dir, "roots": []string{dir}}, "config": map[string]any{}, "hostServices": c.HostServices,
	})
	check(c.T, err)
	return &session{conn: c, id: id, stream: res.(proxysdk.SessionResult).Session.StreamID}
}

func (s *session) call(ctx context.Context, method string, more map[string]any) error {
	params := map[string]any{"sessionId": s.id, "streamId": s.stream}
	for k, v := range more {
		params[k] = v
	}
	_, err := s.dispatch(ctx, method, params)
	return err
}

func (s *session) interrupt() error {
	return s.call(context.Background(), proxysdk.MethodTurnInterrupt, map[string]any{"turnId": "t"})
}

// atPrompt calls f once, when the connector waits for the CLI to take the
// prompt: the turn is under way then and its start isn't told yet.
type atPrompt struct {
	context.Context
	f func()
}

func (c atPrompt) Done() <-chan struct{} {
	c.f()
	return c.Context.Done()
}

func (s *session) start(prompt string, meanwhile func()) error {
	s.Helper()
	called := false
	ctx := atPrompt{context.Background(), func() {
		if _, _, _, _, active := s.Turn(s.id); active && !called {
			called = true
			meanwhile()
		}
	}}
	back := make(chan error, 1)
	go func() {
		back <- s.call(ctx, proxysdk.MethodTurnStart, map[string]any{
			"turnId": "t", "input": []map[string]any{{"type": "text", "text": prompt}}, "config": map[string]any{},
		})
	}()
	select {
	case err := <-back:
		if !called {
			s.Error("the prompt went without the test seeing it")
		}
		return err
	case <-time.After(20 * time.Second):
		s.Error("turn.start hangs")
		return context.DeadlineExceeded
	}
}

// say makes the CLI send these updates and returns when the connector has read them.
func (s *session) say(more map[string]any, updates ...map[string]any) {
	cli, gen, native, _, _ := s.Turn(s.id)
	lines := []any{}
	for _, u := range updates {
		lines = append(lines, map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": native, "update": u}})
	}
	s.tell(cli, gen, lines, more)
}

// ask makes the CLI ask for an approval.
func (s *session) ask() {
	cli, gen, native, before, _ := s.Turn(s.id)
	s.tell(cli, gen, []any{map[string]any{"jsonrpc": "2.0", "id": "early", "method": "session/request_permission", "params": map[string]any{
		"sessionId": native, "toolCall": map[string]any{"toolCallId": "tc", "title": "Look"},
		"options": []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}},
	}}}, nil)
	wait(s.T, "the question", func() bool { _, _, _, now, _ := s.Turn(s.id); return now > before })
}

func (s *session) tell(cli *acp.Client, gen int64, lines []any, more map[string]any) {
	params := map[string]any{"lines": lines, "times": 1}
	for k, v := range more {
		params[k] = v
	}
	if _, err := cli.CallOnGeneration(context.Background(), gen, "test/say", params, 10*time.Second); err != nil {
		s.Errorf("test/say: %v", err)
	}
}

// seen is what came of the session's turn, without the session's own events.
func (s *session) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for i, e := range s.events[s.id] {
		if e.sequence != i+1 {
			s.Errorf("event %d has the number %d", i+1, e.sequence)
		}
		if e.name != proxysdk.NotifySessionUpdated {
			names = append(names, e.name)
		}
	}
	return names
}

func (s *session) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, e := range s.events[s.id] {
		b.WriteString(e.delta)
	}
	return b.String()
}

// starts checks what came first.
func (s *session) starts(want ...string) {
	s.Helper()
	if got := s.seen(); !slices.Equal(got[:min(len(got), len(want))], want) {
		s.Fatalf("got %q\nwant %q first", got, want)
	}
}

// ends waits for the end of the turn. Nothing of the turn may come before its
// start or after its end, and no question may stay open.
func (s *session) ends(how string) {
	s.Helper()
	wait(s.T, how, func() bool { return slices.Contains(s.seen(), how) })
	got, open := s.seen(), 0
	for _, name := range got {
		switch name {
		case proxysdk.NotifyInteractionRequested:
			open++
		case proxysdk.NotifyInteractionResolved:
			open--
		}
	}
	if len(got) == 0 || got[0] != proxysdk.NotifyTurnStarted || got[len(got)-1] != how || open != 0 {
		s.Errorf("got %q", got)
	}
}

// nobodyWaits is true when no question of the CLI waits for an answer any more.
func nobodyWaits(t *testing.T) {
	t.Helper()
	wait(t, "the questions to be let go", func() bool {
		stacks := make([]byte, 1<<20)
		return !strings.Contains(string(stacks[:runtime.Stack(stacks, true)]), "onPermissionRequest")
	})
}

func wait(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("waited 5 seconds for %s", what)
			return
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
