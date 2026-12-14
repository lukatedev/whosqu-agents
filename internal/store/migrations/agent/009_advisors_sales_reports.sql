-- Multi-advisor handoff routing and the background sales analyst (docs/features.md).
-- assigned_to is the principal (a staff contact) a handoff was given to, or ''
-- while nobody is assigned. It is a plain column: the handoff row is deleted when
-- the conversation returns to the bot, which frees the advisor's capacity.
ALTER TABLE handoffs ADD COLUMN assigned_to TEXT NOT NULL DEFAULT '';
CREATE INDEX handoffs_assigned ON handoffs(assigned_to) WHERE assigned_to != '';

-- One deterministic report per local day (day is YYYY-MM-DD in the agent time
-- zone). metrics is JSON of counts, product codes and averages only: never
-- message text, names or contact data.
CREATE TABLE sales_reports (
  day        TEXT PRIMARY KEY CHECK (length(day) = 10),
  created_at INTEGER NOT NULL,
  metrics    TEXT NOT NULL CHECK (json_valid(metrics))
);
