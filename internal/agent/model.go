package agent

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/rmorlok/chatz/internal/database"
)

// ErrInvalidCredentials and ErrUnsupportedModel mark configuration errors
// that retrying the same request cannot fix. Adapters may wrap these at
// setup or during streaming. Raw diagnostics stay inside the worker.
var (
	ErrInvalidCredentials = errors.New("invalid model credentials")
	ErrUnsupportedModel   = errors.New("unsupported model")
)

// RetryHint lets an adapter pass along a provider's requested delay on a
// transient error. Nonpositive delays leave the default backoff in place.
type RetryHint interface {
	error
	RetryAfter() time.Duration
}

// Model performs one stateless round. Implementations must disable provider
// storage, conversation reuse and all tools. Return setup errors directly.
// The caller owns the context for the lifetime of the stream. Observe
// cancellation during setup and iteration and close resources on return.
type Model interface {
	Stream(context.Context, Request) (Stream, error)
}

// Stream yields text deltas until successful exhaustion or a single final
// error with empty text. A consumer can break early to stop reading.
type Stream = iter.Seq2[string, error]

// Request is the complete input for this round. There is no previous
// provider response ID, tool list or client-supplied configuration.
type Request struct {
	Model           string
	System          string
	Messages        []Message
	MaxOutputTokens int
}

// Message carries only committed user or assistant text in transcript order.
type Message struct {
	Role string
	Text string
}

// Response separates the user-facing context notice from generated text.
// Display Notice when present. Only Text belongs in the saved answer.
type Response struct {
	Notice string
	Text   Stream
}

// Stream rebuilds the prompt on every attempt from an authorized turn.
// The database transaction is over before the provider starts. Keep the
// request and returned stream inside the activity, out of workflow history.
func (d Definition) Stream(
	ctx context.Context,
	store *database.Conversations,
	scope database.TurnScope,
	model Model,
) (Response, error) {
	if d.ref.Version == "" {
		return Response{}, ErrVersionUnavailable
	}

	// Read one extra ancestor so a limit in the middle of consecutive user
	// instructions is detectable. Never send the extra row to the model.
	history, err := store.ModelHistory(ctx, scope, d.spec.maxMessages+1)
	if err != nil {
		return Response{}, err
	}
	request, notice, err := d.prepare(history)
	if err != nil {
		return Response{}, err
	}

	text, err := model.Stream(ctx, request)
	if err != nil {
		return Response{}, err
	}
	return Response{Notice: notice, Text: text}, nil
}
