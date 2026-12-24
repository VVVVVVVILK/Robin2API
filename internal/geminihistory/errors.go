package geminihistory

import (
	"errors"
	"fmt"
	"time"
)

// Error is the standard classified adapter error. RetryAfter is meaningful for
// temporary and rate-limited failures; timeout-unknown is not directly
// retryable because it must be rechecked first.
type Error struct {
	kind       ErrorKind
	message    string
	retryAfter time.Duration
}

func NewError(kind ErrorKind, message string, retryAfter time.Duration) *Error {
	if retryAfter < 0 {
		retryAfter = 0
	}
	return &Error{kind: kind, message: message, retryAfter: retryAfter}
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.message == "" {
		return string(e.kind)
	}
	return fmt.Sprintf("%s: %s", e.kind, e.message)
}

func (e *Error) Kind() ErrorKind {
	if e == nil {
		return ErrContractViolation
	}
	return e.kind
}

func (e *Error) Retryable() bool {
	if e == nil {
		return false
	}
	return e.kind == ErrTemporary || e.kind == ErrRateLimited
}

func (e *Error) RetryAfter() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryAfter
}

func classifiedError(err error) AdapterError {
	if err == nil {
		return nil
	}
	var adapterErr AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr
	}
	return NewError(ErrContractViolation, "unclassified scripted adapter error", 0)
}

func contractError(format string, args ...any) *Error {
	return NewError(ErrContractViolation, fmt.Sprintf(format, args...), 0)
}

func identityError(format string, args ...any) *Error {
	return NewError(ErrIdentityMismatch, fmt.Sprintf(format, args...), 0)
}
