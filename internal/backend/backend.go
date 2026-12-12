// Package backend defines the interface every harness backend implements, the typed
// errors they return, and the registry that routes a model id to a backend.
package backend

import (
	"context"
	"errors"
	"fmt"

	"github.com/ankraio/harness-wrapper/internal/conversation"
)

// Backend answers completion requests through one harness or API.
type Backend interface {
	// Name is the model id prefix that selects this backend, for example "claude-code".
	Name() string
	// Complete runs one request to completion.
	Complete(ctx context.Context, request conversation.Request) (conversation.Completion, error)
	// Ready reports whether the backend can serve requests now.
	Ready(ctx context.Context) error
	// Models lists the backend-local model ids it advertises.
	Models(ctx context.Context) []string
}

// StreamingBackend is a backend whose upstream streams natively. Emit is called for each
// delta in order; the returned completion carries the final finish reason and usage.
type StreamingBackend interface {
	Backend
	Stream(ctx context.Context, request conversation.Request, emit func(conversation.Delta) error) (conversation.Completion, error)
}

// ErrorKind classifies a backend failure so the server can pick a status code.
type ErrorKind string

// Error kinds.
const (
	// KindInvalidRequest is a client error the backend detected (HTTP 400).
	KindInvalidRequest ErrorKind = "invalid_request_error"
	// KindUpstreamAuthentication is a credential the upstream provider rejected (HTTP 502).
	KindUpstreamAuthentication ErrorKind = "upstream_authentication_error"
	// KindUpstream is any other upstream failure (HTTP 502).
	KindUpstream ErrorKind = "upstream_error"
	// KindInvalidOutput is output that broke the structured protocol after the retry (HTTP 502).
	KindInvalidOutput ErrorKind = "invalid_upstream_output"
	// KindTimeout is a run that exceeded its deadline (HTTP 504).
	KindTimeout ErrorKind = "timeout_error"
	// KindOverloaded is a backend whose concurrency limit stayed full (HTTP 503).
	KindOverloaded ErrorKind = "overloaded_error"
)

// Error is a classified backend failure. Message is safe to return to the client: it
// never contains prompts, and credentials are redacted before it is built.
type Error struct {
	Kind    ErrorKind
	Message string
}

func (failure *Error) Error() string {
	return fmt.Sprintf("%s: %s", failure.Kind, failure.Message)
}

// NewError builds a classified error.
func NewError(kind ErrorKind, format string, arguments ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, arguments...)}
}

// AsError extracts a classified error, mapping context errors to KindTimeout and anything
// else to KindUpstream.
func AsError(failure error) *Error {
	var classified *Error
	if errors.As(failure, &classified) {
		return classified
	}
	if errors.Is(failure, context.DeadlineExceeded) {
		return NewError(KindTimeout, "the request exceeded its time limit")
	}
	if errors.Is(failure, context.Canceled) {
		return NewError(KindTimeout, "the request was cancelled")
	}
	return NewError(KindUpstream, "the backend failed")
}
