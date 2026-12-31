package kimi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestMapKimiSteerErr(t *testing.T) {
	t.Run("nil_returns_nil", func(t *testing.T) {
		if got := mapKimiSteerErr(nil); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
	})

	t.Run("invalid_params_wire_error_preserved", func(t *testing.T) {
		orig := &proxysdk.WireRequestError{Code: proxysdk.CodeInvalidParams, Message: "missing turnId"}
		got := mapKimiSteerErr(orig)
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
			err:       proxysdk.ErrRuntimeUnavailable("Kimi server is not running.", true),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "turn_not_found_passthrough",
			err:       proxysdk.ErrTurnNotFound("No active prompt to steer."),
			wantCode:  proxysdk.DomainTurnNotFound,
			wantRetry: false,
		},
		{
			name:      "auth_required_passthrough",
			err:       proxysdk.ErrRuntimeAuthRequired("Please sign in to Kimi."),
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
			err:       fmt.Errorf("kimi steer request failed: %w", context.DeadlineExceeded),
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
			err:       fmt.Errorf("write request: %w", syscall.EPIPE),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "closed_network_transport",
			err:       fmt.Errorf("http transport: %w", net.ErrClosed),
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
			name:      "web_runtime_wrapped_timeout_domain_error",
			err:       proxysdk.ErrRuntimeError("Kimi server request POST /api/v1/sessions/s1/prompts:steer failed: context deadline exceeded", true),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "web_runtime_wrapped_connection_refused_domain_error",
			err:       proxysdk.ErrRuntimeError("Kimi server request POST /api/v1/sessions/s1/prompts:steer failed: dial tcp 127.0.0.1:9999: connect: connection refused", true),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "unknown_non_agent_error_fails_safe",
			err:       errors.New("unexpected local error"),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "api_error_busy_code_40901",
			err:       (&APIError{Code: 40901, Message: "session is busy", HTTPStatus: 409}).ToDomainError(),
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: false,
		},
		{
			name:      "raw_api_error_busy_code_40931",
			err:       &APIError{Code: 40931, Message: "session lock busy", HTTPStatus: 409},
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: false,
		},
		{
			name:      "api_error_turn_not_found_code_40402",
			err:       (&APIError{Code: 40402, Message: "prompt not found", HTTPStatus: 404}).ToDomainError(),
			wantCode:  proxysdk.DomainTurnNotFound,
			wantRetry: false,
		},
		{
			name:      "api_error_auth_required_code_40110",
			err:       (&APIError{Code: 40110, Message: "authentication required", HTTPStatus: 401}).ToDomainError(),
			wantCode:  proxysdk.DomainRuntimeAuthRequired,
			wantRetry: false,
		},
		{
			name:      "agent_steer_refused_runtime_error",
			err:       (&APIError{Code: 40999, Message: "steer refused: turn in progress", HTTPStatus: 409}).ToDomainError(),
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: true,
		},
		{
			name:      "agent_turn_ended_runtime_error",
			err:       (&APIError{Code: 40999, Message: "no active turn to steer", HTTPStatus: 409}).ToDomainError(),
			wantCode:  proxysdk.DomainTurnNotFound,
			wantRetry: false,
		},
		{
			name:      "agent_auth_runtime_error",
			err:       (&APIError{Code: 50000, Message: "unauthorized: please run kimi login", HTTPStatus: 401}).ToDomainError(),
			wantCode:  proxysdk.DomainRuntimeAuthRequired,
			wantRetry: false,
		},
		{
			name:      "unknown_api_error_fails_safe",
			err:       (&APIError{Code: 50001, Message: "internal database failure", HTTPStatus: 500}).ToDomainError(),
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapKimiSteerErr(tc.err)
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
