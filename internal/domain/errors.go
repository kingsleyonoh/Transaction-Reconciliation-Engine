package domain

import "errors"

// ErrValidation marks client input validation errors.
var ErrValidation = errors.New("validation error")

// ErrInternal marks internal/infrastructure failures that must not leak raw details to callers.
var ErrInternal = errors.New("internal error")

// ValidationError wraps a user-safe validation failure message.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

func (e *ValidationError) Unwrap() error {
	return ErrValidation
}

// NewValidationError creates a typed ValidationError.
func NewValidationError(msg string) error {
	return &ValidationError{Message: msg}
}

// InternalError wraps an infrastructure/database error so HTTP handlers never leak raw details.
type InternalError struct {
	Op  string
	Err error
}

func (e *InternalError) Error() string {
	if e.Err == nil {
		return e.Op
	}
	return e.Op + ": " + RedactSecrets(e.Err.Error())
}

func (e *InternalError) Unwrap() error {
	return ErrInternal
}

// NewInternalError creates a typed InternalError with secret-sanitized error output.
func NewInternalError(op string, err error) error {
	return &InternalError{Op: op, Err: err}
}
