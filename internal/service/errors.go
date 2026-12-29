package service

import "errors"

// Stable machine-readable error codes shared by CLI stderr formatting and callers.
const (
	CodeNotFound          = "not_found"
	CodeNotRunning        = "not_running"
	CodeAmbiguous         = "ambiguous"
	CodeAlreadyExists     = "already_exists"
	CodeInvalidRequest    = "invalid_request"
	CodeTimeout           = "timeout"
	CodeResourceExhausted = "resource_exhausted"
	CodePermissionDenied  = "permission_denied"
	CodeInvalidMetadata   = "invalid_metadata"
	CodeUnreachable       = "unreachable"
	CodeInternal          = "internal"
)

// Error pairs a stable machine-readable code with a human-readable message.
type Error struct {
	Code    string
	Message string
	Err     error
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) ErrorCode() string { return e.Code }

// ErrorCode extracts a stable error code from any error implementing ErrorCode() string.
func ErrorCode(err error) string {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}
