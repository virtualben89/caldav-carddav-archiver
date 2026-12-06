-- SPDX-License-Identifier: AGPL-3.0-only
-- M6: restore credentials and restore jobs.

-- Restore (write) credential per account, separate from the sync credential.
-- The M1 columns restore_username / restore_secret_enc / restore_secret_key_id
-- were reserved and never written; restore_mode says how they are used:
--   app_password    own login + secret (AAD "archive_accounts:<id>:restore_secret")
--   service_account the server's service account impersonating restore_username
ALTER TABLE archive_accounts
    ADD COLUMN restore_mode       text CHECK (restore_mode IN ('app_password', 'service_account')),
    ADD COLUMN restore_tested_at  timestamptz,
    ADD COLUMN restore_test_error text,
    ADD CHECK (restore_mode IS NOT NULL OR (restore_secret_enc IS NULL AND restore_username IS NULL)),
    ADD CHECK (restore_mode <> 'app_password' OR (restore_secret_enc IS NOT NULL AND restore_username IS NOT NULL)),
    ADD CHECK (restore_mode <> 'service_account' OR (restore_secret_enc IS NULL AND restore_username IS NOT NULL));

CREATE TABLE restore_jobs (
    id                   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_by           text NOT NULL,
    created_at           timestamptz NOT NULL DEFAULT now(),
    -- source scope: a collection, a selection of items or one version
    source_kind          text NOT NULL CHECK (source_kind IN ('collection', 'items', 'version')),
    source_account_id    bigint REFERENCES archive_accounts (id) ON DELETE SET NULL,
    source_collection_id bigint REFERENCES collections (id) ON DELETE SET NULL,
    source_item_ids      bigint[] NOT NULL DEFAULT '{}',
    source_version_id    bigint REFERENCES item_versions (id) ON DELETE SET NULL,
    source_label         text NOT NULL DEFAULT '', -- "<account>/<collection>" for reports
    point_in_time        timestamptz,              -- NULL for a single version
    include_deleted      boolean NOT NULL DEFAULT false,
    target_account_id    bigint REFERENCES archive_accounts (id) ON DELETE SET NULL,
    collection_kind      text NOT NULL CHECK (collection_kind IN ('calendar', 'addressbook')),
    collection_name      text NOT NULL CHECK (collection_name <> ''),
    collection_segment   text NOT NULL,            -- sanitized last path segment
    collection_href      text,                     -- set when the collection was created
    components           text[] NOT NULL DEFAULT '{}',
    new_uids             boolean NOT NULL DEFAULT false,
    strip_scheduling     boolean NOT NULL DEFAULT true,
    status               text NOT NULL DEFAULT 'queued'
                         CHECK (status IN ('queued', 'running', 'done', 'partial', 'failed', 'canceled')),
    cancel_requested     boolean NOT NULL DEFAULT false,
    -- MKCALENDAR/MKCOL was sent (resume must then accept our own collection)
    create_attempted     boolean NOT NULL DEFAULT false,
    total                integer NOT NULL DEFAULT 0,
    written              integer NOT NULL DEFAULT 0,
    skipped              integer NOT NULL DEFAULT 0,
    failed               integer NOT NULL DEFAULT 0,
    error                text,
    started_at           timestamptz,
    finished_at          timestamptz,
    updated_at           timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX restore_jobs_status_idx ON restore_jobs (status, id);
CREATE INDEX restore_jobs_target_idx ON restore_jobs (target_account_id, collection_href);

-- The resolved plan: one row per item version to write. Written rows are
-- never sent again (resume), and every PUT uses If-None-Match: *.
CREATE TABLE restore_job_items (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job_id      bigint NOT NULL REFERENCES restore_jobs (id) ON DELETE CASCADE,
    item_id     bigint REFERENCES items (id) ON DELETE SET NULL,
    version_id  bigint REFERENCES item_versions (id) ON DELETE SET NULL,
    kind        text NOT NULL,
    uid         text NOT NULL DEFAULT '',
    title       text NOT NULL DEFAULT '',
    deleted     boolean NOT NULL DEFAULT false,  -- deleted at the point in time
    name        text NOT NULL,                   -- resource name in the new collection
    new_uid     text,                            -- set when the UID was rewritten
    status      text NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending', 'attempted', 'written', 'skipped', 'failed')),
    http_status integer,
    error       text,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (job_id, name)
);
CREATE INDEX restore_job_items_job_idx ON restore_job_items (job_id, status, id);
