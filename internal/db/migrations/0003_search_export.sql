-- SPDX-License-Identifier: AGPL-3.0-only
-- M3: deletion history for point-in-time export, trigram search index,
-- accent-insensitive text search configuration for highlighted snippets.

-- items.deleted_at only holds the latest deletion; a deleted and later
-- re-created item (same href) loses that history. One row per deletion
-- interval [deleted_at, restored_at) makes "state at time T" exact.
CREATE TABLE item_deletions (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    item_id     bigint NOT NULL REFERENCES items (id),
    deleted_at  timestamptz NOT NULL,
    restored_at timestamptz,
    CHECK (restored_at IS NULL OR restored_at >= deleted_at)
);
CREATE INDEX item_deletions_item_idx ON item_deletions (item_id, deleted_at);
CREATE UNIQUE INDEX item_deletions_open_idx ON item_deletions (item_id) WHERE restored_at IS NULL;

-- Backfill: the currently open deletions are all that is known about the past.
INSERT INTO item_deletions (item_id, deleted_at) SELECT id, deleted_at FROM items WHERE deleted_at IS NOT NULL;

-- Folded, lower-cased text of the short fields for substring / typo search.
CREATE FUNCTION archive_trgm_doc(summary text, location text, fn text, org text, emails text[]) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    RETURN lower(archive_fold(coalesce(summary, '') || ' ' || coalesce(location, '') || ' ' || coalesce(fn, '') || ' ' ||
                              coalesce(org, '') || ' ' || archive_join(emails)));

DO $$
DECLARE
    nsp text;
BEGIN
    SELECT n.nspname INTO nsp FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'pg_trgm';
    IF nsp IS NOT NULL THEN
        EXECUTE format('CREATE INDEX item_versions_trgm_idx ON item_versions USING gin '
                       '(archive_trgm_doc(summary, location, fn, org, emails) %I.gin_trgm_ops)', nsp);
    ELSE
        RAISE NOTICE 'pg_trgm not available: substring search disabled';
    END IF;
END $$;

-- ts_headline parses the original (unfolded) text; with unaccent as a
-- filtering dictionary "Renée" in a snippet matches the folded query "renee".
CREATE TEXT SEARCH CONFIGURATION archive_hl (COPY = pg_catalog.simple);
DO $$
DECLARE
    nsp text;
BEGIN
    SELECT n.nspname INTO nsp FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'unaccent';
    IF nsp IS NOT NULL THEN
        EXECUTE format('ALTER TEXT SEARCH CONFIGURATION archive_hl ALTER MAPPING FOR word, hword, hword_part, asciiword, '
                       'asciihword, hword_asciipart WITH %I.unaccent, pg_catalog.simple', nsp);
    END IF;
END $$;
