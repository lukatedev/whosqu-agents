-- F-091: when the operator corrected the display name of a contact; the name
-- the platform reports no longer replaces it. NULL while uncorrected.
ALTER TABLE contacts ADD COLUMN name_corrected_at INTEGER;
