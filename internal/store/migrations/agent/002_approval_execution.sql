-- Persist whether an approval targets a host-execution tool (core.ToolDef.Execution),
-- captured when the approval is requested. Execution approvals are decided only by
-- a live owner in a direct chat.
ALTER TABLE approvals ADD COLUMN execution INTEGER NOT NULL DEFAULT 0 CHECK (execution IN (0, 1));

-- One-time backfill for rows written before the flag existed. Runtime code never
-- infers execution from tool names.
UPDATE approvals SET execution = 1 WHERE tool IN ('pc_exec', 'claude_code_task', 'claude_message');
