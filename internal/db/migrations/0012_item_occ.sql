-- Fast date filter (M7 perf). The GiST index on item_versions.occ only
-- knows the bounds of a multirange, so every long series is a candidate for
-- any date and its full occurrence list has to be rechecked. item_occ holds
-- the occurrences of the *current* version of each item split per UTC year:
-- candidates shrink to the current versions and a recheck reads one year.
-- Row triggers keep it in sync with items.current_version_id and
-- item_versions.occ (sync, re-extraction, purge), so no write path changes.
-- They fire only when those columns change and do primary-key lookups only,
-- so other updates cost nothing and stale statistics cannot turn them into
-- scans (statement triggers with transition tables cost ~10 ms per update).
CREATE TABLE item_occ (
    item_id bigint NOT NULL REFERENCES items (id) ON DELETE CASCADE,
    yr int NOT NULL,
    occ tstzmultirange NOT NULL,
    PRIMARY KEY (item_id, yr)
);

-- A SQL function is planned per call, with the actual ids.
CREATE FUNCTION archive_item_occ_refresh(item bigint, version bigint) RETURNS void LANGUAGE sql AS $$
    DELETE FROM item_occ WHERE item_id = item;
    INSERT INTO item_occ (item_id, yr, occ)
        SELECT item, coalesce(extract(year FROM lower(r)), 0)::int, range_agg(r)
        FROM item_versions v, unnest(v.occ) r WHERE v.id = version GROUP BY 2;
$$;

CREATE FUNCTION archive_item_occ_items() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM archive_item_occ_refresh(NEW.id, NEW.current_version_id);
    RETURN NULL;
END $$;

CREATE FUNCTION archive_item_occ_versions() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM items WHERE id = NEW.item_id AND current_version_id = NEW.id) THEN
        PERFORM archive_item_occ_refresh(NEW.item_id, NEW.id);
    END IF;
    RETURN NULL;
END $$;

-- Items are inserted before their first version (current_version_id NULL),
-- so INSERT needs no trigger.
CREATE TRIGGER items_occ AFTER UPDATE OF current_version_id ON items FOR EACH ROW
    WHEN (NEW.current_version_id IS DISTINCT FROM OLD.current_version_id) EXECUTE FUNCTION archive_item_occ_items();
CREATE TRIGGER item_versions_occ AFTER UPDATE OF occ ON item_versions FOR EACH ROW
    WHEN (NEW.occ IS DISTINCT FROM OLD.occ) EXECUTE FUNCTION archive_item_occ_versions();

INSERT INTO item_occ (item_id, yr, occ)
    SELECT i.id, coalesce(extract(year FROM lower(r)), 0)::int, range_agg(r)
    FROM items i JOIN item_versions v ON v.id = i.current_version_id, unnest(v.occ) r GROUP BY 1, 2;

CREATE INDEX item_occ_occ_idx ON item_occ USING gist (occ);
