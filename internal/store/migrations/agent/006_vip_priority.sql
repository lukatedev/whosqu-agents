-- VIP contacts and handoff routing metadata (docs/features.md, sales behaviours).
-- vip is set by an operator or the client through the admin API and read at
-- inbound time to raise a customer.priority event. A handoff keeps a priority
-- ('high' when the contact is VIP or the message was detected urgent) and
-- whether it started outside business hours.
ALTER TABLE contacts ADD COLUMN vip INTEGER NOT NULL DEFAULT 0 CHECK (vip IN (0, 1));
ALTER TABLE handoffs ADD COLUMN priority TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'high'));
ALTER TABLE handoffs ADD COLUMN out_of_hours INTEGER NOT NULL DEFAULT 0 CHECK (out_of_hours IN (0, 1));
