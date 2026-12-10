-- Admitted tool calls of PolicySpec quotas (max_calls_per_turn, max_calls_per_hour).
-- One row per (turn, call) so a resumed call is never counted twice; rows older than a day are pruned.
CREATE TABLE policy_tool_calls (
  id         INTEGER PRIMARY KEY,
  profile_id TEXT NOT NULL,
  tool       TEXT NOT NULL,
  turn_id    TEXT NOT NULL,
  call_id    TEXT NOT NULL,
  at_ms      INTEGER NOT NULL,
  UNIQUE (turn_id, call_id)
);
CREATE INDEX policy_tool_calls_window ON policy_tool_calls(profile_id, tool, at_ms);
CREATE INDEX policy_tool_calls_turn ON policy_tool_calls(turn_id, tool);
