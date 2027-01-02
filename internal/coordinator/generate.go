package coordinator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/rmorlok/chatz/internal/agent"
	"github.com/rmorlok/chatz/internal/answer"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

const (
	heartbeatInterval = time.Second
	stepBudget        = 5 * time.Minute
)

// generateRequest pins the definition and the assistant message across
// Temporal attempts. A generation ID, in contrast, lives for one stream.
type generateRequest struct {
	Segment      database.AssistantSegment
	AgentVersion string
}

// generateResult identifies the committed answer. Prompts, provider output
// and the provisional generation never cross the activity boundary.
type generateResult struct {
	// Temporal encodes the result even on error. The zero ID cannot be
	// marshaled, so omit it to preserve the actual activity failure.
	MessageID id.ID `json:",omitempty"`
}

// attemptPublisher lets the transport reject a delayed start from a
// timed-out attempt, even if the provider opens its stream after a retry.
type attemptPublisher struct {
	preview.Publisher
	order string
}

// Publish adds the server's attempt order to internal routing data.
func (p attemptPublisher) Publish(ctx context.Context, u preview.Update) error {
	u.AttemptOrder = p.order
	return p.Publisher.Publish(ctx, u)
}

// Generate runs one attempt. Temporal delivers cancellation in heartbeat
// responses, so waiting for the first token to start beating could leave a
// blocked provider running until timeout. Send no heartbeat details.
func (a *activities) Generate(ctx context.Context, req generateRequest) (result generateResult, err error) {
	activity.RecordHeartbeat(ctx)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				activity.RecordHeartbeat(ctx)
			}
		}
	}()
	defer func() {
		cancel()
		<-done
		// An adapter panic during setup can contain raw provider data.
		// The iterator has the same safeguard on its reader goroutine.
		if recover() != nil {
			err = temporal.NewApplicationError("model unavailable", "ModelUnavailable")
		}
	}()
	// Activities share a worker, but each stream needs its own ordering
	// hint. Keep the original publisher unchanged for concurrent turns.
	attempt := *a
	if a.publisher != nil {
		// Retries can share a timestamp. Fixed widths make string order
		// match schedule order and then the server's retry count.
		info := activity.GetInfo(ctx)
		order := fmt.Sprintf("%020d-%010d", info.ScheduledTime.UnixNano(), info.Attempt)
		attempt.publisher = attemptPublisher{a.publisher, order}
	}
	return attempt.generate(ctx, req)
}

// generate checks the reservation, streams one answer and commits only
// complete text. Every exit goes through a safe error or a message ID.
func (a *activities) generate(ctx context.Context, req generateRequest) (generateResult, error) {
	s := req.Segment
	result := generateResult{MessageID: s.MessageID}
	scope := turnPreview(s)

	// A worker may have committed and then lost its acknowledgement.
	// Check before resolving the pin or making another billable call.
	saved, err := a.store.AssistantSaved(ctx, s)
	if err != nil {
		return generateResult{}, activityError(err)
	}
	if saved {
		preview.Notify(ctx, a.publisher, scope.Refresh())
		return result, nil
	}

	// Finish activities already dispatched by the previous coordinator
	// with their original behavior. New turns always pin a real definition.
	if req.AgentVersion == stubVersion {
		g := answer.Start(ctx, a.publisher, s)
		g.Append(ctx, "This is a stub response.")
		return result, activityError(g.Save(ctx, a.store))
	}

	def, err := agent.Resolve(agent.Ref{Name: agent.Assistant, Version: req.AgentVersion})
	if err != nil {
		return generateResult{}, modelError(err)
	}
	// Rebuild the authorized prompt from committed ancestry on each
	// attempt. Stream releases the database before calling the provider.
	response, err := def.Stream(ctx, a.store, s.TurnScope, a.model)
	if err != nil {
		return generateResult{}, modelError(err)
	}
	if response.Notice != "" {
		notice := scope.Status("context_omitted")
		notice.Data.Event.Message = response.Notice
		preview.Notify(ctx, a.publisher, notice)
	}

	// Start gives the replacement a fresh preview ID and an empty buffer.
	// Consume has neither a database handle nor a workflow signal channel.
	g := answer.Start(ctx, a.publisher, s)
	if err := g.Consume(ctx, response.Text); err != nil {
		g.Discard(ctx)
		return generateResult{}, modelError(err)
	}

	// Preserve the completed buffer across a brief storage outage. Save
	// rechecks the reservation under lock, including an ambiguous commit.
	// Longer failures go back to Temporal's bounded attempt policy.
	err = g.Save(ctx, a.store)
	if err != nil && !conversationChanged(err) {
		select {
		case <-ctx.Done():
			return generateResult{}, activityError(ctx.Err())
		case <-time.After(time.Second):
			err = g.Save(ctx, a.store)
		}
	}
	if err != nil {
		return generateResult{}, activityError(err)
	}
	return result, nil
}

// modelError classifies setup and stream errors without retaining their
// messages, causes or bodies. Only a duration can cross from an adapter.
// Temporal owns retries, including the backoff when there is no hint.
func modelError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), conversationChanged(err):
		return activityError(err)
	case errors.Is(err, agent.ErrVersionUnavailable):
		return temporal.NewNonRetryableApplicationError("agent version unavailable", "AgentVersionUnavailable", nil)
	case errors.Is(err, agent.ErrInvalidCredentials):
		return temporal.NewNonRetryableApplicationError("invalid model credentials", "InvalidCredentials", nil)
	case errors.Is(err, agent.ErrUnsupportedModel):
		return temporal.NewNonRetryableApplicationError("unsupported model", "UnsupportedModel", nil)
	case errors.Is(err, agent.ErrInputTooLarge):
		return temporal.NewNonRetryableApplicationError("input too long", "InputTooLarge", nil)
	case errors.Is(err, answer.ErrEmptyResponse):
		return temporal.NewNonRetryableApplicationError("empty answer", "EmptyResponse", nil)
	}

	var options temporal.ApplicationErrorOptions
	var hint agent.RetryHint
	if errors.As(err, &hint) {
		// Never shorten a provider's delay to fit the budget. The schedule
		// deadline still applies when earlier attempts used part of it.
		delay := hint.RetryAfter()
		if delay >= stepBudget {
			options.NonRetryable = true
		} else if delay > 0 {
			options.NextRetryDelay = delay
		}
	}
	return temporal.NewApplicationErrorWithOptions("model unavailable", "ModelUnavailable", options)
}
