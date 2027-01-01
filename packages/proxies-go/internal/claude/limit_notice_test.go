package claude

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func limitEvent(info map[string]any) map[string]any {
	return map[string]any{"type": "rate_limit_event", "rate_limit_info": info, "uuid": "u", "session_id": "s"}
}

func TestLimitNoticeSaysWhatAndUntilWhen(t *testing.T) {
	now := time.Date(2027, 1, 3, 10, 0, 0, 0, time.Local)
	later := float64(time.Date(2027, 1, 5, 18, 30, 0, 0, time.Local).Unix())
	for _, c := range []struct {
		name        string
		info        map[string]any
		title, said string
	}{
		{"near", map[string]any{"status": "allowed_warning", "rateLimitType": "seven_day", "utilization": 0.82, "resetsAt": later},
			"Close to a usage limit", "You have used 82% of your weekly limit. It resets on January 5 at 18:30."},
		{"near, in milliseconds", map[string]any{"status": "allowed_warning", "rateLimitType": "five_hour", "utilization": 0.999, "resetsAt": later * 1000},
			"Close to a usage limit", "You have used 99% of your 5-hour limit. It resets on January 5 at 18:30."},
		{"near, no figure", map[string]any{"status": "allowed_warning", "rateLimitType": "seven_day_opus"},
			"Close to a usage limit", "You are close to your weekly Opus limit."},
		{"near, a figure of another kind", map[string]any{"status": "allowed_warning", "rateLimitType": "seven_day_sonnet", "utilization": 82.0, "resetsAt": "soon"},
			"Close to a usage limit", "You are close to your weekly Sonnet limit."},
		{"used up", map[string]any{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": later, "overageStatus": "rejected"},
			"Usage limit reached", "Your 5-hour limit is used up. It resets on January 5 at 18:30."},
		{"used up, already reset", map[string]any{"status": "rejected", "rateLimitType": "seven_day_overage_included", "resetsAt": float64(now.Unix())},
			"Usage limit reached", "Your weekly limit is used up."},
		{"used up, paid", map[string]any{"status": "rejected", "rateLimitType": "five_hour", "overageStatus": "allowed"},
			"Usage limit reached", "Your 5-hour limit is used up. Claude Code goes on with paid extra usage."},
		{"used up, paid, and that is nearly used up, too", map[string]any{"status": "rejected", "rateLimitType": "seven_day", "overageStatus": "allowed_warning"},
			"Usage limit reached", "Your weekly limit is used up. Claude Code goes on with paid extra usage."},
		{"the paid part is used up", map[string]any{"status": "rejected", "rateLimitType": "overage", "overageStatus": "rejected"},
			"Usage limit reached", "Your extra usage limit is used up."},
		{"a word that is new", map[string]any{"status": "grace", "rateLimitType": "lunar"},
			"Usage limit", `Claude Code says "grace" about your usage limit.`},
	} {
		n := readLimitNotice(limitEvent(c.info), now)
		tone := "warning"
		if c.title == "Usage limit reached" {
			tone = "danger"
		}
		if n.title != c.title || n.message != c.said || n.tone != tone {
			t.Errorf("%s: %s, %q, %q", c.name, n.tone, n.title, n.message)
		}
	}
}

// What the user sees of Claude Code's own notes, turn by turn in one session.
func TestClaudeNotesAreNoSteps(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
		done = make(chan struct{}, 8)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: makeStage2BWrapper(t, ""), DataDir: t.TempDir(), Env: os.Environ(),
		Emit: func(method string, params any) {
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			if method == proxysdk.NotifyTurnCompleted {
				done <- struct{}{}
			}
			if a, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok {
				line := a.Kind
				if data, ok := a.Presentation.Data.(map[string]any); ok && a.Kind == "notice" {
					line = fmt.Sprintf("%s/%s %v: %s", a.Presentation.Type, a.Presentation.Tone, data["code"], a.Title)
				}
				mu.Lock()
				seen = append(seen, line)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)
	dir := t.TempDir()
	made, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-notes", "workspace": map[string]any{"cwd": dir, "roots": []string{dir}}, "config": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := made.(proxysdk.SessionResult).Session

	later := time.Now().Add(3 * time.Hour).Unix()
	life := map[string]any{"type": "command_lifecycle", "command_uuid": "c", "state": "queued"}
	fine := limitEvent(map[string]any{"status": "allowed", "rateLimitType": "five_hour", "resetsAt": later})
	near := func(used float64) map[string]any {
		return limitEvent(map[string]any{"status": "allowed_warning", "rateLimitType": "seven_day", "utilization": used, "resetsAt": later})
	}
	opus := func(status string) map[string]any {
		return limitEvent(map[string]any{"status": status, "rateLimitType": "seven_day_opus", "resetsAt": later})
	}
	beganAnew := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for key := range p.sessions[sess.ID].toldLimits {
			p.sessions[sess.ID].toldLimits[key] = time.Now().Add(-time.Second)
		}
	}
	const nearNotice, usedNotice = "notice/warning CLAUDE_USAGE_LIMIT: Close to a usage limit", "notice/danger CLAUDE_USAGE_LIMIT: Usage limit reached"
	turn := 0
	for _, c := range []struct {
		name   string
		before func()
		frames []map[string]any
		want   []string
	}{
		{"nothing to say", nil, []map[string]any{life, fine, life, fine}, nil},
		{"a warning after an all-clear, then again with one percent more", nil, []map[string]any{fine, near(0.82), near(0.83)}, []string{nearNotice}},
		{"again in the next turn", nil, []map[string]any{near(0.84)}, nil},
		{"used up, then paid, then the first again", nil, []map[string]any{
			limitEvent(map[string]any{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": later}),
			limitEvent(map[string]any{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": later, "overageStatus": "allowed"}),
			limitEvent(map[string]any{"status": "rejected", "rateLimitType": "five_hour", "resetsAt": later}),
		}, []string{usedNotice, usedNotice}},
		{"near, then used up, the same limit", nil, []map[string]any{opus("allowed_warning"), opus("rejected"), opus("allowed_warning"), opus("rejected")}, []string{nearNotice, usedNotice}},
		{"the limit began anew", beganAnew, []map[string]any{near(0.8)}, []string{nearNotice}},
		{"a state that is new to us", nil, []map[string]any{limitEvent(map[string]any{"status": "grace", "rateLimitType": "five_hour"})}, []string{"notice/warning CLAUDE_USAGE_LIMIT: Usage limit"}},
		{"not readable, or of another kind: as before", nil, []map[string]any{limitEvent(nil), {"type": "future_event"}}, []string{"claude.rate_limit_event", "claude.future_event"}},
	} {
		if c.before != nil {
			c.before()
		}
		mu.Lock()
		seen = nil
		mu.Unlock()
		turn++
		text, _ := json.Marshal(c.frames)
		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": fmt.Sprintf("t-%d", turn),
			"input": []map[string]any{{"type": "text", "text": "frames:" + string(text)}}, "config": map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Fatalf("%s: the turn didn't end", c.name)
		}
		p.orderedSink.WaitPublished(sess.StreamID)
		mu.Lock()
		if !slices.Equal(seen, c.want) {
			t.Errorf("%s: %q instead of %q", c.name, seen, c.want)
		}
		mu.Unlock()
	}
}
