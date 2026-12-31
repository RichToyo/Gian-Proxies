package grok

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestMapGrokSteerError(t *testing.T) {
	t.Run("nil_returns_nil", func(t *testing.T) {
		if got := mapGrokSteerError(nil); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
	})

	t.Run("invalid_params_wire_error_preserved", func(t *testing.T) {
		orig := &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "missing turnId"}
		got := mapGrokSteerError(orig)
		var wireErr *proxysdk.WireRequestError
		if !errors.As(got, &wireErr) {
			t.Fatalf("expected WireRequestError, got %T (%v)", got, got)
		}
		if wireErr.Code != proxysdk.CodeInvalidParams || wireErr.Message != orig.Message {
			t.Fatalf("got %+v, want %+v", wireErr, orig)
		}
	})

	cases := []struct {
		name      string
		err       error
		wantCode  proxysdk.DomainCode
		wantRetry bool
	}{
		{
			name:      "runtime_unavailable_passthrough",
			err:       proxysdk.ErrRuntimeUnavailable("Grok runtime is offline.", true),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "turn_not_found_passthrough",
			err:       proxysdk.ErrTurnNotFound("No active turn to steer."),
			wantCode:  proxysdk.DomainTurnNotFound,
			wantRetry: false,
		},
		{
			name:      "auth_required_passthrough",
			err:       proxysdk.ErrRuntimeAuthRequired("Please sign in to Grok."),
			wantCode:  proxysdk.DomainRuntimeAuthRequired,
			wantRetry: false,
		},
		{
			name:      "session_not_found_passthrough",
			err:       proxysdk.ErrSessionNotFound("Session not found."),
			wantCode:  proxysdk.DomainSessionNotFound,
			wantRetry: false,
		},
		{
			name:      "context_deadline_exceeded",
			err:       context.DeadlineExceeded,
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "wrapped_context_deadline_exceeded",
			err:       fmt.Errorf("interject rpc failed: %w", context.DeadlineExceeded),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "context_canceled",
			err:       context.Canceled,
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "acp_timeout_error",
			err:       &acp.TimeoutError{Method: "_x.ai/interject", Timeout: 10 * time.Second},
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "io_eof",
			err:       io.EOF,
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "io_unexpected_eof",
			err:       io.ErrUnexpectedEOF,
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "broken_pipe_syscall",
			err:       fmt.Errorf("write stdin: %w", syscall.EPIPE),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "closed_network_transport",
			err:       fmt.Errorf("transport: %w", net.ErrClosed),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "closed_os_pipe",
			err:       fmt.Errorf("pipe write: %w", os.ErrClosed),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "process_exited_message",
			err:       errors.New("grok child process exited unexpectedly"),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "unknown_non_agent_error_fails_safe",
			err:       errors.New("unexpected local marshaling glitch"),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "rpc_explicit_busy_refusal",
			err:       &acp.RPCError{Code: -32000, Message: "interject refused: agent is busy"},
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: true,
		},
		{
			name:      "rpc_cannot_steer_turn_in_progress",
			err:       &acp.RPCError{Code: -32602, Message: "cannot steer while turn in progress"},
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: true,
		},
		{
			name:      "ext_unwrap_domain_runtime_error_busy",
			err:       proxysdk.ErrRuntimeError("x.ai/interject: steer refused while busy", false),
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: true,
		},
		{
			name:      "ext_unwrap_domain_runtime_error_unknown_fails_safe",
			err:       proxysdk.ErrRuntimeError("x.ai/interject: unexpected backend fault", false),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "rpc_turn_not_found",
			err:       &acp.RPCError{Code: -32602, Message: "no active turn to steer"},
			wantCode:  proxysdk.DomainTurnNotFound,
			wantRetry: false,
		},
		{
			name:      "rpc_auth_required",
			err:       &acp.RPCError{Code: -32000, Message: "authentication required: please run grok login"},
			wantCode:  proxysdk.DomainRuntimeAuthRequired,
			wantRetry: false,
		},
		{
			name:      "rpc_unknown_error_fails_safe",
			err:       &acp.RPCError{Code: -32603, Message: "internal worker panic"},
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapGrokSteerError(tc.err)
			var domErr *proxysdk.DomainError
			if !errors.As(got, &domErr) {
				t.Fatalf("expected DomainError, got %T (%v)", got, got)
			}
			if domErr.Code != tc.wantCode || domErr.Retryable != tc.wantRetry {
				t.Fatalf("got code=%s retryable=%v (msg=%q), want code=%s retryable=%v",
					domErr.Code, domErr.Retryable, domErr.Message, tc.wantCode, tc.wantRetry)
			}
		})
	}
}
