-- The sender behind a support request, so that one person cannot fill the
-- backlog of the agent. Rows written before this column have no sender.
ALTER TABLE support_requests ADD COLUMN principal_id TEXT NOT NULL DEFAULT '';
CREATE INDEX support_requests_sender ON support_requests(agent_id, principal_id, status);
