package answer

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/database/dbtest"
	"github.com/rmorlok/chatz/internal/id"
	"github.com/rmorlok/chatz/internal/preview"
)

type publishFunc func(context.Context, preview.Update) error

func (f publishFunc) Publish(ctx context.Context, u preview.Update) error {
	return f(ctx, u)
}

func TestSaveDuringPreviewGap(t *testing.T) {
	db := dbtest.New(t)
	store := database.NewConversations(db, time.Now)
	for _, tc := range []struct {
		name                     string
		dropReset, competingSave bool
	}{
		{name: "repair before end"},
		{name: "refresh if repair fails", dropReset: true},
		{name: "never publish losing text", competingSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := runningSegment(t, db, store)
			var sent recorder
			sink := publishFunc(func(ctx context.Context, u preview.Update) error {
				if u.Data.Event.Type == "TEXT_MESSAGE_CONTENT" {
					return context.DeadlineExceeded
				}
				sent = append(sent, u)
				if tc.dropReset && u.Data.Event.Type == "TEXT_RESET" {
					return context.DeadlineExceeded
				}
				return nil
			})
			g := Start(ctx, sink, s)
			g.Append(ctx, "final answer")
			sent = nil
			if tc.competingSave {
				_, err := store.SaveAssistant(ctx, s, "another answer")
				require.NoError(t, err)
			}
			require.NoError(t, g.Save(ctx, store))
			switch {
			case tc.competingSave:
				require.Equal(t, recorder{g.live.Refresh()}, sent)
			case tc.dropReset:
				require.Equal(t, recorder{g.live.Reset("final answer"), g.live.Refresh()}, sent)
			default:
				require.Equal(t, recorder{g.live.Reset("final answer"), g.live.End(), g.live.Refresh()}, sent)
			}
		})
	}
}

func TestPreviewRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, before                    string
		loseStart, delivered, loseReset bool
	}{
		{name: "dropped delta", before: "Do "},
		{name: "lost acknowledgement", before: "Do not ", delivered: true},
		{name: "missing start", loseStart: true},
		{name: "dropped reset", before: "Do ", loseReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				s := database.AssistantSegment{MessageID: id.New(id.PrefixMessage), TurnScope: database.TurnScope{
					BranchID: id.New(id.PrefixBranch), TurnID: id.New(id.PrefixTurn),
				}}
				var visible, last string
				dropReset := tc.loseReset
				publish := func(ctx context.Context, u preview.Update) error {
					// The viewer only sees frame data. Draft.Text is private to the publisher.
					data, err := json.Marshal(u.Data)
					require.NoError(t, err)
					var frame struct {
						Event struct{ Type, Role, Text, Delta string }
					}
					require.NoError(t, json.Unmarshal(data, &frame))
					event := frame.Event
					fail := event.Delta == "not "
					if tc.loseStart {
						fail = event.Type == "TEXT_MESSAGE_START"
					}
					if fail && !tc.delivered {
						return context.DeadlineExceeded
					}
					if dropReset && event.Type == "TEXT_RESET" {
						dropReset = false
						return context.DeadlineExceeded
					}
					last = event.Type
					switch last {
					case "TEXT_RESET":
						require.Equal(t, "chatz", u.Name)
						require.Equal(t, "assistant", event.Role)
						visible = event.Text
					case "TEXT_MESSAGE_CONTENT":
						visible += event.Delta
					}
					if fail && tc.delivered {
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
				g := Start(ctx, publishFunc(publish), s)
				g.Append(ctx, "Do ")
				g.Append(ctx, "not ")
				g.Append(ctx, "ever ")
				require.Equal(t, tc.before, visible)
				time.Sleep(time.Second)
				g.Append(ctx, "delete it")
				want := "Do not ever delete it"
				if tc.loseReset {
					require.Equal(t, tc.before, visible)
					time.Sleep(time.Second)
					g.Append(ctx, " again")
					want += " again"
				}
				require.Equal(t, want, visible)
				require.Equal(t, "TEXT_RESET", last)
				g.Append(ctx, ".")
				require.Equal(t, "TEXT_MESSAGE_CONTENT", last)
				require.Equal(t, want+".", visible)
			})
		})
	}
}
