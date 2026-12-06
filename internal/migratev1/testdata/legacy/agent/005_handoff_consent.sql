-- F-088: conversations a person has taken over from the bot. A row means the
-- engine stores inbound messages without calling a model.
CREATE TABLE handoffs (
  conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
  cause           TEXT NOT NULL CHECK (cause IN ('escalation', 'request', 'operator')),
  started_at      INTEGER NOT NULL
);

-- F-089: when the contact asked to receive no messages; NULL while they may.
ALTER TABLE contacts ADD COLUMN opt_out_at INTEGER;
