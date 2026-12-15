-- A person who reads a direct chat on the business phone takes it over until a
-- newer message stays unread for a while (docs/whatsapp-topologies.md).
-- read_through is the arrival time of the newest message they read.
CREATE TABLE chat_reads (
  conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
  read_through    INTEGER NOT NULL
);

-- 1 when the handoff ends by itself once a message stays unread: a person
-- answered from the phone. 0 keeps the chat until someone releases it.
ALTER TABLE handoffs ADD COLUMN auto_resume INTEGER NOT NULL DEFAULT 0 CHECK (auto_resume IN (0, 1));
