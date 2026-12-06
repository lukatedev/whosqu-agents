ALTER TABLE admin_tokens ADD COLUMN role TEXT NOT NULL DEFAULT 'studio' CHECK (role IN ('studio', 'lead', 'client'));
ALTER TABLE admin_tokens ADD COLUMN agent_id TEXT CHECK ((role != 'client' OR agent_id IS NOT NULL AND agent_id != '') AND (role != 'lead' OR agent_id IS NULL));
ALTER TABLE admin_audit ADD COLUMN role TEXT CHECK (role IS NULL OR role IN ('studio', 'lead', 'client'));
