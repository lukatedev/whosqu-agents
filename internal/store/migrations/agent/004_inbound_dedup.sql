-- Cross-channel inbound dedup. One row per accepted inbound message, keyed by the
-- normalized chat and the external message id so the same customer message
-- arriving through two channels (cloudapi and wa-bridge) is enqueued once.
-- content_hash (sha256 of normalized text plus attachment sizes and MIME types,
-- empty when the message has no content) backs a short secondary window that
-- catches the same message delivered with different ids. Rows are pruned by the
-- inbox after 24 hours.
CREATE TABLE inbound_dedup (
  normalized_chat_id  TEXT NOT NULL,
  external_message_id TEXT NOT NULL,
  channel             TEXT NOT NULL,
  content_hash        TEXT NOT NULL DEFAULT '',
  seen_at             INTEGER NOT NULL,
  PRIMARY KEY (normalized_chat_id, external_message_id)
) WITHOUT ROWID;
CREATE INDEX inbound_dedup_hash ON inbound_dedup(normalized_chat_id, content_hash, seen_at);
CREATE INDEX inbound_dedup_seen ON inbound_dedup(seen_at);
