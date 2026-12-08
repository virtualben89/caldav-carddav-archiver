-- Recurrence-aware date filter (M7): every event/task version gets the
-- multirange of its occurrences (RRULE/RDATE/EXDATE/overrides expanded with
-- bounds, custom VTIMEZONEs and Windows zone names resolved; see
-- internal/extract). The search date filter is "occ && [from, to)".
ALTER TABLE item_versions ADD COLUMN occ tstzmultirange;

-- Existing rows start with the previous single-range semantics (same result
-- as the old filter); serve re-extracts recurring and zone-dependent rows in
-- the background (settings key extract_version).
UPDATE item_versions SET occ = tstzmultirange(tstzrange(coalesce(dtstart, due), coalesce(dtend, due, dtstart), '[]'))
    WHERE coalesce(dtstart, due) IS NOT NULL AND coalesce(dtend, due, dtstart) >= coalesce(dtstart, due);
UPDATE item_versions SET occ = tstzmultirange(tstzrange(coalesce(dtstart, due), coalesce(dtstart, due), '[]'))
    WHERE occ IS NULL AND coalesce(dtstart, due) IS NOT NULL;

CREATE INDEX item_versions_occ_idx ON item_versions USING gist (occ);
