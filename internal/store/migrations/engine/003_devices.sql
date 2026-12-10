-- engine.db v3: paired devices (mobile/desktop apps). A device proves possession
-- of an Ed25519 key; only hashes of pairing codes and access tokens are stored.
-- Timestamps are Unix milliseconds. Deleting a tenant removes its devices, which
-- cascades to their tokens and push rows, so a deleted tenant's devices stop working.

CREATE TABLE devices (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  role       TEXT NOT NULL CHECK (role IN ('studio', 'client')),
  scope      TEXT NOT NULL CHECK (scope IN ('unscoped', 'tenant')),
  tenant_id  TEXT REFERENCES tenants(id) ON DELETE CASCADE,
  scopes     TEXT NOT NULL DEFAULT '', -- comma-separated allowlist
  public_key BLOB NOT NULL UNIQUE CHECK (length(public_key) = 32),
  created_at INTEGER NOT NULL,
  last_seen  INTEGER,
  revoked_at INTEGER,
  CHECK (
    (role != 'client' OR (scope = 'tenant' AND tenant_id IS NOT NULL AND tenant_id != '')) AND
    (scope != 'unscoped' OR tenant_id IS NULL) AND
    (scope != 'tenant' OR (tenant_id IS NOT NULL AND tenant_id != ''))
  )
);
CREATE INDEX devices_tenant ON devices(tenant_id);

CREATE TABLE device_pair_codes (
  code_hash  BLOB PRIMARY KEY, -- SHA-256 of the normalized code, never the code
  role       TEXT NOT NULL CHECK (role IN ('studio', 'client')),
  scope      TEXT NOT NULL CHECK (scope IN ('unscoped', 'tenant')),
  tenant_id  TEXT REFERENCES tenants(id) ON DELETE CASCADE,
  scopes     TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER,
  CHECK (
    (role != 'client' OR (scope = 'tenant' AND tenant_id IS NOT NULL AND tenant_id != '')) AND
    (scope != 'unscoped' OR tenant_id IS NULL) AND
    (scope != 'tenant' OR (tenant_id IS NOT NULL AND tenant_id != ''))
  )
);
CREATE INDEX device_pair_codes_expires ON device_pair_codes(expires_at);

CREATE TABLE device_tokens (
  hash       BLOB PRIMARY KEY, -- SHA-256 of the raw token; its first 12 bytes are the public token id
  device_id  TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX device_tokens_device ON device_tokens(device_id);
CREATE INDEX device_tokens_expires ON device_tokens(expires_at);
CREATE INDEX device_tokens_id ON device_tokens(substr(hash, 1, 12));

CREATE TABLE device_push (
  device_id  TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL CHECK (kind IN ('unifiedpush', 'ntfy', 'webhook')),
  endpoint   TEXT NOT NULL,
  salt       BLOB NOT NULL,
  created_at INTEGER NOT NULL
);
