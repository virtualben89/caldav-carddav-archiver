-- Split restores (M7): when the server refuses VTODO/VJOURNAL in the job's
-- new calendar (supported-calendar-component), the job creates one more new
-- calendar per refused component. Each entry: component, name, segment,
-- href ("" until created), attempted (creation request sent; resume adopts
-- by the job marker).
ALTER TABLE restore_jobs ADD COLUMN splits jsonb NOT NULL DEFAULT '[]';
