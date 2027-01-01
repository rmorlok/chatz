package answer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/preview"
)

// TestConsumePreviewTiming checks first content, a deadline during a
// provider pause, and the final flush without sleeping in real time.
func TestConsumePreviewTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		start := time.Now()
		var sent recorder
		var times []time.Duration
		sink := publishFunc(func(ctx context.Context, u preview.Update) error {
			times = append(times, time.Since(start))
			return sent.Publish(ctx, u)
		})
		g := Start(ctx, sink, database.AssistantSegment{})

		// The third token arrives halfway through the second token's
		// deadline. The provider then pauses across that deadline.
		err := g.Consume(ctx, func(yield func(string, error) bool) {
			yield("", nil)
			yield("one", nil)
			yield(" two", nil)
			time.Sleep(previewDelay / 2)
			yield(" three", nil)
			time.Sleep(previewDelay)
			yield(" four", nil)
		})
		require.NoError(t, err)

		// The start and first content share a timestamp. The pending
		// batch flushes before the final token, which flushes at EOF.
		require.Equal(t, []time.Duration{0, 0, previewDelay, previewDelay * 3 / 2}, times)
		require.Equal(t, recorder{
			g.live.Start(),
			g.live.Content("one", "one"),
			g.live.Content(" two three", "one two three"),
			g.live.Content(" four", "one two three four"),
		}, sent)
		require.Equal(t, "one two three four", g.text.String())
	})
}

// TestConsumePreviewSize bounds batching during a burst of small tokens.
func TestConsumePreviewSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var sent recorder
		g := Start(ctx, &sent, database.AssistantSegment{})

		// Produce a full batch, then leave one byte free before a token
		// that needs two bytes. No time passes between tokens.
		err := g.Consume(ctx, func(yield func(string, error) bool) {
			yield("first", nil)
			for range 2*previewBytes - 1 {
				yield("x", nil)
			}
			yield("é", nil)
		})
		require.NoError(t, err)

		// The last token belongs entirely to the next batch.
		require.Len(t, sent, 5)
		require.Equal(t, strings.Repeat("x", previewBytes), sent[2].Data.Event.Delta)
		require.Equal(t, strings.Repeat("x", previewBytes-1), sent[3].Data.Event.Delta)
		require.Equal(t, "é", sent[4].Data.Event.Delta)
		require.Equal(t, "first"+strings.Repeat("x", 2*previewBytes-1)+"é", g.text.String())
	})
}

// TestConsumeCancellation ensures the provider has unwound when Consume
// returns, even if it was blocked before producing its first token.
func TestConsumeCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g := Start(ctx, nil, database.AssistantSegment{})
		stopped := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			result <- g.Consume(ctx, func(func(string, error) bool) {
				defer close(stopped)
				<-ctx.Done()
			})
		}()

		// Cancel only once the provider is waiting for input.
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		select {
		case <-stopped:
		default:
			t.Fatal("provider is still running")
		}

		// A Stop can also arrive between opening the stream and starting
		// its iterator. Allow the adapter to run its cleanup in that case.
		var closed bool
		err := g.Consume(ctx, func(yield func(string, error) bool) {
			defer func() { closed = true }()
			yield("late", nil)
		})
		require.ErrorIs(t, err, context.Canceled)
		require.True(t, closed)
		require.Empty(t, g.text.String())
	})
}

// TestConsumeFailure rejects empty responses, propagates terminal errors
// for retry classification and contains provider panics in the reader.
func TestConsumeFailure(t *testing.T) {
	ctx := t.Context()
	for _, text := range []string{"", "  \n"} {
		g := Start(ctx, nil, database.AssistantSegment{})
		err := g.Consume(ctx, func(yield func(string, error) bool) { yield(text, nil) })
		require.ErrorIs(t, err, ErrEmptyResponse)
	}

	// A previewed prefix is insufficient to declare the attempt successful.
	failure := errors.New("connection lost")
	model := agent.NewScripted(agent.Script{Chunks: []agent.Chunk{{Text: "partial"}}, Err: failure})
	stream, err := model.Stream(ctx, agent.Request{})
	require.NoError(t, err)
	g := Start(ctx, nil, database.AssistantSegment{})
	require.ErrorIs(t, g.Consume(ctx, stream), failure)

	// Providers may include sensitive values in panic strings.
	g = Start(ctx, nil, database.AssistantSegment{})
	err = g.Consume(ctx, func(func(string, error) bool) { panic("private provider data") })
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
}
