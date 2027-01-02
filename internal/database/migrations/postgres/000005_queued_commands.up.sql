-- Both the sidebar and the coordinator look up outstanding work in
-- conversation order. Completed commands remain available for replay
-- without growing the index used by these frequent reads.
CREATE INDEX queued_commands ON conversation_commands (conversation_id, command_seq)
    WHERE disposition IN ('pending', 'queued');
