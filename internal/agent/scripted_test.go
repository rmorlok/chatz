package agent

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// scriptedEvent preserves chunk boundaries and terminal errors for assertions.
type scriptedEvent struct {
	text string
	err  error
}

// readScripted records the entire stream, including any unexpected output
// following a terminal error.
func readScripted(stream Stream) []scriptedEvent {
	var events []scriptedEvent
	for text, err := range stream {
		events = append(events, scriptedEvent{text, err})
	}
	return events
}

// TestScriptedRecovery exercises provider failures on both sides of the
// first token and a successful replacement attempt.
func TestScriptedRecovery(t *testing.T) {
	before, after := errors.New("unavailable"), errors.New("disconnected")
	scripts := []Script{
		{Err: before},
		{Chunks: []Chunk{{Text: "draft"}}, Err: after},
		{Chunks: []Chunk{{Text: "new"}, {Text: " answer"}}},
	}
	model := NewScripted(scripts...)
	// Mutating caller-owned slices must not change the recovery scenario.
	scripts[0].Err = nil
	scripts[1].Chunks[0].Text = "changed"

	// An unavailable provider can fail before handing the caller a stream.
	stream, err := model.Stream(t.Context(), Request{})
	require.ErrorIs(t, err, before)
	require.Nil(t, stream)
	require.Equal(t, 1, model.Calls())

	// An interrupted answer exposes its prefix before exactly one error.
	stream, err = model.Stream(t.Context(), Request{})
	require.NoError(t, err)
	require.Equal(t, []scriptedEvent{{text: "draft"}, {err: after}}, readScripted(stream))

	// Later calls repeat the final script without inheriting the draft.
	for range 2 {
		stream, err = model.Stream(t.Context(), Request{})
		require.NoError(t, err)
		require.Equal(t, []scriptedEvent{{text: "new"}, {text: " answer"}}, readScripted(stream))
	}
	require.Equal(t, 4, model.Calls())
}

// TestScriptedPauses controls first-token latency with virtual time and
// releases the rest of the answer only after another call has finished.
func TestScriptedPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		model := NewScripted(
			Script{FirstTokenDelay: time.Minute, Chunks: []Chunk{{Text: "one"}, {Text: " two", Wait: release}}},
			Script{Chunks: []Chunk{{Text: "other"}}},
		)
		first, err := model.Stream(t.Context(), Request{})
		require.NoError(t, err)
		events := make(chan scriptedEvent, 2)
		go func() {
			defer close(events)
			for text, err := range first {
				events <- scriptedEvent{text, err}
			}
		}()

		// Advance the fake clock to the first token. The second stays gated.
		synctest.Wait()
		require.Empty(t, events)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Len(t, events, 1)
		require.Equal(t, scriptedEvent{text: "one"}, <-events)

		// A paused consumer cannot block another invocation or claim its script.
		other, err := model.Stream(t.Context(), Request{})
		require.NoError(t, err)
		require.Equal(t, []scriptedEvent{{text: "other"}}, readScripted(other))
		require.Equal(t, 2, model.Calls())
		close(release)
		synctest.Wait()
		require.Equal(t, scriptedEvent{text: " two"}, <-events)
		_, open := <-events
		require.False(t, open)
	})
}

// TestScriptedCancellation checks cancellation during the initial delay and
// during a pause after partial output. Neither wait needs to expire.
func TestScriptedCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		model := NewScripted(
			Script{FirstTokenDelay: time.Hour, Chunks: []Chunk{{Text: "late"}}},
			Script{Chunks: []Chunk{{Text: "draft"}, {Text: "late", Wait: make(chan struct{})}}},
		)
		for _, want := range [][]scriptedEvent{
			{{err: context.Canceled}},
			{{text: "draft"}, {err: context.Canceled}},
		} {
			// Wait until iteration is blocked, then cancel without releasing it.
			ctx, cancel := context.WithCancel(t.Context())
			stream, err := model.Stream(ctx, Request{})
			require.NoError(t, err)
			start := time.Now()
			done := make(chan []scriptedEvent, 1)
			go func() { done <- readScripted(stream) }()
			synctest.Wait()
			cancel()
			require.Equal(t, want, <-done)
			require.Zero(t, time.Since(start))
		}

		// A caller that has already cancelled gets no stream at all.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		stream, err := model.Stream(ctx, Request{})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, stream)
	})
}

// TestScriptedEarlyExit ensures the iterator respects a consumer that stops
// after a single delta, even when a later error was scripted.
func TestScriptedEarlyExit(t *testing.T) {
	model := NewScripted(Script{Chunks: []Chunk{{Text: "first"}, {Text: "later"}}, Err: errors.New("late failure")})
	stream, err := model.Stream(t.Context(), Request{})
	require.NoError(t, err)

	// Any further call to yield after break would panic.
	var first string
	for text, err := range stream {
		require.NoError(t, err)
		first = text
		break
	}
	require.Equal(t, "first", first)
}
