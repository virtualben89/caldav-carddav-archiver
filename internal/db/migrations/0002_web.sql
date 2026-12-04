-- SPDX-License-Identifier: AGPL-3.0-only
-- M2: web users, account assignments, TOTP recovery codes, server-side sessions.

CREATE TABLE users (
    id                   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    username             text NOT NULL CHECK (username ~ '^[A-Za-z0-9._@-]{1,64}$'),
    email                text,
    display_name         text NOT NULL DEFAULT '',
    role                 text NOT NULL CHECK (role IN ('admin', 'user')),
    -- Argon2id PHC string ($argon2id$v=19$m=..,t=..,p=..$salt$hash)
    password_hash        text NOT NULL,
    password_must_change boolean NOT NULL DEFAULT false,
    disabled             boolean NOT NULL DEFAULT false,
    language             text CHECK (language IN ('en', 'de')),
    -- AES-256-GCM, AAD "users:<id>:totp"; set but not enabled while enrolling
    totp_secret_enc      bytea,
    totp_key_id          text,
    totp_enabled         boolean NOT NULL DEFAULT false,
    totp_last_step       bigint,
    failed_logins        integer NOT NULL DEFAULT 0,
    locked_until         timestamptz,
    password_changed_at  timestamptz NOT NULL DEFAULT now(),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),
    last_login_at        timestamptz,
    CHECK ((totp_secret_enc IS NULL) = (totp_key_id IS NULL)),
    CHECK (NOT totp_enabled OR totp_secret_enc IS NOT NULL)
);
CREATE UNIQUE INDEX users_username_lower_idx ON users (lower(username));

CREATE TABLE user_account_access (
    user_id    bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES archive_accounts (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, account_id)
);
CREATE INDEX user_account_access_account_idx ON user_account_access (account_id);

CREATE TABLE recovery_codes (
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id   bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- SHA-256 of the normalized code (80 random bits, so a fast hash is enough)
    code_hash bytea NOT NULL CHECK (length(code_hash) = 32),
    used_at   timestamptz,
    UNIQUE (user_id, code_hash)
);

CREATE TABLE sessions (
    -- SHA-256 of the random cookie token; the token itself is never stored
    id           bytea PRIMARY KEY CHECK (length(id) = 32),
    user_id      bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    state        text NOT NULL CHECK (state IN ('pending_2fa', 'active')),
    csrf_token   text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    ip           text NOT NULL DEFAULT '',
    user_agent   text NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user_idx ON sessions (user_id);
CREATE INDEX sessions_expires_idx ON sessions (expires_at);

CREATE INDEX sync_runs_started_idx ON sync_runs (started_at DESC);
