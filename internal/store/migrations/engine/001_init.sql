-- engine.db v1: tenant registry, scoped admin tokens, hash-chained admin audit,
-- usage rollups, host daily budget cap, support requests, and engine state.
-- Timestamps in every schema are Unix milliseconds.

CREATE TABLE tenants (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  paused     INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
  plan       TEXT NOT NULL DEFAULT '',
  timezone   TEXT NOT NULL DEFAULT 'UTC', -- IANA
  lead       INTEGER NOT NULL DEFAULT 0 CHECK (lead IN (0, 1)), -- at most one per engine
  created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX tenants_one_lead ON tenants(lead) WHERE lead = 1;

CREATE TABLE admin_tokens (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  hash       BLOB NOT NULL UNIQUE, -- hash of the token, never the token
  role       TEXT NOT NULL DEFAULT 'studio' CHECK (role IN ('studio', 'lead', 'client')),
  scope      TEXT NOT NULL DEFAULT 'tenant' CHECK (scope IN ('unscoped', 'tenant')),
  tenant_id  TEXT CHECK (
    (role != 'client' OR (scope = 'tenant' AND tenant_id IS NOT NULL AND tenant_id != '')) AND
    (role != 'lead' OR (scope = 'unscoped' AND tenant_id IS NULL)) AND
    (scope != 'unscoped' OR tenant_id IS NULL) AND
    (scope != 'tenant' OR (tenant_id IS NOT NULL AND tenant_id != ''))
  ),
  created_at INTEGER NOT NULL,
  revoked_at INTEGER
);
CREATE INDEX admin_tokens_tenant ON admin_tokens(tenant_id);

CREATE TABLE admin_audit (
  id              INTEGER PRIMARY KEY,
  at              INTEGER NOT NULL,
  token_id        TEXT,
  role            TEXT CHECK (role IS NULL OR role IN ('studio', 'lead', 'client')),
  action          TEXT NOT NULL,
  target_redacted TEXT NOT NULL DEFAULT '',
  decision        TEXT NOT NULL CHECK (decision IN ('allow', 'deny')),
  prev_hash       TEXT NOT NULL DEFAULT '',
  row_hash        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX admin_audit_at ON admin_audit(at);

CREATE TABLE usage_rollup (
  tenant_id      TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  day            TEXT NOT NULL, -- YYYY-MM-DD in the tenant time zone
  model          TEXT NOT NULL,
  requests       INTEGER NOT NULL DEFAULT 0,
  input_tokens   INTEGER NOT NULL DEFAULT 0,
  output_tokens  INTEGER NOT NULL DEFAULT 0,
  cost_micro_usd INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, day, model)
);

-- Global host USD circuit breaker across all tenants on this host.
CREATE TABLE host_budget_day (
  day            TEXT PRIMARY KEY, -- YYYY-MM-DD (UTC)
  cost_micro_usd INTEGER NOT NULL DEFAULT 0 CHECK (cost_micro_usd >= 0)
);

-- Requests left for operators (registered in SubjectHandler for data-subject erasure).
CREATE TABLE support_requests (
  id           TEXT PRIMARY KEY,
  tenant_id    TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
  profile_id   TEXT NOT NULL,
  principal_id TEXT NOT NULL DEFAULT '',
  kind         TEXT NOT NULL CHECK (kind IN ('plan_upgrade', 'storage_compaction', 'other')),
  text         TEXT NOT NULL,
  status       TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done')),
  created_at   INTEGER NOT NULL,
  done_at      INTEGER
);
CREATE INDEX support_requests_status ON support_requests(status, created_at);
CREATE INDEX support_requests_sender ON support_requests(tenant_id, principal_id, status);

-- Engine-wide switches such as the global pause.
CREATE TABLE engine_state (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
