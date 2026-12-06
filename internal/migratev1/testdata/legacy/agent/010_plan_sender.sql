-- Per-sender share of the daily plan counters: a sender without owner rights
-- may use only part of the agent's daily allowance (guest_share_percent).
CREATE TABLE plan_sender_counters (
  day       TEXT NOT NULL,
  principal TEXT NOT NULL,
  kind      TEXT NOT NULL CHECK (kind IN ('ai_requests', 'tool_calls')),
  count     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, principal, kind)
);
