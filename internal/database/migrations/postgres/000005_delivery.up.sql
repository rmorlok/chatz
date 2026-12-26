CREATE TABLE conversation_commands (
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    command_seq bigint NOT NULL CHECK (command_seq > 0),
    command_id resource_id NOT NULL CHECK (starts_with(command_id, 'cmd_')),
    idempotency_key text COLLATE "C" NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 256),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    kind text NOT NULL CHECK (kind <> ''),
    schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version > 0),
    target_ids jsonb NOT NULL DEFAULT '{}',
    payload_ref text,
    receipt jsonb NOT NULL,
    disposition text NOT NULL DEFAULT 'pending' CHECK (disposition <> ''),
    applied_at timestamptz,
    next_delivery_at timestamptz NOT NULL,
    lease_until timestamptz,
    signalled_through bigint NOT NULL DEFAULT 0 CHECK (signalled_through >= 0),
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

CREATE TABLE transitions (
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    operation_id text COLLATE "C" NOT NULL CHECK (operation_id <> ''),
    status text NOT NULL CHECK (status <> ''),
    schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version > 0),
    result_ids jsonb NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (conversation_id, operation_id)
);

CREATE TABLE conversation_events (
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    event_seq bigint NOT NULL CHECK (event_seq > 0),
    event_id resource_id NOT NULL CHECK (starts_with(event_id, 'evt_')),
    branch_id resource_id,
    turn_id resource_id,
    attempt_id resource_id,
    kind text NOT NULL CHECK (kind <> ''),
    schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version > 0),
    payload jsonb NOT NULL,
    published_at timestamptz,
    expires_at timestamptz,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (conversation_id, event_seq),
    UNIQUE (conversation_id, event_id),
    CHECK (turn_id IS NULL OR branch_id IS NOT NULL),
    CHECK (attempt_id IS NULL OR turn_id IS NOT NULL),
    FOREIGN KEY (conversation_id, branch_id) REFERENCES branches(conversation_id, id),
    FOREIGN KEY (conversation_id, branch_id, turn_id) REFERENCES turns(conversation_id, branch_id, id),
    FOREIGN KEY (conversation_id, turn_id, attempt_id) REFERENCES attempts(conversation_id, turn_id, id)
);
CREATE INDEX events_unpublished ON conversation_events (conversation_id, event_seq)
    WHERE published_at IS NULL;

-- Batches can outlive the replay tail. Keep the sequence range even after
-- those event rows have expired.
CREATE TABLE response_batches (
    conversation_id resource_id NOT NULL,
    attempt_id resource_id NOT NULL,
    ordinal bigint NOT NULL CHECK (ordinal > 0),
    content_digest bytea NOT NULL CHECK (octet_length(content_digest) = 32),
    first_event_seq bigint NOT NULL CHECK (first_event_seq > 0),
    last_event_seq bigint NOT NULL CHECK (last_event_seq >= first_event_seq),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (attempt_id, ordinal),
    FOREIGN KEY (conversation_id, attempt_id) REFERENCES attempts(conversation_id, id)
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

-- Writers lock the conversation and affected branch before inserting. Only
-- advance on actual inserts so retries using ON CONFLICT never burn a number.
-- These triggers alone can advance the counters on behalf of the runtime.
CREATE FUNCTION advance_command_seq() RETURNS trigger LANGUAGE plpgsql
    SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    UPDATE public.conversations SET command_seq = NEW.command_seq
    WHERE id = NEW.conversation_id AND command_seq = NEW.command_seq - 1;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'noncontiguous command sequence' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;
REVOKE EXECUTE ON FUNCTION advance_command_seq() FROM PUBLIC;
CREATE TRIGGER commands_advance AFTER INSERT ON conversation_commands
    FOR EACH ROW EXECUTE FUNCTION advance_command_seq();

CREATE FUNCTION advance_event_seq() RETURNS trigger LANGUAGE plpgsql
    SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    UPDATE public.conversations SET event_seq = NEW.event_seq
    WHERE id = NEW.conversation_id AND event_seq = NEW.event_seq - 1;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'noncontiguous event sequence' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.branch_id IS NOT NULL THEN
        UPDATE public.branches SET last_event_seq = NEW.event_seq
        WHERE conversation_id = NEW.conversation_id AND id = NEW.branch_id;
    END IF;
    RETURN NEW;
END;
$$;
REVOKE EXECUTE ON FUNCTION advance_event_seq() FROM PUBLIC;
CREATE TRIGGER events_advance AFTER INSERT ON conversation_events
    FOR EACH ROW EXECUTE FUNCTION advance_event_seq();

-- Preserve accepted commands, transition results, batch receipts and event
-- bodies across delivery retries.
DO $grants$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz') THEN
        REVOKE INSERT, UPDATE (command_seq, event_seq) ON conversations FROM chatz;
        REVOKE INSERT, UPDATE (last_event_seq) ON branches FROM chatz;
        GRANT INSERT (id, owner_id, creation_key, creation_hash, title, title_source,
                      last_activity_at, created_at, updated_at) ON conversations TO chatz;
        GRANT INSERT (id, conversation_id, forked_from_id, fork_point_message_id,
                      head_message_id, created_at, updated_at) ON branches TO chatz;

        REVOKE ALL ON conversation_commands, pending_inputs, transitions, conversation_events,
                      response_batches, cleanup_jobs FROM chatz;
        GRANT SELECT, INSERT ON conversation_commands, pending_inputs, transitions, conversation_events,
                                response_batches, cleanup_jobs TO chatz;
        GRANT UPDATE (disposition, applied_at, next_delivery_at, lease_until, signalled_through, updated_at)
            ON conversation_commands TO chatz;
        GRANT UPDATE (disposition, updated_at), DELETE ON pending_inputs TO chatz;
        GRANT UPDATE (published_at, expires_at) ON conversation_events TO chatz;
        GRANT UPDATE (phase, next_attempt_at, last_error_code, updated_at) ON cleanup_jobs TO chatz;
    END IF;
END;
$grants$;
