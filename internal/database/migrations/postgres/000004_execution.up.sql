CREATE TABLE tasks (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'tsk_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    branch_id resource_id NOT NULL,
    origin text NOT NULL CHECK (origin <> ''),
    source_task_id resource_id CHECK (source_task_id <> id),
    agent_name text NOT NULL CHECK (agent_name <> ''),
    agent_version text NOT NULL CHECK (agent_version <> ''),
    state text NOT NULL CHECK (state IN ('ready', 'running', 'waiting_for_user', 'waiting_for_time',
                                        'complete', 'stopped', 'interrupted', 'failed', 'cancelled')),
    priority integer NOT NULL,
    ready_seq bigint NOT NULL CHECK (ready_seq >= 0),
    checkpoint_ref text,
    wake_at timestamptz,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    UNIQUE (conversation_id, branch_id, id),
    FOREIGN KEY (conversation_id, branch_id) REFERENCES branches(conversation_id, id),
    FOREIGN KEY (conversation_id, source_task_id) REFERENCES tasks(conversation_id, id)
);
CREATE INDEX tasks_ready ON tasks (conversation_id, priority, ready_seq) WHERE state = 'ready';

CREATE TABLE turns (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'trn_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    branch_id resource_id NOT NULL,
    task_id resource_id NOT NULL,
    input_head_id resource_id,
    current_head_id resource_id,
    agent_version text NOT NULL CHECK (agent_version <> ''),
    state text NOT NULL CHECK (state IN ('running', 'stopping', 'complete', 'cancelled', 'interrupted', 'failed')),
    active_step_id resource_id,
    started_at timestamptz NOT NULL,
    ended_at timestamptz,
    reason text,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    UNIQUE (conversation_id, branch_id, id),
    FOREIGN KEY (conversation_id, branch_id, task_id) REFERENCES tasks(conversation_id, branch_id, id),
    FOREIGN KEY (conversation_id, input_head_id) REFERENCES messages(conversation_id, id),
    FOREIGN KEY (conversation_id, current_head_id) REFERENCES messages(conversation_id, id)
);
CREATE UNIQUE INDEX one_active_turn ON turns (conversation_id) WHERE state IN ('running', 'stopping');

CREATE TABLE steps (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'stp_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    turn_id resource_id NOT NULL,
    ordinal bigint NOT NULL CHECK (ordinal > 0),
    kind text NOT NULL CHECK (kind <> ''),
    input_head_id resource_id,
    status text NOT NULL CHECK (status IN ('running', 'complete', 'cancelled', 'interrupted', 'failed')),
    active_attempt_id resource_id,
    result_ref text,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    UNIQUE (conversation_id, turn_id, id),
    UNIQUE (turn_id, ordinal),
    FOREIGN KEY (conversation_id, turn_id) REFERENCES turns(conversation_id, id),
    FOREIGN KEY (conversation_id, input_head_id) REFERENCES messages(conversation_id, id)
);

CREATE TABLE attempts (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'att_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    turn_id resource_id NOT NULL,
    step_id resource_id NOT NULL,
    ordinal bigint NOT NULL CHECK (ordinal > 0),
    execution_epoch bigint NOT NULL CHECK (execution_epoch >= 0),
    owner_access_epoch bigint NOT NULL CHECK (owner_access_epoch >= 0),
    status text NOT NULL CHECK (status IN ('claimed', 'streaming', 'complete', 'cancelled', 'interrupted', 'failed')),
    provider_request_id text,
    model text,
    usage jsonb,
    error_code text,
    started_at timestamptz NOT NULL,
    ended_at timestamptz,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    UNIQUE (conversation_id, turn_id, id),
    UNIQUE (conversation_id, step_id, id),
    UNIQUE (step_id, ordinal),
    FOREIGN KEY (conversation_id, turn_id, step_id) REFERENCES steps(conversation_id, turn_id, id)
);
CREATE UNIQUE INDEX one_live_attempt ON attempts (step_id) WHERE status IN ('claimed', 'streaming');

-- Create the child first, then set its parent's active pointer in the same
-- transaction. Another child in the conversation cannot take its place.
ALTER TABLE conversations
    ADD COLUMN active_turn_id resource_id,
    ADD FOREIGN KEY (id, active_turn_id) REFERENCES turns(conversation_id, id);
ALTER TABLE turns
    ADD FOREIGN KEY (conversation_id, id, active_step_id) REFERENCES steps(conversation_id, turn_id, id);
ALTER TABLE steps
    ADD FOREIGN KEY (conversation_id, id, active_attempt_id) REFERENCES attempts(conversation_id, step_id, id);

-- Reserve the final message ID before any text arrives. A response without
-- committed output can end without ever producing a transcript row.
CREATE TABLE responses (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'rsp_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    turn_id resource_id NOT NULL,
    attempt_id resource_id NOT NULL UNIQUE,
    message_id resource_id NOT NULL UNIQUE CHECK (starts_with(message_id, 'msg_')),
    parent_id resource_id CHECK (parent_id <> message_id),
    status text NOT NULL CHECK (status IN ('streaming', 'complete', 'stopped', 'cancelled', 'interrupted', 'failed')),
    text_so_far text NOT NULL DEFAULT '',
    last_batch bigint NOT NULL DEFAULT 0 CHECK (last_batch >= 0),
    last_event_seq bigint NOT NULL DEFAULT 0 CHECK (last_event_seq >= 0),
    first_output_at timestamptz,
    sealed_at timestamptz,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    UNIQUE (conversation_id, turn_id, id, message_id),
    FOREIGN KEY (conversation_id, turn_id, attempt_id) REFERENCES attempts(conversation_id, turn_id, id),
    FOREIGN KEY (conversation_id, parent_id) REFERENCES messages(conversation_id, id)
);

-- On a fork the parent may be inherited, but a new message must originate
-- on its turn's branch and use the message ID reserved by its response.
-- Check both links immediately unless a purge explicitly defers them to
-- remove circular references between the transcript and execution rows.
ALTER TABLE messages
    ADD COLUMN turn_id resource_id,
    -- Version 3 allowed response IDs before turns existed. Preserve those
    -- immutable rows, but require the full linkage for every new write.
    ADD CONSTRAINT messages_response_turn
        CHECK (source_response_id IS NULL OR (role = 'assistant' AND turn_id IS NOT NULL)) NOT VALID,
    ADD FOREIGN KEY (conversation_id, origin_branch_id, turn_id)
        REFERENCES turns(conversation_id, branch_id, id) DEFERRABLE,
    ADD FOREIGN KEY (conversation_id, turn_id, source_response_id, id)
        REFERENCES responses(conversation_id, turn_id, id, message_id) DEFERRABLE;

DO $grants$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz') THEN
        REVOKE ALL ON tasks, turns, steps, attempts, responses FROM chatz;
        GRANT SELECT, INSERT ON tasks, turns, steps, attempts, responses TO chatz;
        GRANT UPDATE (active_turn_id) ON conversations TO chatz;
        GRANT UPDATE (state, priority, ready_seq, checkpoint_ref, wake_at, updated_at) ON tasks TO chatz;
        GRANT UPDATE (current_head_id, state, active_step_id, ended_at, reason, updated_at) ON turns TO chatz;
        GRANT UPDATE (status, active_attempt_id, result_ref, updated_at) ON steps TO chatz;
        GRANT UPDATE (status, provider_request_id, model, usage, error_code, ended_at, updated_at) ON attempts TO chatz;
        GRANT UPDATE (status, text_so_far, last_batch, last_event_seq, first_output_at, sealed_at, updated_at)
            ON responses TO chatz;
    END IF;
END;
$grants$;
