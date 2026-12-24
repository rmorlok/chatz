CREATE TABLE users (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'usr_')),
    display_name text NOT NULL,
    email text COLLATE "C" NOT NULL CHECK (email <> ''),
    created_at timestamptz NOT NULL,
    disabled_at timestamptz,
    access_epoch bigint NOT NULL DEFAULT 0 CHECK (access_epoch >= 0)
);

-- Keep bindings across revocation. Emails may change and never identify an account.
CREATE TABLE identities (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'idn_')),
    user_id resource_id NOT NULL REFERENCES users(id),
    issuer text COLLATE "C" NOT NULL CHECK (issuer <> ''),
    subject text COLLATE "C" NOT NULL CHECK (subject <> ''),
    last_login_at timestamptz NOT NULL,
    UNIQUE (issuer, subject)
);
CREATE INDEX identities_user ON identities (user_id);

CREATE TABLE invitations (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'inv_')),
    email text COLLATE "C" NOT NULL CHECK (email <> ''),
    token_digest bytea NOT NULL UNIQUE CHECK (octet_length(token_digest) = 32),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at),
    consumed_at timestamptz,
    consumed_by resource_id REFERENCES users(id),
    revoked_at timestamptz,
    CHECK ((consumed_at IS NULL) = (consumed_by IS NULL)),
    CHECK (consumed_at IS NULL OR (consumed_at < expires_at AND revoked_at IS NULL))
);
CREATE INDEX invitations_pending_email ON invitations (email)
    WHERE consumed_at IS NULL AND revoked_at IS NULL;

CREATE TABLE login_transactions (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'lgn_')),
    state_digest bytea NOT NULL UNIQUE CHECK (octet_length(state_digest) = 32),
    browser_binding_digest bytea NOT NULL CHECK (octet_length(browser_binding_digest) = 32),
    nonce text NOT NULL CHECK (nonce <> ''),
    protected_verifier bytea NOT NULL CHECK (octet_length(protected_verifier) > 0),
    invite_id resource_id REFERENCES invitations(id),
    return_path text NOT NULL,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at),
    used_at timestamptz CHECK (used_at < expires_at)
);
CREATE INDEX login_transactions_expiry ON login_transactions (expires_at);

CREATE TABLE sessions (
    id resource_id PRIMARY KEY CHECK (starts_with(id, 'sess_')),
    user_id resource_id NOT NULL REFERENCES users(id),
    token_digest bytea NOT NULL UNIQUE CHECK (octet_length(token_digest) = 32),
    access_epoch bigint NOT NULL CHECK (access_epoch >= 0),
    created_at timestamptz NOT NULL,
    idle_expires_at timestamptz NOT NULL CHECK (idle_expires_at > created_at),
    expires_at timestamptz NOT NULL CHECK (expires_at >= idle_expires_at),
    revoked_at timestamptz
);
CREATE INDEX sessions_active_user ON sessions (user_id) WHERE revoked_at IS NULL;

-- Production and local roles are provisioned before migration. Isolated test
-- databases may have only a schema owner. Replace default application DML
-- with narrow grants so the runtime cannot issue invites or enable users.
DO $grants$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz') THEN
        REVOKE ALL ON users, identities, invitations, login_transactions, sessions FROM chatz;
        GRANT SELECT, INSERT (id, display_name, email, created_at), UPDATE (display_name)
            ON users TO chatz;
        GRANT SELECT, INSERT, UPDATE (last_login_at) ON identities TO chatz;
        GRANT SELECT, UPDATE (consumed_at, consumed_by) ON invitations TO chatz;
        GRANT SELECT, INSERT, UPDATE (used_at), DELETE ON login_transactions TO chatz;
        GRANT SELECT, INSERT, UPDATE (idle_expires_at, revoked_at), DELETE ON sessions TO chatz;
    END IF;
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'chatz_operator') THEN
        GRANT SELECT ON chatz_migrations.schema_migrations TO chatz_operator;
        GRANT SELECT (id, email, disabled_at, access_epoch), UPDATE (disabled_at, access_epoch)
            ON users TO chatz_operator;
        GRANT SELECT (id, email, consumed_at, revoked_at),
              INSERT (id, email, token_digest, created_at, expires_at), UPDATE (revoked_at)
            ON invitations TO chatz_operator;
        GRANT SELECT (user_id, revoked_at), UPDATE (revoked_at) ON sessions TO chatz_operator;
    END IF;
END;
$grants$;
