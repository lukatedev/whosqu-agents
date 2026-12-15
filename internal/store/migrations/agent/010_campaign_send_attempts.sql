-- Campaigns send in the background: attempts counts the transient send failures
-- of one recipient, so retries stop at a cap. Existing rows start at zero.
ALTER TABLE campaign_sends ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0);
