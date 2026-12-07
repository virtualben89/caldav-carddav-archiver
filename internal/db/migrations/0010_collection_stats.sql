-- Maintained archive counters (M7): the dashboard, account and collection
-- pages and /metrics counted items and versions with correlated count(*)
-- over the whole archive on every request. collection_stats holds the
-- counts per collection; statement-level triggers with transition tables
-- keep them exact in the same transaction as every write (sync, retention,
-- purge), aggregated per statement so bulk deletes stay cheap.
CREATE TABLE collection_stats (
    collection_id bigint PRIMARY KEY REFERENCES collections (id) ON DELETE CASCADE,
    items         bigint NOT NULL DEFAULT 0,
    deleted       bigint NOT NULL DEFAULT 0,
    versions      bigint NOT NULL DEFAULT 0
);

INSERT INTO collection_stats (collection_id, items, deleted, versions)
SELECT c.id,
    (SELECT count(*) FROM items i WHERE i.collection_id = c.id),
    (SELECT count(*) FROM items i WHERE i.collection_id = c.id AND i.deleted_at IS NOT NULL),
    (SELECT count(*) FROM item_versions v JOIN items i ON i.id = v.item_id WHERE i.collection_id = c.id)
FROM collections c;

-- Adds signed deltas per collection.
CREATE FUNCTION archive_stats_add(d jsonb) RETURNS void LANGUAGE sql AS $$
    INSERT INTO collection_stats (collection_id, items, deleted, versions)
    SELECT (x->>'c')::bigint, (x->>'i')::bigint, (x->>'d')::bigint, (x->>'v')::bigint FROM jsonb_array_elements(d) x
    ON CONFLICT (collection_id) DO UPDATE SET items = collection_stats.items + excluded.items,
        deleted = collection_stats.deleted + excluded.deleted, versions = collection_stats.versions + excluded.versions
$$;

CREATE FUNCTION archive_items_ins() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM archive_stats_add(coalesce((SELECT jsonb_agg(jsonb_build_object('c', collection_id, 'i', n, 'd', dl, 'v', 0))
        FROM (SELECT collection_id, count(*) AS n, count(*) FILTER (WHERE deleted_at IS NOT NULL) AS dl FROM new_rows GROUP BY 1) g), '[]'));
    RETURN NULL;
END $$;

CREATE FUNCTION archive_items_del() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM archive_stats_add(coalesce((SELECT jsonb_agg(jsonb_build_object('c', collection_id, 'i', -n, 'd', -dl, 'v', 0))
        FROM (SELECT o.collection_id, count(*) AS n, count(*) FILTER (WHERE o.deleted_at IS NOT NULL) AS dl FROM old_rows o
            WHERE EXISTS (SELECT 1 FROM collections c WHERE c.id = o.collection_id) GROUP BY 1) g), '[]'));
    RETURN NULL;
END $$;

-- Only rows whose deletion state or collection changed count.
CREATE FUNCTION archive_items_upd() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM archive_stats_add(coalesce((SELECT jsonb_agg(jsonb_build_object('c', c, 'i', i, 'd', d, 'v', 0)) FROM (
        SELECT c, sum(i) AS i, sum(d) AS d FROM (
            SELECT o.collection_id AS c, -1 AS i, -(o.deleted_at IS NOT NULL)::int AS d FROM old_rows o JOIN new_rows n USING (id)
                WHERE (o.deleted_at IS NULL) <> (n.deleted_at IS NULL) OR o.collection_id <> n.collection_id
            UNION ALL
            SELECT n.collection_id, 1, (n.deleted_at IS NOT NULL)::int FROM old_rows o JOIN new_rows n USING (id)
                WHERE (o.deleted_at IS NULL) <> (n.deleted_at IS NULL) OR o.collection_id <> n.collection_id) x
        GROUP BY c) g), '[]'));
    RETURN NULL;
END $$;

-- Versions are always deleted before their items (no cascades), so the item
-- row still tells the collection.
CREATE FUNCTION archive_versions_ins() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM archive_stats_add(coalesce((SELECT jsonb_agg(jsonb_build_object('c', collection_id, 'i', 0, 'd', 0, 'v', n))
        FROM (SELECT i.collection_id, count(*) AS n FROM new_rows v JOIN items i ON i.id = v.item_id GROUP BY 1) g), '[]'));
    RETURN NULL;
END $$;

CREATE FUNCTION archive_versions_del() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM archive_stats_add(coalesce((SELECT jsonb_agg(jsonb_build_object('c', collection_id, 'i', 0, 'd', 0, 'v', -n))
        FROM (SELECT i.collection_id, count(*) AS n FROM old_rows v JOIN items i ON i.id = v.item_id GROUP BY 1) g), '[]'));
    RETURN NULL;
END $$;

CREATE TRIGGER items_stats_ins AFTER INSERT ON items REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION archive_items_ins();
CREATE TRIGGER items_stats_del AFTER DELETE ON items REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION archive_items_del();
CREATE TRIGGER items_stats_upd AFTER UPDATE ON items REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION archive_items_upd();
CREATE TRIGGER item_versions_stats_ins AFTER INSERT ON item_versions REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION archive_versions_ins();
-- Searches without text (filters, date range) list the newest current
-- versions first: walk versions by fetch time and find their item.
CREATE INDEX item_versions_fetched_idx ON item_versions (fetched_at DESC, id DESC);
CREATE INDEX items_current_version_idx ON items (current_version_id);

CREATE TRIGGER item_versions_stats_del AFTER DELETE ON item_versions REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION archive_versions_del();
