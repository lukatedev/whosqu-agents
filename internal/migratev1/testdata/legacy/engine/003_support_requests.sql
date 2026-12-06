-- Requests that an agent leaves for the studio, for example a plan upgrade or
-- a storage compaction (tool request_support).
CREATE TABLE support_requests (
  id         TEXT PRIMARY KEY,
  agent_id   TEXT NOT NULL,
  profile_id TEXT NOT NULL,
  kind       TEXT NOT NULL CHECK (kind IN ('plan_upgrade', 'storage_compaction', 'other')),
  text       TEXT NOT NULL,
  status     TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done')),
  created_at INTEGER NOT NULL,
  done_at    INTEGER
);
CREATE INDEX support_requests_status ON support_requests(status, created_at);
