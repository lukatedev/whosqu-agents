-- engine.db: agent registry, admin tokens and usage rollup.
-- Timestamps in every schema are Unix milliseconds.

CREATE TABLE agents (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  paused     INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
  created_at INTEGER NOT NULL
);

CREATE TABLE admin_tokens (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  hash       BLOB NOT NULL UNIQUE, -- hash of the token, never the token
  created_at INTEGER NOT NULL,
  revoked_at INTEGER
);

CREATE TABLE admin_audit (
  id       INTEGER PRIMARY KEY,
  at       INTEGER NOT NULL,
  token_id TEXT,
  action   TEXT NOT NULL,
  target   TEXT NOT NULL DEFAULT '',
  decision TEXT NOT NULL CHECK (decision IN ('allow', 'deny'))
);

CREATE TABLE usage_rollup (
  agent_id       TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  day            TEXT NOT NULL, -- YYYY-MM-DD in the agent time zone
  model          TEXT NOT NULL,
  requests       INTEGER NOT NULL DEFAULT 0,
  input_tokens   INTEGER NOT NULL DEFAULT 0,
  output_tokens  INTEGER NOT NULL DEFAULT 0,
  cost_micro_usd INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (agent_id, day, model)
);

-- Engine-wide switches such as the global pause.
CREATE TABLE engine_state (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
