-- Plan enforcement: per-day counters of AI requests and tool calls, and the
-- limit notices already sent to the owners (once per limit per day).
CREATE TABLE plan_counters (
  day   TEXT NOT NULL,
  kind  TEXT NOT NULL CHECK (kind IN ('ai_requests', 'tool_calls')),
  count INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, kind)
);

CREATE TABLE plan_notices (
  day        TEXT NOT NULL,
  limit_name TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (day, limit_name)
);
