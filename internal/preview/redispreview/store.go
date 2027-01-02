// Package redispreview stores disposable chat previews and a short replay
// window in Redis. It never submits work or reads the saved conversation.
package redispreview

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

const (
	emptyCursor   = "0-0"
	maxDraftBytes = 64 << 10
	maxFrameBytes = 128 << 10
)

// Store uses the supplied connection pool. The API isolates blocking reads
// from snapshots by giving each its own Store. The caller owns the client
// and must enable context deadlines and disable retries of ambiguous appends.
type Store struct {
	client              *redis.Client
	maxLen              int64
	draftTTL, streamTTL time.Duration
}

// New retains at most 512 events per conversation. Drafts disappear after
// two quiet minutes. The stream outlives the draft so a reader can detect
// that its provisional text is no longer available.
func New(client *redis.Client) *Store {
	return &Store{
		client: client, maxLen: 512,
		draftTTL: 2 * time.Minute, streamTTL: 10 * time.Minute,
	}
}

// streamKey uses the same Redis hash tag as all drafts in the conversation.
func streamKey(conversation id.ID) string {
	return "chatz:events:{" + conversation.String() + "}"
}

// draftKey scopes a draft to one running turn across its model attempts.
func draftKey(scope preview.Scope) string {
	return "chatz:draft:{" + scope.ConversationID.String() + "}:" + scope.TurnID.String()
}

//go:embed publish.lua
var publishSource string

// publishScript runs the generation check, append and draft change together
// so a late worker cannot delete a newer draft between a read and a write.
var publishScript = redis.NewScript(publishSource)

// Publish implements preview.Publisher. Only the public frame goes into
// the stream. Full accumulated text belongs in the single replaceable draft.
// A rejected write tells the producer to repair with a full reset. Redis
// errors must never prevent the model activity from saving its answer.
func (s *Store) Publish(ctx context.Context, u preview.Update) error {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()

	f := u.Data
	if err := u.ConversationID.ValidatePrefix(id.PrefixConversation); err != nil {
		return err
	}
	var parent, text string
	if u.Draft != nil {
		parent, text = u.Draft.ParentID.String(), u.Draft.Text
	}
	if len(text) > maxDraftBytes || !strings.HasSuffix(text, f.Event.Delta) {
		return errors.New("invalid preview text")
	}
	frame, err := json.Marshal(u)
	if err != nil || len(frame) > maxFrameBytes {
		return errors.New("invalid preview frame")
	}

	// A queued status can precede admission and has no draft. The script
	// only accesses the second key for a segment carrying a generation ID.
	scope := preview.Scope{ConversationID: u.ConversationID, TurnID: f.TurnID}
	result, err := publishScript.Run(ctx, s.client, []string{streamKey(u.ConversationID), draftKey(scope)},
		s.maxLen, s.streamTTL.Milliseconds(), s.draftTTL.Milliseconds(),
		frame, f.Event.Type, f.TurnID.String(), f.GenerationID.String(), u.AttemptOrder,
		f.BranchID.String(), f.Event.MessageID.String(), parent, text, len(text)-len(f.Event.Delta),
	).Int()
	if err != nil {
		return err
	}
	if result == 0 {
		return errors.New("preview baseline changed")
	}
	return nil
}
