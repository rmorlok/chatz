package agent

import (
	"context"
	"slices"
	"sync/atomic"
	"time"
)

// Script describes a single model invocation. FirstTokenDelay simulates
// waiting for the provider before any output is available. With no chunks,
// Err fails the call to Stream itself. Otherwise Err ends the stream after
// the last chunk, allowing tests to distinguish a failure after a preview.
type Script struct {
	FirstTokenDelay time.Duration
	Chunks          []Chunk
	Err             error
}

// Chunk emits Text after a receive from Wait or a close of that channel.
// A nil Wait releases the chunk immediately. An empty Text lets a script
// pause without emitting a delta.
type Chunk struct {
	Text string
	Wait <-chan struct{}
}

// Scripted is a text-only model for local runs and recovery tests.
// Concurrent calls claim scripts in invocation order, so a paused stream
// never holds up another call. No requests or generated text are recorded.
type Scripted struct {
	scripts []Script
	calls   atomic.Int64
}

// NewScripted copies the scripts and their chunks, leaving the caller in
// control of the pause channels. Once the scripts run out, the final one
// repeats. With no scripts the model returns a fixed two-chunk answer.
func NewScripted(scripts ...Script) *Scripted {
	scripts = slices.Clone(scripts)
	for i := range scripts {
		scripts[i].Chunks = slices.Clone(scripts[i].Chunks)
	}
	return &Scripted{scripts: scripts}
}

// Calls counts Stream invocations, including those that failed to start.
func (m *Scripted) Calls() int {
	return int(m.calls.Load())
}

// Stream claims a script before returning the iterator. Tests can check
// call counts even when a worker exits before consuming its first chunk.
func (m *Scripted) Stream(ctx context.Context, _ Request) (Stream, error) {
	index := int(m.calls.Add(1) - 1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var script Script
	if len(m.scripts) == 0 {
		script.Chunks = []Chunk{{Text: "This is "}, {Text: "a scripted response."}}
	} else {
		script = m.scripts[min(index, len(m.scripts)-1)]
	}
	if len(script.Chunks) == 0 && script.Err != nil {
		return nil, script.Err
	}

	// Run on the reader's goroutine. Stopping iteration immediately frees
	// the reader without leaving a producer waiting on a later pause.
	return func(yield func(string, error) bool) {
		if err := script.play(ctx, yield); err != nil {
			yield("", err)
		}
	}, nil
}

// play emits the scripted text until completion, failure, cancellation or
// early exit by the consumer. Both the initial wait and each pause honor
// cancellation so the activity can stop even if no token has arrived.
func (s Script) play(ctx context.Context, yield func(string, error) bool) error {
	if s.FirstTokenDelay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.FirstTokenDelay):
		}
	}
	for _, chunk := range s.Chunks {
		if chunk.Wait != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-chunk.Wait:
			}
		}
		// Cancellation may coincide with release or occur between chunks.
		if err := ctx.Err(); err != nil {
			return err
		}
		if chunk.Text != "" && !yield(chunk.Text, nil) {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Err
}
