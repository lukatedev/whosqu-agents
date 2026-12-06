CREATE TABLE cloudapi_windows (
  account         TEXT NOT NULL,
  phone_number_id TEXT NOT NULL,
  chat_id         TEXT NOT NULL,
  last_inbound_at INTEGER NOT NULL,
  PRIMARY KEY (account, phone_number_id, chat_id)
);

CREATE TABLE cloudapi_delivery (
  id           INTEGER PRIMARY KEY,
  account      TEXT NOT NULL,
  platform_id  TEXT NOT NULL,
  status       INTEGER NOT NULL DEFAULT 0 CHECK (status BETWEEN 0 AND 4),
  failure_code INTEGER,
  UNIQUE (account, platform_id)
);

-- Preserve tracking for provider IDs already saved by the outbox.
INSERT INTO cloudapi_delivery (account, platform_id)
SELECT DISTINCT account, platform_id FROM outbox
WHERE channel = 'cloudapi' AND state = 'sent' AND platform_id <> '';
