-- SPDX-License-Identifier: AGPL-3.0-only
-- M5: sync backoff, retention, collection deletion history, deletion guard
-- overrides, notifications (channels, events, delivery queue/log).

ALTER TABLE archive_accounts
    -- failed runs in a row (reset by any non-failed run); drives backoff and notifications
    ADD COLUMN consecutive_failures integer NOT NULL DEFAULT 0,
    -- keep non-current versions / deleted items for this many days; NULL = global default
    ADD COLUMN retention_days       integer CHECK (retention_days IS NULL OR retention_days > 0),
    -- cutoff of the last retention run: the archive state before it is no longer reconstructible
    ADD COLUMN retention_cutoff     timestamptz,
    ADD COLUMN retention_run_at     timestamptz;

-- Like item_deletions: one row per interval [deleted_at, restored_at) in
-- which a collection was missing on the server.
CREATE TABLE collection_deletions (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    collection_id bigint NOT NULL REFERENCES collections (id),
    deleted_at    timestamptz NOT NULL,
    restored_at   timestamptz,
    CHECK (restored_at IS NULL OR restored_at >= deleted_at)
);
CREATE INDEX collection_deletions_col_idx ON collection_deletions (collection_id, deleted_at);
CREATE UNIQUE INDEX collection_deletions_open_idx ON collection_deletions (collection_id) WHERE restored_at IS NULL;
-- Backfill: only the latest (still open) deletion mark is known.
INSERT INTO collection_deletions (collection_id, deleted_at) SELECT id, deleted_at FROM collections WHERE deleted_at IS NOT NULL;

-- Hrefs an admin decided to keep although the server no longer lists them
-- ("keep" on a guard): their absence is ignored until they reappear.
ALTER TABLE collections ADD COLUMN guard_kept text[] NOT NULL DEFAULT '{}';

-- Deletions withheld by the safety guard, per collection (latest sync).
-- override 'apply' makes the next sync of that collection skip the guard once.
CREATE TABLE deletion_guards (
    collection_id  bigint PRIMARY KEY REFERENCES collections (id) ON DELETE CASCADE,
    scope          text NOT NULL CHECK (scope IN ('items', 'collection')),
    reason         text NOT NULL,
    withheld       integer NOT NULL,
    active         integer NOT NULL,
    hrefs          text[] NOT NULL DEFAULT '{}',
    detected_at    timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    override       text CHECK (override IN ('apply')),
    override_actor text
);

CREATE TABLE notification_channels (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name           text NOT NULL UNIQUE CHECK (name <> ''),
    kind           text NOT NULL CHECK (kind IN ('smtp', 'gotify', 'ntfy', 'webhook')),
    enabled        boolean NOT NULL DEFAULT true,
    -- non-secret settings (URL, host, recipients, ...)
    config         jsonb NOT NULL DEFAULT '{}',
    -- JSON object of secrets, AES-256-GCM, AAD "notification_channels:<id>:secrets"
    secrets_enc    bytea,
    secrets_key_id text,
    events         text[] NOT NULL DEFAULT '{}',
    min_severity   text NOT NULL DEFAULT 'info' CHECK (min_severity IN ('info', 'warning', 'error')),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CHECK ((secrets_enc IS NULL) = (secrets_key_id IS NULL))
);

-- Events hold only non-secret parameters (account e-mail, counts); messages
-- are rendered at delivery time in the instance notification language.
CREATE TABLE notification_events (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ts       timestamptz NOT NULL DEFAULT now(),
    kind     text NOT NULL,
    severity text NOT NULL CHECK (severity IN ('info', 'warning', 'error')),
    params   jsonb NOT NULL DEFAULT '{}'
);

-- Delivery queue and log in one: pending rows are retried with backoff.
CREATE TABLE notification_deliveries (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    channel_id      bigint NOT NULL REFERENCES notification_channels (id) ON DELETE CASCADE,
    event_id        bigint NOT NULL REFERENCES notification_events (id) ON DELETE CASCADE,
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
    attempts        integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error      text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    finished_at     timestamptz
);
CREATE INDEX notification_deliveries_due_idx ON notification_deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX notification_deliveries_channel_idx ON notification_deliveries (channel_id, id DESC);
CREATE INDEX notification_deliveries_event_idx ON notification_deliveries (event_id);

-- Open conditions (e.g. "account 7 failing") for deduplication: a condition
-- notifies once until resolved (or expired, for rate-limited events).
CREATE TABLE notification_conditions (
    key        text PRIMARY KEY,
    opened_at  timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz
);

-- Audit log UI filters.
CREATE INDEX audit_log_action_idx ON audit_log (action, id DESC);
CREATE INDEX audit_log_target_idx ON audit_log (target_type, target_id, id DESC);
