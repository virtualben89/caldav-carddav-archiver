-- SPDX-License-Identifier: AGPL-3.0-only
-- M4: provider API credentials, service accounts, import metadata, import wizard state.

ALTER TABLE source_servers
    -- management API base URL; NULL = scheme + host of base_url
    ADD COLUMN api_url               text CHECK (api_url IS NULL OR api_url ~ '^https?://'),
    -- AES-256-GCM, AAD "source_servers:<id>:api_key"
    ADD COLUMN api_key_enc           bytea,
    ADD COLUMN api_key_key_id        text,
    -- service account (e.g. Stalwart user with "impersonate"); AAD "source_servers:<id>:service_secret"
    ADD COLUMN service_username      text CHECK (service_username IS NULL OR service_username <> ''),
    ADD COLUMN service_secret_enc    bytea,
    ADD COLUMN service_secret_key_id text,
    ADD COLUMN last_api_check_at     timestamptz,
    ADD COLUMN last_api_error        text,
    ADD CHECK ((api_key_enc IS NULL) = (api_key_key_id IS NULL)),
    ADD CHECK ((service_secret_enc IS NULL) = (service_secret_key_id IS NULL)),
    ADD CHECK ((service_username IS NULL) = (service_secret_enc IS NULL));

-- An account in service_account mode without its own secret uses the
-- server's service credential (secret_key_id is '' then). App-password
-- accounts always carry their own secret.
ALTER TABLE archive_accounts
    ALTER COLUMN secret_enc DROP NOT NULL,
    ADD COLUMN remote_id     text,
    ADD COLUMN import_source text NOT NULL DEFAULT 'manual' CHECK (import_source IN ('manual', 'provider')),
    ADD CHECK (auth_mode = 'service_account' OR secret_enc IS NOT NULL);

-- E-mail addresses are case-insensitive: one archive account per address and
-- server. Skipped (with a notice) if existing data has case-only duplicates;
-- the store checks case-insensitively before inserting either way.
DO $$
BEGIN
    CREATE UNIQUE INDEX archive_accounts_server_email_lower_idx ON archive_accounts (server_id, lower(email));
EXCEPTION WHEN unique_violation THEN
    RAISE NOTICE 'archive_accounts has e-mail addresses differing only in case; case-insensitive unique index not created';
END $$;

-- Import wizard state, bound to the admin's session (gone on logout) and
-- expiring. Holds no secrets: passwords are encrypted into archive_accounts
-- in the request that submits them.
CREATE TABLE import_wizards (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id bytea NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    server_id  bigint NOT NULL REFERENCES source_servers (id) ON DELETE CASCADE,
    remote     jsonb NOT NULL DEFAULT '[]',
    selected   text[] NOT NULL DEFAULT '{}',
    results    jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);
CREATE INDEX import_wizards_session_idx ON import_wizards (session_id);
CREATE INDEX import_wizards_expires_idx ON import_wizards (expires_at);
