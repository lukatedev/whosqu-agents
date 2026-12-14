-- Post-sale reviews, contact tags and segmented campaigns (docs/features.md).
-- ref is 'order:<id>' or 'appointment:<id>' and is unique, so a delivered order
-- gets at most one review request. contact_id and conversation_id are plain
-- columns (no foreign keys) so that subject erasure deletes these rows explicitly
-- and in one place. A review is 'pending' until its request is queued, then
-- 'requested', then 'answered'; 'skipped' keeps the reason code of a refusal.
CREATE TABLE reviews (
  id              TEXT PRIMARY KEY,
  ref             TEXT NOT NULL UNIQUE,
  contact_id      TEXT NOT NULL,
  conversation_id TEXT NOT NULL,
  state           TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'requested', 'answered', 'skipped')),
  rating          INTEGER CHECK (rating IS NULL OR rating BETWEEN 1 AND 5),
  comment         TEXT NOT NULL DEFAULT '',
  skip_reason     TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  requested_at    INTEGER,
  answered_at     INTEGER
);
CREATE INDEX reviews_contact ON reviews(contact_id, state, requested_at);

-- Operator labels for campaign segments, set through the admin API.
CREATE TABLE contact_tags (
  contact_id TEXT NOT NULL,
  tag        TEXT NOT NULL CHECK (length(tag) BETWEEN 1 AND 32),
  PRIMARY KEY (contact_id, tag)
);
CREATE INDEX contact_tags_tag ON contact_tags(tag);

-- A campaign is one message to a segment of contacts; segment keeps the filter.
CREATE TABLE campaigns (
  id         TEXT PRIMARY KEY,
  segment    TEXT NOT NULL CHECK (json_valid(segment)),
  text       TEXT NOT NULL DEFAULT '',
  template   TEXT NOT NULL DEFAULT '',
  language   TEXT NOT NULL DEFAULT '',
  status     TEXT NOT NULL DEFAULT 'sending' CHECK (status IN ('sending', 'done')),
  total      INTEGER NOT NULL DEFAULT 0 CHECK (total >= 0),
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

-- One row per recipient: the primary key makes a repeated confirmation a no-op.
CREATE TABLE campaign_sends (
  campaign_id TEXT NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
  contact_id  TEXT NOT NULL,
  state       TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'queued', 'skipped')),
  reason      TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (campaign_id, contact_id)
);
CREATE INDEX campaign_sends_contact ON campaign_sends(contact_id);
