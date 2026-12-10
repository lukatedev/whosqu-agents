-- engine.db v2: persistent Web Panel sessions. Only hashes are stored: the
-- session id lives in the browser cookie and the admin bearer token is never
-- kept; a session is bound to an admin token by its id and dies with it.
CREATE TABLE panel_sessions (
  session_hash BLOB PRIMARY KEY,
  token_id     TEXT NOT NULL,
  role         TEXT NOT NULL CHECK (role IN ('studio', 'lead', 'client')),
  scope        TEXT NOT NULL CHECK (scope IN ('unscoped', 'tenant')),
  tenant_id    TEXT,
  csrf_hash    BLOB NOT NULL,
  created_at   INTEGER NOT NULL,
  last_seen    INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL
);
CREATE INDEX panel_sessions_token ON panel_sessions(token_id);
CREATE INDEX panel_sessions_expires ON panel_sessions(expires_at);
