-- Faster substring / typo search (M7 perf): the trigram index recheck and
-- the similarity rank evaluated archive_trgm_doc (unaccent per row) for
-- every candidate, ~12 µs each. The folded text is now stored once.
ALTER TABLE item_versions ADD COLUMN trgm_doc text
    GENERATED ALWAYS AS (archive_trgm_doc(summary, location, fn, org, emails)) STORED;

DO $$
DECLARE
    nsp text;
BEGIN
    SELECT n.nspname INTO nsp FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'pg_trgm';
    IF nsp IS NOT NULL THEN
        DROP INDEX IF EXISTS item_versions_trgm_idx;
        EXECUTE format('CREATE INDEX item_versions_trgm_idx ON item_versions USING gin (trgm_doc %I.gin_trgm_ops)', nsp);
    END IF;
END $$;
