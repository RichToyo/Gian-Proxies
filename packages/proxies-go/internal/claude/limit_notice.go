package claude

import (
	"fmt"
	"math"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// Claude Code sends a rate_limit_event whenever anything about the plan's
// limits moves, also while all is well. Only its status says whether the user
// has to know.
const claudeLimitAllowed = "allowed"

// limitNotice is what a rate_limit_event tells the user.
type limitNotice struct {
	key      string // the same for every event that tells the same
	title    string
	message  string
	tone     string
	resetsAt time.Time // zero: unknown, or already past
}

func claudeLimitStatus(ev map[string]any) string {
	info, _ := ev["rate_limit_info"].(map[string]any)
	status, _ := info["status"].(string)
	return status
}

func readLimitNotice(ev map[string]any, now time.Time) limitNotice {
	info, _ := ev["rate_limit_info"].(map[string]any)
	status := claudeLimitStatus(ev)
	limitType, _ := info["rateLimitType"].(string)
	limit := claudeLimitName(limitType)
	overage, _ := info["overageStatus"].(string)
	n := limitNotice{key: limitType + "|" + status, title: "Usage limit", tone: "warning", resetsAt: claudeLimitReset(info["resetsAt"], now)}

	switch {
	case status == "allowed_warning":
		n.title = "Close to a usage limit"
		n.message = "You are close to your " + limit + "."
		if used, ok := info["utilization"].(float64); ok && used > 0 && used <= 1 {
			n.message = fmt.Sprintf("You have used %d%% of your %s.", int(math.Floor(used*100+1e-6)), limit)
		}
	case status == "rejected" && (overage == claudeLimitAllowed || overage == "allowed_warning"):
		n.key += "|paid"
		n.title, n.tone = "Usage limit reached", "danger"
		n.message = "Your " + limit + " is used up. Claude Code goes on with paid extra usage."
	case status == "rejected":
		n.title, n.tone = "Usage limit reached", "danger"
		n.message = "Your " + limit + " is used up."
	default:
		said := eventorder.BoundWireString(proxysdk.RedactToolText(status), eventorder.MaxWireLabelBytes)
		n.message = fmt.Sprintf("Claude Code says %q about your %s.", said, limit)
	}
	if !n.resetsAt.IsZero() {
		n.message += " It resets on " + n.resetsAt.Format("January 2 at 15:04") + "."
	}
	return n
}

func claudeLimitName(limitType string) string {
	switch limitType {
	case "five_hour":
		return "5-hour limit"
	case "seven_day", "seven_day_overage_included":
		return "weekly limit"
	case "seven_day_opus":
		return "weekly Opus limit"
	case "seven_day_sonnet":
		return "weekly Sonnet limit"
	case "overage":
		return "extra usage limit"
	}
	return "usage limit"
}

// claudeLimitReset reads the reset time: seconds since 1970, or milliseconds.
func claudeLimitReset(raw any, now time.Time) time.Time {
	at, ok := raw.(float64)
	if !ok || at <= 0 || at > 1e14 {
		return time.Time{}
	}
	if at > 1e11 {
		at /= 1000
	}
	reset := time.Unix(int64(at), 0)
	if !reset.After(now) {
		return time.Time{}
	}
	return reset
}

// onLimitEvent shows what a rate_limit_event tells, once until that limit
// resets: Claude Code repeats the event with every percent.
func (p *Proxy) onLimitEvent(s *claudeSession, ev map[string]any) {
	now := time.Now()
	n := readLimitNotice(ev, now)

	p.mu.Lock()
	turn := s.activeTurn
	if turn == nil || turn.finished {
		p.mu.Unlock()
		return
	}
	if until, told := s.toldLimits[n.key]; told && (until.IsZero() || now.Before(until)) {
		p.mu.Unlock()
		return
	}
	if s.toldLimits == nil {
		s.toldLimits = make(map[string]time.Time)
	}
	s.toldLimits[n.key] = n.resetsAt
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.mu.Unlock()

	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: proxysdk.NewUUID(),
		Kind:       "notice",
		Title:      n.title,
		Status:     "succeeded",
		Presentation: proxysdk.ActivityPresentation{
			Type: "notice",
			Tone: n.tone,
			Data: map[string]any{
				"message": n.message,
				"code":    "CLAUDE_USAGE_LIMIT",
			},
		},
	})
}
