package workflow

import (
	"errors"
	"fmt"
)

// ErrorClass categorizes workflow failures into the 3-class deterministic taxonomy.
type ErrorClass string

const (
	// ErrorClassTransientInfra represents infrastructure hiccups (5xx/429/529, Docker OOM,
	// network reset) that retry with exponential backoff without consuming max_tier0_retries.
	ErrorClassTransientInfra ErrorClass = "transient_infra"

	// ErrorClassDeterministicGate represents deterministic build/lint/test/mutation failures
	// fed back to the agent up to quality.max_tier0_retries.
	ErrorClassDeterministicGate ErrorClass = "deterministic_gate"

	// ErrorClassTerminalPolicy represents policy/security/budget violations (protected_paths,
	// TOCTOU edit, budget cap, symlink/binary violation) that halt immediately with zero retries.
	ErrorClassTerminalPolicy ErrorClass = "terminal_policy"
)

// WorkflowError is a structured domain error carrying an ErrorClass and machine-readable Code.
type WorkflowError struct {
	Class   ErrorClass
	Code    string
	Message string
	Cause   error
}

// NewWorkflowError constructs a *WorkflowError with the given class, code, message, and optional cause.
func NewWorkflowError(class ErrorClass, code, message string, cause error) *WorkflowError {
	return &WorkflowError{
		Class:   class,
		Code:    code,
		Message: message,
		Cause:   cause,
	}
}

// Error implements the error interface.
func (e *WorkflowError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("[%s:%s] %s: %v", e.Class, e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("[%s:%s] %s", e.Class, e.Code, e.Message)
}

// Unwrap returns the underlying cause for errors.Is / errors.As.
func (e *WorkflowError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether target is a *WorkflowError with matching Class (and Code if non-empty).
func (e *WorkflowError) Is(target error) bool {
	var other *WorkflowError
	if !errors.As(target, &other) {
		return false
	}
	if other.Class != "" && e.Class != other.Class {
		return false
	}
	if other.Code != "" && e.Code != other.Code {
		return false
	}
	return true
}

// ClassifyError extracts the ErrorClass from err.
// Unclassified non-nil errors default fail-closed to ErrorClassTerminalPolicy.
func ClassifyError(err error) ErrorClass {
	if err == nil {
		return ""
	}
	var wfErr *WorkflowError
	if errors.As(err, &wfErr) {
		switch wfErr.Class {
		case ErrorClassTransientInfra, ErrorClassDeterministicGate, ErrorClassTerminalPolicy:
			return wfErr.Class
		default:
			return ErrorClassTerminalPolicy
		}
	}
	return ErrorClassTerminalPolicy
}

// ShouldRetryWithoutConsumingTier0 reports whether err is a transient_infra failure.
func ShouldRetryWithoutConsumingTier0(err error) bool {
	return ClassifyError(err) == ErrorClassTransientInfra
}

// ConsumesTier0Retry reports whether err is a deterministic_gate failure.
func ConsumesTier0Retry(err error) bool {
	return ClassifyError(err) == ErrorClassDeterministicGate
}

// IsTerminalPolicy reports whether err is a terminal_policy failure requiring immediate halt.
func IsTerminalPolicy(err error) bool {
	return ClassifyError(err) == ErrorClassTerminalPolicy
}
