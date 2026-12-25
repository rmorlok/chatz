CREATE TABLE conversations (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'cnv_')),
    owner_id resource_id NOT NULL REFERENCES users(id),
    creation_key text COLLATE "C" NOT NULL CHECK (octet_length(creation_key) BETWEEN 1 AND 256),
    creation_hash bytea NOT NULL CHECK (octet_length(creation_hash) = 32),
    title text NOT NULL DEFAULT '',
    title_source text NOT NULL DEFAULT 'initial' CHECK (title_source IN ('initial', 'prompt', 'manual')),
    last_activity_at timestamptz NOT NULL,
    archived_at timestamptz,
    deleted_at timestamptz,
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    command_seq bigint NOT NULL DEFAULT 0 CHECK (command_seq >= 0),
    applied_through bigint NOT NULL DEFAULT 0 CHECK (applied_through BETWEEN 0 AND command_seq),
    event_seq bigint NOT NULL DEFAULT 0 CHECK (event_seq >= 0),
    execution_epoch bigint NOT NULL DEFAULT 0 CHECK (execution_epoch >= 0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (owner_id, creation_key),
    UNIQUE (owner_id, id)
);
CREATE INDEX conversations_active ON conversations (owner_id, last_activity_at DESC, id DESC)
    WHERE deleted_at IS NULL AND archived_at IS NULL;
CREATE INDEX conversations_archived ON conversations (owner_id, last_activity_at DESC, id DESC)
    WHERE deleted_at IS NULL AND archived_at IS NOT NULL;

CREATE TABLE branches (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'brn_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    forked_from_id resource_id CHECK (forked_from_id <> id),
    fork_point_message_id resource_id,
    head_message_id resource_id,
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    last_event_seq bigint NOT NULL DEFAULT 0 CHECK (last_event_seq >= 0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    CHECK ((forked_from_id IS NULL) = (fork_point_message_id IS NULL)),
    FOREIGN KEY (conversation_id, forked_from_id) REFERENCES branches(conversation_id, id)
);
CREATE UNIQUE INDEX branches_initial ON branches (conversation_id) WHERE forked_from_id IS NULL;

CREATE TABLE messages (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'msg_')),
    conversation_id resource_id NOT NULL REFERENCES conversations(id),
    origin_branch_id resource_id NOT NULL,
    parent_id resource_id CHECK (parent_id <> id),
    role text NOT NULL CHECK (role IN ('user', 'assistant')),
    content text NOT NULL,
    disposition text NOT NULL,
    source_response_id resource_id CHECK (starts_with(source_response_id, 'rsp_')),
    client_message_id text COLLATE "C" CHECK (octet_length(client_message_id) BETWEEN 1 AND 256),
    created_at timestamptz NOT NULL,
    UNIQUE (conversation_id, id),
    FOREIGN KEY (conversation_id, origin_branch_id) REFERENCES branches(conversation_id, id),
    FOREIGN KEY (conversation_id, parent_id) REFERENCES messages(conversation_id, id)
);
CREATE UNIQUE INDEX messages_source_response ON messages (conversation_id, source_response_id)
    WHERE source_response_id IS NOT NULL;
CREATE UNIQUE INDEX messages_client_id ON messages (conversation_id, client_message_id)
    WHERE client_message_id IS NOT NULL;

-- Foreign keys are checked at statement end. Require each parent to exist
-- before its child so even a multi-row INSERT cannot introduce a cycle.
CREATE FUNCTION check_message_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'committed messages are immutable' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.parent_id IS NOT NULL AND NEW.parent_id <> NEW.id AND NOT EXISTS (
        SELECT FROM public.messages WHERE id = NEW.parent_id AND conversation_id = NEW.conversation_id
    ) THEN
        RAISE EXCEPTION 'message parent must already exist' USING ERRCODE = 'foreign_key_violation';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER messages_history BEFORE INSERT OR UPDATE ON messages
    FOR EACH ROW EXECUTE FUNCTION check_message_history();

-- Heads and fork points may reference messages written by another branch
-- in the same conversation.
ALTER TABLE branches
    ADD FOREIGN KEY (conversation_id, fork_point_message_id) REFERENCES messages(conversation_id, id),
    ADD FOREIGN KEY (conversation_id, head_message_id) REFERENCES messages(conversation_id, id);

CREATE TABLE conversation_views (
    user_id resource_id NOT NULL,
    conversation_id resource_id NOT NULL,
    last_branch_id resource_id NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, conversation_id),
    FOREIGN KEY (user_id, conversation_id) REFERENCES conversations(owner_id, id),
    FOREIGN KEY (conversation_id, last_branch_id) REFERENCES branches(conversation_id, id)
);

CREATE TABLE branch_views (
    user_id resource_id NOT NULL,
    conversation_id resource_id NOT NULL,
    branch_id resource_id NOT NULL,
    seen_through bigint NOT NULL DEFAULT 0 CHECK (seen_through >= 0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, conversation_id, branch_id),
    FOREIGN KEY (user_id, conversation_id) REFERENCES conversations(owner_id, id),
    FOREIGN KEY (conversation_id, branch_id) REFERENCES branches(conversation_id, id)
);

-- Replace default DML so the runtime can append messages but cannot edit
-- history, change ownership, rewrite a fork or hard-delete conversations.
DO $grants$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz') THEN
        REVOKE ALL ON conversations, branches, messages, conversation_views, branch_views FROM chatz;
        GRANT SELECT, INSERT ON conversations, branches, messages, conversation_views, branch_views TO chatz;
        GRANT UPDATE (title, title_source, last_activity_at, archived_at, deleted_at, revision,
                      command_seq, applied_through, event_seq, execution_epoch, updated_at)
            ON conversations TO chatz;
        GRANT UPDATE (head_message_id, revision, last_event_seq, updated_at) ON branches TO chatz;
        GRANT UPDATE (last_branch_id, updated_at) ON conversation_views TO chatz;
        GRANT UPDATE (seen_through, updated_at) ON branch_views TO chatz;
    END IF;
END;
$grants$;
