package agent

import (
	"errors"
	"slices"

	"github.com/rmorlok/chatz/internal/database"
)

// ErrInputTooLarge rejects the latest message before any model call.
// The caller can show this reason without including the user's text.
var ErrInputTooLarge = errors.New("input too long for this assistant, please shorten it and try again")

const (
	omittedNotice = "Some earlier messages were left out of the context for this answer."
	stoppedMarker = "\n[Answer interrupted by the user]"
)

// messageCost is v1's conservative local estimate, independent of a
// provider tokenizer. Count one unit per UTF-8 byte and eight per message
// for role and framing. No text is cut at a byte or token boundary.
func messageCost(text string) int {
	return len(text) + 8
}

// prepare builds one stateless request. Keep the system prompt and the
// latest instructions intact, then spend any remaining input capacity on
// the most recent exchanges. The notice belongs to the caller's UI.
func (d Definition) prepare(history database.ModelHistory) (Request, string, error) {
	messages := history.Messages
	end := len(messages)
	if end == 0 || !isInput(messages[end-1]) {
		return Request{}, "", database.ErrInvalidConversation
	}

	// Start with the unanswered instructions. Each older exchange consists
	// of one or more consecutive user messages followed by an answer.
	remaining := d.spec.contextTokens - d.spec.outputTokens - messageCost(d.system)
	omitted := history.Omitted
	var prompt []Message
	for end > 0 {
		latest := end == len(messages)
		var answer string
		cost := 0
		if !latest {
			end--
			// An earlier turn may have ended without saving any answer.
			// Its input must not become part of the current instruction.
			if messages[end].Role != "assistant" {
				omitted = true
				continue
			}
			answer = answerText(messages[end])
			cost = messageCost(answer)
		}

		// Count consecutive instructions from one turn together so a limit
		// can never separate a clarification from the question it modifies.
		inputEnd := end
		for end > 0 && isInput(messages[end-1]) && messages[end-1].TurnID == messages[inputEnd-1].TurnID {
			end--
			cost += messageCost(messages[end].Content)
		}
		if !latest && (answer == "" || inputEnd == end) {
			// A failed draft or an answer whose input lies outside the
			// bounded history cannot form an exchange.
			omitted = true
			continue
		}

		// Never trim the current request or backfill with smaller, older
		// exchanges after the first one that exceeds either limit.
		if cost > remaining || len(messages)-end > d.spec.maxMessages {
			if latest {
				return Request{}, "", ErrInputTooLarge
			}
			omitted = true
			break
		}
		remaining -= cost

		// Collect newest first, then reverse once into transcript order.
		if !latest {
			prompt = append(prompt, Message{Role: "assistant", Text: answer})
		}
		for i := inputEnd - 1; i >= end; i-- {
			prompt = append(prompt, Message{Role: "user", Text: messages[i].Content})
		}
	}
	slices.Reverse(prompt)

	var notice string
	if omitted {
		notice = omittedNotice
	}
	return Request{
		Model:           d.spec.model,
		System:          d.system,
		Messages:        prompt,
		MaxOutputTokens: d.spec.outputTokens,
	}, notice, nil
}

// answerText marks stopped output in the model's copy of the transcript.
// Explicit retries start at the answer's parent. Any older failed drafts
// that are still ancestors also stay out of the prompt.
func answerText(m database.ModelMessage) string {
	switch m.Disposition {
	case "complete":
		return m.Content
	case "stopped":
		return m.Content + stoppedMarker
	}
	return ""
}

// isInput admits only user instructions already promoted to the transcript.
func isInput(m database.ModelMessage) bool {
	return m.Role == "user" && m.Disposition == "complete"
}
