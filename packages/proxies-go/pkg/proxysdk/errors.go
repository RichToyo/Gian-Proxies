package proxysdk

import (
	"errors"
	"fmt"
)

// FaultClass classifies protocol errors for isolation.
type FaultClass string

const (
	FaultConnection FaultClass = "connection"
	FaultSession    FaultClass = "session"
	FaultRequest    FaultClass = "request"
)

// JSONRPCErrorData holds structured domain error metadata on wire code -32000.
type JSONRPCErrorData struct {
	DomainCode DomainCode     `json:"domainCode"`
	Retryable  bool           `json:"retryable"`
	Details    map[string]any `json:"details"`
}

// JSONRPCErrorObject represents the JSON-RPC 2.0 error envelope.
type JSONRPCErrorObject struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// WireRequestError represents a JSON-RPC framing or request-shape error
// emitted without domain error data.
type WireRequestError struct {
	Code    int
	Message string
	Fatal   bool
}

func (e *WireRequestError) Error() string {
	return e.Message
}

// DomainError represents a gian.proxy domain error mapped to code -32000.
type DomainError struct {
	Code       DomainCode
	Message    string
	Retryable  bool
	Details    map[string]any
	FaultClass FaultClass
}

func (e *DomainError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// ToJSONRPC converts a DomainError to a wire JSONRPCErrorObject.
func (e *DomainError) ToJSONRPC() JSONRPCErrorObject {
	details := e.Details
	if details == nil {
		details = map[string]any{}
	}
	msg := RedactSensitiveText(e.Message)
	if msg == "" {
		msg = string(e.Code)
	}
	return JSONRPCErrorObject{
		Code:    CodeDomainError,
		Message: msg,
		Data: JSONRPCErrorData{
			DomainCode: e.Code,
			Retryable:  e.Retryable,
			Details:    details,
		},
	}
}

// NewDomainError constructs a request-scoped domain error.
func NewDomainError(code DomainCode, message string, retryable bool, details map[string]any) *DomainError {
	if details == nil {
		details = map[string]any{}
	}
	return &DomainError{
		Code:       code,
		Message:    message,
		Retryable:  retryable,
		Details:    details,
		FaultClass: FaultRequest,
	}
}

// Convenience constructors for canonical domain errors.
func ErrNotInitialized(msg string) *DomainError {
	return NewDomainError(DomainNotInitialized, defaultMsg(msg, "Proxy is not initialized."), false, nil)
}
func ErrAlreadyInitialized(msg string) *DomainError {
	return NewDomainError(DomainAlreadyInitialized, defaultMsg(msg, "Proxy is already initialized."), false, nil)
}
func ErrIncompatibleProtocol(msg string) *DomainError {
	return NewDomainError(DomainIncompatibleProtocol, defaultMsg(msg, "No compatible gian.proxy protocol version offered."), false, nil)
}
func ErrCapabilityNotSupported(msg string) *DomainError {
	return NewDomainError(DomainCapabilityNotSupported, defaultMsg(msg, "Capability is not supported."), false, nil)
}
func ErrSessionNotFound(msg string) *DomainError {
	return NewDomainError(DomainSessionNotFound, defaultMsg(msg, "Session not found."), false, nil)
}
func ErrSessionClosed(msg string) *DomainError {
	return NewDomainError(DomainSessionClosed, defaultMsg(msg, "Session is closed."), false, nil)
}
func ErrSessionStale(msg string) *DomainError {
	return NewDomainError(DomainSessionStale, defaultMsg(msg, "Session is stale."), false, nil)
}
func ErrSessionError(msg string) *DomainError {
	return NewDomainError(DomainSessionError, defaultMsg(msg, "Session is in error state."), false, nil)
}
func ErrSessionBusy(msg string, retryable bool) *DomainError {
	return NewDomainError(DomainSessionBusy, defaultMsg(msg, "Session is busy."), retryable, nil)
}
func ErrTurnNotFound(msg string) *DomainError {
	return NewDomainError(DomainTurnNotFound, defaultMsg(msg, "Turn not found."), false, nil)
}
func ErrInteractionNotFound(msg string) *DomainError {
	return NewDomainError(DomainInteractionNotFound, defaultMsg(msg, "Interaction not found."), false, nil)
}
func ErrInteractionActionNotFound(msg string) *DomainError {
	return NewDomainError(DomainInteractionActionNotFound, defaultMsg(msg, "Interaction action not found."), false, nil)
}
func ErrConfigRequired(msg string) *DomainError {
	return NewDomainError(DomainConfigRequired, defaultMsg(msg, "Required config option missing."), false, nil)
}
func ErrConfigValueInvalid(msg string) *DomainError {
	return NewDomainError(DomainConfigValueInvalid, defaultMsg(msg, "Invalid config value."), false, nil)
}
func ErrConfigBindingInvalid(msg string) *DomainError {
	return NewDomainError(DomainConfigBindingInvalid, defaultMsg(msg, "Invalid config binding."), false, nil)
}
func ErrNativeSessionNotFound(msg string) *DomainError {
	return NewDomainError(DomainNativeSessionNotFound, defaultMsg(msg, "Native session not found."), false, nil)
}
func ErrSidechatUnavailable(msg string) *DomainError {
	return NewDomainError(DomainSidechatUnavailable, defaultMsg(msg, "Side Chat is unavailable."), false, nil)
}
func ErrForkBoundaryUnavailable(msg string) *DomainError {
	return NewDomainError(DomainForkBoundaryUnavailable, defaultMsg(msg, "Fork boundary is unavailable."), false, nil)
}
func ErrConflict(msg string) *DomainError {
	return NewDomainError(DomainConflict, defaultMsg(msg, "Conflict."), false, nil)
}
func ErrRuntimeUnavailable(msg string, retryable bool) *DomainError {
	return NewDomainError(DomainRuntimeUnavailable, defaultMsg(msg, "Runtime is unavailable."), retryable, nil)
}
func ErrRuntimeAuthRequired(msg string) *DomainError {
	return NewDomainError(DomainRuntimeAuthRequired, defaultMsg(msg, "Runtime authentication required."), false, nil)
}
func ErrRuntimeError(msg string, retryable bool) *DomainError {
	return NewDomainError(DomainRuntimeError, defaultMsg(msg, "Runtime error."), retryable, nil)
}
func ErrCancelled(msg string) *DomainError {
	return NewDomainError(DomainCancelled, defaultMsg(msg, "Operation cancelled."), false, nil)
}
func ErrInternal(msg string) *DomainError {
	return NewDomainError(DomainInternal, defaultMsg(msg, "Internal error."), false, nil)
}

func defaultMsg(msg, fallback string) string {
	if msg == "" {
		return fallback
	}
	return msg
}

// ErrorMapper maps arbitrary Go errors to wire JSONRPCErrorObject values.
type ErrorMapper func(err error) JSONRPCErrorObject

// DefaultErrorMapper converts WireRequestError, DomainError, or generic errors.
func DefaultErrorMapper(err error) JSONRPCErrorObject {
	if err == nil {
		return JSONRPCErrorObject{Code: CodeInternalError, Message: "Unknown error."}
	}
	var wireErr *WireRequestError
	if errors.As(err, &wireErr) {
		return JSONRPCErrorObject{
			Code:    wireErr.Code,
			Message: RedactSensitiveText(wireErr.Message),
		}
	}
	var domErr *DomainError
	if errors.As(err, &domErr) {
		return domErr.ToJSONRPC()
	}
	return NewDomainError(DomainInternal, err.Error(), false, nil).ToJSONRPC()
}
