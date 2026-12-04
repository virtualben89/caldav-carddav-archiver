-- SPDX-License-Identifier: AGPL-3.0-only
-- M1 schema: sources, archive accounts, collections, versioned items, sync runs, audit log.

-- Optional extensions: the archive works without them (e.g. a managed Postgres
-- that forbids CREATE EXTENSION); search just loses accent folding.
DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_trgm;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'pg_trgm not available: %', SQLERRM;
END $$;

DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS unaccent;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'unaccent not available: %', SQLERRM;
END $$;

-- archive_fold is used by a generated column, so it must be IMMUTABLE. unaccent
-- with an explicit dictionary is effectively immutable; the fallback is identity.
DO $$
DECLARE
    nsp text;
BEGIN
    SELECT n.nspname INTO nsp FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
    WHERE e.extname = 'unaccent';
    IF nsp IS NOT NULL THEN
        EXECUTE format('CREATE FUNCTION archive_fold(t text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE '
                       'RETURN %I.unaccent(%L::regdictionary, coalesce(t, %L))', nsp, nsp || '.unaccent', '');
    ELSE
        CREATE FUNCTION archive_fold(t text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE
            RETURN coalesce(t, '');
    END IF;
END $$;

-- array_to_string is only STABLE (generic anyarray output); for text[] the
-- result cannot depend on settings, so this wrapper is safely IMMUTABLE.
CREATE FUNCTION archive_join(a text[]) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE
    RETURN coalesce(array_to_string(a, ' '), '');

CREATE TABLE source_servers (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind            text NOT NULL CHECK (kind IN ('mailcow', 'stalwart', 'generic')),
    name            text NOT NULL UNIQUE CHECK (name <> ''),
    base_url        text NOT NULL CHECK (base_url ~ '^https?://'),
    tls_skip_verify boolean NOT NULL DEFAULT false,
    ca_pem          text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE archive_accounts (
    id                     bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    server_id              bigint NOT NULL REFERENCES source_servers (id),
    email                  text NOT NULL CHECK (email <> ''),
    display_name           text NOT NULL DEFAULT '',
    auth_mode              text NOT NULL CHECK (auth_mode IN ('app_password', 'service_account')),
    username               text NOT NULL CHECK (username <> ''),
    -- AES-256-GCM, AAD "archive_accounts:<id>:secret" (see internal/secrets)
    secret_enc             bytea NOT NULL,
    secret_key_id          text NOT NULL,
    -- reserved for restore (M6)
    restore_username       text,
    restore_secret_enc     bytea,
    restore_secret_key_id  text,
    principal_url          text,
    sync_interval          interval CHECK (sync_interval IS NULL OR sync_interval >= interval '1 minute'),
    enabled                boolean NOT NULL DEFAULT true,
    last_sync_at           timestamptz,
    last_status            text CHECK (last_status IN ('running', 'success', 'partial', 'failed')),
    last_error             text,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    UNIQUE (server_id, email),
    CHECK ((restore_secret_enc IS NULL) = (restore_secret_key_id IS NULL))
);

CREATE TABLE collections (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id    bigint NOT NULL REFERENCES archive_accounts (id),
    kind          text NOT NULL CHECK (kind IN ('calendar', 'addressbook')),
    href          text NOT NULL,
    display_name  text NOT NULL DEFAULT '',
    description   text NOT NULL DEFAULT '',
    color         text NOT NULL DEFAULT '',
    components    text[] NOT NULL DEFAULT '{}',
    sync_token    text NOT NULL DEFAULT '',
    ctag          text NOT NULL DEFAULT '',
    last_full_sync_at timestamptz,
    deleted_at    timestamptz,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (account_id, href)
);

CREATE TABLE items (
    id                 bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    collection_id      bigint NOT NULL REFERENCES collections (id),
    href               text NOT NULL,
    uid                text NOT NULL DEFAULT '',
    kind               text NOT NULL CHECK (kind IN ('event', 'todo', 'contact', 'other')),
    current_version_id bigint,
    deleted_at         timestamptz,
    first_seen_at      timestamptz NOT NULL DEFAULT now(),
    last_seen_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (collection_id, href)
);
CREATE INDEX items_uid_idx ON items (uid);

CREATE TABLE item_versions (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    item_id     bigint NOT NULL REFERENCES items (id),
    version_no  integer NOT NULL CHECK (version_no > 0),
    etag        text NOT NULL DEFAULT '',
    sha256      bytea NOT NULL CHECK (length(sha256) = 32),
    raw         text NOT NULL,
    fetched_at  timestamptz NOT NULL DEFAULT now(),
    summary     text,
    description text,
    location    text,
    dtstart     timestamptz,
    dtend       timestamptz,
    due         timestamptz,
    status      text,
    rrule       text,
    organizer   text,
    attendees   text[] NOT NULL DEFAULT '{}',
    fn          text,
    emails      text[] NOT NULL DEFAULT '{}',
    phones      text[] NOT NULL DEFAULT '{}',
    org         text,
    categories  text[] NOT NULL DEFAULT '{}',
    search      tsvector GENERATED ALWAYS AS (to_tsvector('simple'::regconfig, archive_fold(
        coalesce(summary, '') || ' ' || coalesce(description, '') || ' ' || coalesce(location, '') || ' ' ||
        coalesce(organizer, '') || ' ' || archive_join(attendees) || ' ' || coalesce(fn, '') || ' ' ||
        archive_join(emails) || ' ' || archive_join(phones) || ' ' || coalesce(org, '') || ' ' ||
        archive_join(categories)))) STORED,
    UNIQUE (item_id, version_no)
);
CREATE INDEX item_versions_search_idx ON item_versions USING gin (search);

ALTER TABLE items ADD CONSTRAINT items_current_version_fk
    FOREIGN KEY (current_version_id) REFERENCES item_versions (id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE sync_runs (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id       bigint NOT NULL REFERENCES archive_accounts (id),
    started_at       timestamptz NOT NULL DEFAULT now(),
    finished_at      timestamptz,
    status           text NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'success', 'partial', 'failed')),
    collections_seen integer NOT NULL DEFAULT 0,
    items_new        integer NOT NULL DEFAULT 0,
    items_changed    integer NOT NULL DEFAULT 0,
    items_deleted    integer NOT NULL DEFAULT 0,
    items_unchanged  integer NOT NULL DEFAULT 0,
    error            text
);
CREATE INDEX sync_runs_account_idx ON sync_runs (account_id, started_at DESC);

CREATE TABLE audit_log (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ts          timestamptz NOT NULL DEFAULT now(),
    actor       text NOT NULL,
    action      text NOT NULL,
    target_type text NOT NULL DEFAULT '',
    target_id   text NOT NULL DEFAULT '',
    details     jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_log_ts_idx ON audit_log (ts DESC);

CREATE TABLE settings (
    key   text PRIMARY KEY,
    value jsonb NOT NULL
);
