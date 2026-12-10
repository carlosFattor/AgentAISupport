package catalog

import "github.com/carlosFattor/AgentAISupport/internal/identity"

// kindError carries a message written for the caller while matching one of the
// shared error kinds, which the tool layer maps to machine-readable codes.
type kindError struct {
	kind error
	msg  string
}

func (e *kindError) Error() string        { return e.msg }
func (e *kindError) Is(target error) bool { return target == e.kind }

// NotFound reports a missing or unreachable resource.
func NotFound(what string) error { return &kindError{identity.ErrNotFound, what + " not found"} }

// Conflict reports a state that forbids the request.
func Conflict(msg string) error { return &kindError{identity.ErrConflict, msg} }

// Invalid reports a request that cannot be honored as written.
func Invalid(msg string) error { return &kindError{identity.ErrInvalidArgument, msg} }
