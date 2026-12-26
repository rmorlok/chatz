-- A turn is the user-visible run on a branch. Temporal owns the work
-- inside it. Streaming drafts and replay cursors live only in Redis.
CREATE TABLE turns (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'trn_')),
    conversation_id resource_id NOT NULL,
    branch_id resource_id NOT NULL,
    input_head_id resource_id,
    state text NOT NULL CHECK (state IN ('running', 'stopping', 'complete', 'cancelled', 'interrupted', 'failed')),
    started_at timestamptz NOT NULL,
    ended_at timestamptz,
    reason text,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, branch_id, id),
    FOREIGN KEY (conversation_id, branch_id) REFERENCES branches(conversation_id, id),
    FOREIGN KEY (conversation_id, input_head_id) REFERENCES messages(conversation_id, id)
);
CREATE UNIQUE INDEX one_active_turn ON turns (conversation_id) WHERE state IN ('running', 'stopping');

-- A steering follow-up and the assistant segments it separates can all
-- belong to one turn. Allow promotion of the first user message before
-- inserting the turn that references it, both in the same transaction.
ALTER TABLE messages
    ADD COLUMN turn_id resource_id,
    ADD FOREIGN KEY (conversation_id, origin_branch_id, turn_id)
        REFERENCES turns(conversation_id, branch_id, id) DEFERRABLE INITIALLY DEFERRED;

-- Acknowledge a command when it is safe to show as queued, even if the
-- workflow is offline. Only the wake-up to Temporal requires redelivery.
CREATE TABLE conversation_commands (
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    command_seq bigint NOT NULL CHECK (command_seq > 0),
    command_id resource_id NOT NULL CHECK (starts_with(command_id, 'cmd_')),
    idempotency_key text COLLATE "C" NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 256),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    kind text NOT NULL CHECK (kind <> ''),
    target_ids jsonb NOT NULL DEFAULT '{}',
    receipt jsonb NOT NULL,
    disposition text NOT NULL DEFAULT 'pending' CHECK (disposition <> ''),
    applied_at timestamptz,
    next_delivery_at timestamptz NOT NULL,
    lease_until timestamptz,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (conversation_id, command_seq),
    UNIQUE (conversation_id, command_id),
    UNIQUE (conversation_id, idempotency_key)
);
CREATE INDEX inbox_pending ON conversation_commands (next_delivery_at, conversation_id, command_seq)
    WHERE applied_at IS NULL;

-- Reserve the message ID before the worker can determine its parent. Remove
-- this payload on promotion or cancellation while retaining the command receipt.
CREATE TABLE pending_inputs (
    conversation_id resource_id NOT NULL,
    command_seq bigint NOT NULL,
    message_id resource_id NOT NULL UNIQUE CHECK (starts_with(message_id, 'msg_')),
    client_message_id text COLLATE "C" NOT NULL CHECK (octet_length(client_message_id) BETWEEN 1 AND 256),
    branch_id resource_id NOT NULL,
    target_turn_id resource_id,
    expected_head_id resource_id,
    content text NOT NULL,
    disposition text NOT NULL DEFAULT 'queued' CHECK (disposition <> ''),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (conversation_id, command_seq),
    UNIQUE (conversation_id, client_message_id),
    FOREIGN KEY (conversation_id, command_seq) REFERENCES conversation_commands(conversation_id, command_seq),
    FOREIGN KEY (conversation_id, branch_id) REFERENCES branches(conversation_id, id),
    FOREIGN KEY (conversation_id, branch_id, target_turn_id) REFERENCES turns(conversation_id, branch_id, id),
    FOREIGN KEY (conversation_id, expected_head_id) REFERENCES messages(conversation_id, id)
);

-- Cleanup must still be retryable after purging the conversation row.
CREATE TABLE cleanup_jobs (
    conversation_id resource_id PRIMARY KEY CHECK (starts_with(conversation_id, 'cnv_')),
    phase text NOT NULL CHECK (phase <> ''),
    object_prefix text NOT NULL CHECK (object_prefix <> ''),
    next_attempt_at timestamptz NOT NULL,
    last_error_code text,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);
CREATE INDEX cleanup_due ON cleanup_jobs (next_attempt_at, conversation_id);

DO $grants$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz') THEN
        REVOKE ALL ON turns, conversation_commands, pending_inputs, cleanup_jobs FROM chatz;
        GRANT SELECT, INSERT ON turns, conversation_commands, pending_inputs, cleanup_jobs TO chatz;
        GRANT UPDATE (state, ended_at, reason, updated_at) ON turns TO chatz;
        GRANT UPDATE (disposition, applied_at, next_delivery_at, lease_until, updated_at)
            ON conversation_commands TO chatz;
        GRANT UPDATE (disposition, updated_at), DELETE ON pending_inputs TO chatz;
        GRANT UPDATE (phase, next_attempt_at, last_error_code, updated_at) ON cleanup_jobs TO chatz;
    END IF;
END;
$grants$;
