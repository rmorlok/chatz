package answer

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rmorlok/chatz/internal/agent"
)

const (
	previewDelay = 50 * time.Millisecond
	previewBytes = 1024
)

// ErrEmptyResponse distinguishes a stream that ended successfully without
// usable text from a provider or storage failure. Do not save an empty answer.
var ErrEmptyResponse = errors.New("the model returned no text")

// Consume buffers one model attempt and publishes best-effort previews.
// Pass the same context used to open the stream so cancellation interrupts
// the provider even before the first token. Only call Save after success.
func (g *Generation) Consume(ctx context.Context, stream agent.Stream) error {
	// Reading the next token can block while a preview is due. Keep one
	// reader with no extra backlog and let this goroutine own Generation.
	// Even if cancelled during setup, enter the iterator so it can close
	// resources acquired before the stream was returned.
	// Closing deltas makes streamErr visible and joins the reader on every
	// return path, including cancellation.
	deltas := make(chan string)
	var streamErr error
	go func() {
		defer close(deltas)
		streamErr = readStream(ctx, stream, deltas)
	}()

	var pending strings.Builder
	var deadline <-chan time.Time
	flush := func() {
		g.Append(ctx, pending.String())
		pending.Reset()
		deadline = nil
	}
	for {
		select {
		case <-deadline:
			flush()
		case delta, open := <-deltas:
			if !open {
				if err := ctx.Err(); err != nil {
					return err
				}
				if streamErr != nil {
					return streamErr
				}
				flush()
				if strings.TrimSpace(g.text.String()) == "" {
					return ErrEmptyResponse
				}
				return ctx.Err()
			}

			// Show the first content immediately. Without a publisher the
			// generation can accumulate every delta directly.
			if g.text.Len() == 0 || g.sink == nil {
				g.Append(ctx, delta)
				continue
			}
			// Keep coalesced batches within budget. An oversized provider
			// delta travels alone so we never split a UTF-8 character.
			if pending.Len() > 0 && pending.Len()+len(delta) > previewBytes {
				flush()
			}
			pending.WriteString(delta)
			if pending.Len() >= previewBytes {
				flush()
			} else if deadline == nil {
				// Start the clock on the first buffered delta. Resetting
				// it on each token would starve a steady trickle.
				deadline = time.After(previewDelay)
			}
		}
	}
}

// readStream forwards nonempty deltas until exhaustion or the first error.
// A provider panic on this goroutine must not crash the worker or expose
// provider diagnostics to Temporal.
func readStream(ctx context.Context, stream agent.Stream, deltas chan<- string) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("model stream failed")
		}
	}()
	for text, err := range stream {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if text != "" {
			select {
			case deltas <- text:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}
