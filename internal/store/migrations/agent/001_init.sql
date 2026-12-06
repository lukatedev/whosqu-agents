-- agent.db v1: per-tenant isolated SQLite schema.
-- Timestamps in every schema are Unix milliseconds.
-- Profile ids refer to configuration files, not to a table.

-- Contacts and identities (LID, JID, phone, BSUID, and user_id map to one contact).
CREATE TABLE contacts (
  id                TEXT PRIMARY KEY,
  display_name      TEXT NOT NULL DEFAULT '',
  trust             TEXT NOT NULL DEFAULT 'untrusted' CHECK (trust IN ('untrusted', 'customer', 'staff', 'owner', 'system')),
  consent_at        INTEGER,
  consent_version   TEXT,
  intl_consent_at   INTEGER, -- cross-border processing consent
  opt_out_at        INTEGER, -- NULL while contact may receive messages
  name_corrected_at INTEGER, -- NULL while platform display name may update
  audit_hmac_salt   BLOB,    -- per-contact salt deleted on data-subject erasure
  created_at        INTEGER NOT NULL
);

CREATE TABLE contact_identities (
  platform   TEXT NOT NULL, -- whatsapp, cloudapi, webrelay
  kind       TEXT NOT NULL, -- lid, jid, phone, bsuid, user_id
  value      TEXT NOT NULL,
  contact_id TEXT NOT NULL REFERENCES contacts(id) ON DELETE CASCADE,
  PRIMARY KEY (platform, kind, value)
);
CREATE INDEX contact_identities_contact ON contact_identities(contact_id);

-- Short-term memory.
CREATE TABLE conversations (
  id               TEXT PRIMARY KEY,
  channel          TEXT NOT NULL,
  account          TEXT NOT NULL,
  chat_id          TEXT NOT NULL,
  group_id         TEXT NOT NULL DEFAULT '',
  profile_id       TEXT NOT NULL,
  principal_id     TEXT NOT NULL DEFAULT '', -- direct-chat owner for fast SQL history isolation
  created_at       INTEGER NOT NULL,
  last_activity_at INTEGER NOT NULL,
  reset_seq        INTEGER NOT NULL DEFAULT 0, -- messages up to here are out of context
  consolidated_seq INTEGER NOT NULL DEFAULT 0,
  UNIQUE (channel, account, chat_id, profile_id)
);
CREATE INDEX conversations_profile_principal ON conversations(profile_id, principal_id, last_activity_at);

CREATE TABLE messages (
  seq             INTEGER PRIMARY KEY AUTOINCREMENT,
  id              TEXT NOT NULL UNIQUE,
  conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  turn_id         TEXT,
  contact_id      TEXT REFERENCES contacts(id) ON DELETE SET NULL,
  role            TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'tool')),
  parts_json      TEXT NOT NULL CHECK (json_valid(parts_json)),
  tainted         INTEGER NOT NULL DEFAULT 0 CHECK (tainted IN (0, 1)),
  tokens          INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);
CREATE INDEX messages_conversation ON messages(conversation_id, seq);

CREATE TABLE compactions (
  id              TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  version         INTEGER NOT NULL,
  from_seq        INTEGER NOT NULL,
  to_seq          INTEGER NOT NULL,
  summary         TEXT NOT NULL,
  tainted         INTEGER NOT NULL DEFAULT 0 CHECK (tainted IN (0, 1)),
  model           TEXT NOT NULL,
  created_at      INTEGER NOT NULL,
  UNIQUE (conversation_id, version)
);

-- Durable queues and turn journal.
CREATE TABLE inbox (
  id              TEXT PRIMARY KEY,
  channel         TEXT NOT NULL,
  account         TEXT NOT NULL,
  platform_id     TEXT NOT NULL,
  payload_json    TEXT NOT NULL CHECK (json_valid(payload_json)),
  state           TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'claimed', 'done', 'dead')),
  attempts        INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL DEFAULT 0,
  lease_until     INTEGER,
  error           TEXT,
  received_at     INTEGER NOT NULL,
  UNIQUE (channel, account, platform_id) -- idempotency key
);
CREATE INDEX inbox_pending ON inbox(state, next_attempt_at);

CREATE TABLE outbox (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  idempotency_key TEXT NOT NULL UNIQUE,
  channel         TEXT NOT NULL,
  account         TEXT NOT NULL,
  chat_id         TEXT NOT NULL,
  payload_json    TEXT NOT NULL CHECK (json_valid(payload_json)),
  state           TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'claimed', 'sent', 'dead')),
  attempts        INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL DEFAULT 0,
  lease_until     INTEGER,
  platform_id     TEXT,
  error           TEXT,
  created_at      INTEGER NOT NULL,
  sent_at         INTEGER,
  dead_at         INTEGER
);
CREATE INDEX outbox_pending ON outbox(state, next_attempt_at);

-- Durable per-piece/attachment resume state for multi-part outbound sends.
CREATE TABLE outbox_progress (
  outbox_id   INTEGER NOT NULL REFERENCES outbox(id) ON DELETE CASCADE,
  piece_index INTEGER NOT NULL CHECK (piece_index >= 0),
  platform_id TEXT NOT NULL,
  sent_at     INTEGER NOT NULL,
  PRIMARY KEY (outbox_id, piece_index)
);

CREATE TABLE turns (
  id              TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  inbox_id        TEXT UNIQUE, -- NULL for scheduled turns
  state           TEXT NOT NULL CHECK (state IN ('running', 'waiting_approval', 'done', 'failed')),
  error           TEXT,
  started_at      INTEGER NOT NULL,
  finished_at     INTEGER
);

-- One row per tool call, written before execution, so effects are not repeated.
CREATE TABLE tool_calls (
  turn_id     TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
  call_id     TEXT NOT NULL,
  tool        TEXT NOT NULL,
  effect      TEXT NOT NULL CHECK (effect IN ('read', 'write_internal', 'write_sensitive', 'external')),
  args_hash   TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('started', 'done', 'failed', 'denied')),
  result_json TEXT CHECK (result_json IS NULL OR json_valid(result_json)),
  started_at  INTEGER NOT NULL,
  finished_at INTEGER,
  PRIMARY KEY (turn_id, call_id)
);

-- Embeddings stored as little-endian float32 with model and dimension.
CREATE TABLE vectors (
  seq        INTEGER PRIMARY KEY AUTOINCREMENT, -- rowid used in the vec0 index
  kind       TEXT NOT NULL CHECK (kind IN ('memory', 'episode', 'chunk')),
  ref_id     TEXT NOT NULL,
  model      TEXT NOT NULL,
  dim        INTEGER NOT NULL CHECK (dim > 0),
  embedding  BLOB NOT NULL CHECK (length(embedding) = dim * 4),
  created_at INTEGER NOT NULL,
  UNIQUE (kind, ref_id, model, dim)
);

-- Extra profiles that may read an item with scope 'shared'.
CREATE TABLE audience (
  kind       TEXT NOT NULL CHECK (kind IN ('memory', 'episode')),
  ref_id     TEXT NOT NULL,
  profile_id TEXT NOT NULL,
  PRIMARY KEY (kind, ref_id, profile_id)
);

-- Semantic memory. ON DELETE RESTRICT prevents orphaning contact_id to NULL.
CREATE TABLE memories (
  seq           INTEGER PRIMARY KEY,
  id            TEXT NOT NULL UNIQUE,
  scope         TEXT NOT NULL DEFAULT 'private' CHECK (scope IN ('private', 'shared', 'team', 'public')),
  owner_profile TEXT NOT NULL,
  contact_id    TEXT REFERENCES contacts(id) ON DELETE RESTRICT, -- data subject
  title         TEXT NOT NULL DEFAULT '',
  content       TEXT NOT NULL,
  tags          TEXT NOT NULL DEFAULT '',
  pinned        INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
  provenance    TEXT NOT NULL DEFAULT 'untrusted' CHECK (provenance IN ('untrusted', 'customer', 'staff', 'owner', 'system')),
  source_ref    TEXT NOT NULL DEFAULT '',
  supersedes_id TEXT,
  valid_from    INTEGER NOT NULL,
  valid_to      INTEGER, -- NULL while valid
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);
CREATE INDEX memories_visibility ON memories(owner_profile, scope, valid_to);
CREATE INDEX memories_contact ON memories(contact_id);

CREATE VIRTUAL TABLE memories_fts USING fts5(
  title, content, tags,
  content='memories', content_rowid='seq',
  tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER memories_ai AFTER INSERT ON memories BEGIN
  INSERT INTO memories_fts(rowid, title, content, tags) VALUES (new.seq, new.title, new.content, new.tags);
END;
CREATE TRIGGER memories_au AFTER UPDATE OF title, content, tags ON memories BEGIN
  INSERT INTO memories_fts(memories_fts, rowid, title, content, tags) VALUES ('delete', old.seq, old.title, old.content, old.tags);
  INSERT INTO memories_fts(rowid, title, content, tags) VALUES (new.seq, new.title, new.content, new.tags);
  DELETE FROM vectors WHERE kind = 'memory' AND ref_id = old.id;
END;
CREATE TRIGGER memories_ad AFTER DELETE ON memories BEGIN
  INSERT INTO memories_fts(memories_fts, rowid, title, content, tags) VALUES ('delete', old.seq, old.title, old.content, old.tags);
  DELETE FROM vectors WHERE kind = 'memory' AND ref_id = old.id;
  DELETE FROM audience WHERE kind = 'memory' AND ref_id = old.id;
END;

-- Episodic memory. ON DELETE RESTRICT prevents orphaning contact_id to NULL.
CREATE TABLE episodes (
  seq             INTEGER PRIMARY KEY,
  id              TEXT NOT NULL UNIQUE,
  scope           TEXT NOT NULL DEFAULT 'private' CHECK (scope IN ('private', 'shared', 'team', 'public')),
  owner_profile   TEXT NOT NULL,
  contact_id      TEXT REFERENCES contacts(id) ON DELETE RESTRICT,
  conversation_id TEXT REFERENCES conversations(id) ON DELETE SET NULL,
  title           TEXT NOT NULL DEFAULT '',
  summary         TEXT NOT NULL,
  tags            TEXT NOT NULL DEFAULT '',
  provenance      TEXT NOT NULL DEFAULT 'untrusted' CHECK (provenance IN ('untrusted', 'customer', 'staff', 'owner', 'system')),
  source_ref      TEXT NOT NULL DEFAULT '',
  occurred_at     INTEGER NOT NULL,
  created_at      INTEGER NOT NULL
);
CREATE INDEX episodes_visibility ON episodes(owner_profile, scope, occurred_at);
CREATE INDEX episodes_contact ON episodes(contact_id);

CREATE VIRTUAL TABLE episodes_fts USING fts5(
  title, summary, tags,
  content='episodes', content_rowid='seq',
  tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER episodes_ai AFTER INSERT ON episodes BEGIN
  INSERT INTO episodes_fts(rowid, title, summary, tags) VALUES (new.seq, new.title, new.summary, new.tags);
END;
CREATE TRIGGER episodes_au AFTER UPDATE OF title, summary, tags ON episodes BEGIN
  INSERT INTO episodes_fts(episodes_fts, rowid, title, summary, tags) VALUES ('delete', old.seq, old.title, old.summary, old.tags);
  INSERT INTO episodes_fts(rowid, title, summary, tags) VALUES (new.seq, new.title, new.summary, new.tags);
  DELETE FROM vectors WHERE kind = 'episode' AND ref_id = old.id;
END;
CREATE TRIGGER episodes_ad AFTER DELETE ON episodes BEGIN
  INSERT INTO episodes_fts(episodes_fts, rowid, title, summary, tags) VALUES ('delete', old.seq, old.title, old.summary, old.tags);
  DELETE FROM vectors WHERE kind = 'episode' AND ref_id = old.id;
  DELETE FROM audience WHERE kind = 'episode' AND ref_id = old.id;
END;

CREATE TABLE memory_proposals (
  id               TEXT PRIMARY KEY,
  action           TEXT NOT NULL CHECK (action IN ('add', 'update', 'delete')),
  target_id        TEXT,
  op_json          TEXT NOT NULL CHECK (json_valid(op_json)),
  reason           TEXT NOT NULL,
  proposer_profile TEXT NOT NULL,
  proposer_contact TEXT REFERENCES contacts(id) ON DELETE SET NULL,
  provenance       TEXT NOT NULL DEFAULT 'untrusted' CHECK (provenance IN ('untrusted', 'customer', 'staff', 'owner', 'system')),
  state            TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'approved', 'rejected')),
  decided_by       TEXT,
  decided_at       INTEGER,
  decision_reason  TEXT,
  created_at       INTEGER NOT NULL
);

-- Change log used for undo.
CREATE TABLE changes (
  seq           INTEGER PRIMARY KEY AUTOINCREMENT,
  id            TEXT NOT NULL UNIQUE,
  entity        TEXT NOT NULL CHECK (entity IN ('memory', 'episode', 'document')),
  entity_id     TEXT NOT NULL,
  action        TEXT NOT NULL CHECK (action IN ('add', 'update', 'supersede', 'delete', 'undo')),
  before_json   TEXT CHECK (before_json IS NULL OR json_valid(before_json)),
  after_json    TEXT CHECK (after_json IS NULL OR json_valid(after_json)),
  reason        TEXT NOT NULL,
  actor_profile TEXT NOT NULL,
  actor_contact TEXT,
  undoes_id     TEXT UNIQUE REFERENCES changes(id) ON DELETE SET NULL,
  created_at    INTEGER NOT NULL
);

CREATE TABLE trash (
  change_id   TEXT PRIMARY KEY REFERENCES changes(id) ON DELETE CASCADE,
  entity      TEXT NOT NULL,
  entity_id   TEXT NOT NULL,
  data_json   TEXT NOT NULL CHECK (json_valid(data_json)),
  deleted_at  INTEGER NOT NULL,
  purge_after INTEGER NOT NULL
);

-- Knowledge base (document RAG).
CREATE TABLE kb_collections (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL UNIQUE,
  description TEXT NOT NULL DEFAULT '',
  embed_model TEXT NOT NULL,
  created_at  INTEGER NOT NULL
);

-- No row means no access.
CREATE TABLE kb_acl (
  collection_id TEXT NOT NULL REFERENCES kb_collections(id) ON DELETE CASCADE,
  profile_id    TEXT NOT NULL,
  PRIMARY KEY (collection_id, profile_id)
);

CREATE TABLE kb_documents (
  id            TEXT PRIMARY KEY,
  collection_id TEXT NOT NULL REFERENCES kb_collections(id) ON DELETE CASCADE,
  title         TEXT NOT NULL,
  path          TEXT NOT NULL,
  mime          TEXT NOT NULL,
  sha256        TEXT NOT NULL,
  status        TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'ready', 'failed', 'disabled')),
  provenance    TEXT NOT NULL DEFAULT 'untrusted' CHECK (provenance IN ('untrusted', 'customer', 'staff', 'owner', 'system')),
  meta_json     TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(meta_json)),
  report_json   TEXT CHECK (report_json IS NULL OR json_valid(report_json)),
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL,
  UNIQUE (collection_id, sha256)
);

CREATE TABLE kb_chunks (
  seq         INTEGER PRIMARY KEY,
  id          TEXT NOT NULL UNIQUE,
  document_id TEXT NOT NULL REFERENCES kb_documents(id) ON DELETE CASCADE,
  ordinal     INTEGER NOT NULL,
  text        TEXT NOT NULL,
  meta_json   TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(meta_json)),
  tokens      INTEGER NOT NULL DEFAULT 0,
  UNIQUE (document_id, ordinal)
);

CREATE VIRTUAL TABLE kb_chunks_fts USING fts5(
  text,
  content='kb_chunks', content_rowid='seq',
  tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER kb_chunks_ai AFTER INSERT ON kb_chunks BEGIN
  INSERT INTO kb_chunks_fts(rowid, text) VALUES (new.seq, new.text);
END;
CREATE TRIGGER kb_chunks_au AFTER UPDATE OF text ON kb_chunks BEGIN
  INSERT INTO kb_chunks_fts(kb_chunks_fts, rowid, text) VALUES ('delete', old.seq, old.text);
  INSERT INTO kb_chunks_fts(rowid, text) VALUES (new.seq, new.text);
  DELETE FROM vectors WHERE kind = 'chunk' AND ref_id = old.id;
END;
CREATE TRIGGER kb_chunks_ad AFTER DELETE ON kb_chunks BEGIN
  INSERT INTO kb_chunks_fts(kb_chunks_fts, rowid, text) VALUES ('delete', old.seq, old.text);
  DELETE FROM vectors WHERE kind = 'chunk' AND ref_id = old.id;
END;

-- Chat import progress per source file.
CREATE TABLE import_cursors (
  source     TEXT PRIMARY KEY,
  sha256     TEXT NOT NULL,
  next_line  INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL
);

-- Scheduler.
CREATE TABLE jobs (
  id           TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  profile_id   TEXT NOT NULL,
  contact_id   TEXT REFERENCES contacts(id) ON DELETE CASCADE,
  payload_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
  cron         TEXT NOT NULL DEFAULT '', -- empty: one-shot
  timezone     TEXT NOT NULL,
  next_run_at  INTEGER NOT NULL,
  state        TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'paused', 'done', 'dead')),
  attempts     INTEGER NOT NULL DEFAULT 0,
  lease_until  INTEGER,
  last_run_at  INTEGER,
  error        TEXT,
  created_at   INTEGER NOT NULL
);
CREATE INDEX jobs_due ON jobs(state, next_run_at);

-- Conversations taken over by a human operator.
CREATE TABLE handoffs (
  conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
  cause           TEXT NOT NULL CHECK (cause IN ('escalation', 'request', 'operator')),
  started_at      INTEGER NOT NULL
);

-- Proactive sends initiated to recipients who never wrote first (hashed text only).
CREATE TABLE proactive_sends (
  id           TEXT PRIMARY KEY,
  created_at   INTEGER NOT NULL,
  profile_id   TEXT NOT NULL,
  principal_id TEXT NOT NULL,
  channel      TEXT NOT NULL,
  account      TEXT NOT NULL,
  chat_id      TEXT NOT NULL,
  text_sha     TEXT NOT NULL,
  state        TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'refused'))
);
CREATE INDEX proactive_sends_created ON proactive_sends(created_at);

-- Cloud API messaging window and delivery tracking.
CREATE TABLE cloudapi_windows (
  account         TEXT NOT NULL,
  phone_number_id TEXT NOT NULL,
  chat_id         TEXT NOT NULL,
  last_inbound_at INTEGER NOT NULL,
  PRIMARY KEY (account, phone_number_id, chat_id)
);

CREATE TABLE cloudapi_delivery (
  id               INTEGER PRIMARY KEY,
  account          TEXT NOT NULL,
  phone_number_id  TEXT NOT NULL DEFAULT '',
  platform_id      TEXT NOT NULL,
  kind             TEXT NOT NULL DEFAULT 'service' CHECK (kind IN ('service', 'template')),
  market           TEXT NOT NULL DEFAULT '',
  status           INTEGER NOT NULL DEFAULT 0 CHECK (status BETWEEN 0 AND 4),
  failure_code     INTEGER,
  delivered_at     INTEGER,
  pricing_billable INTEGER,
  pricing_category TEXT,
  pricing_type     TEXT,
  UNIQUE (account, platform_id)
);
CREATE INDEX cloudapi_delivery_month ON cloudapi_delivery(account, phone_number_id, delivered_at);

-- Plan enforcement counters and once-per-day owner notices.
CREATE TABLE plan_counters (
  day   TEXT NOT NULL,
  kind  TEXT NOT NULL CHECK (kind IN ('ai_requests', 'tool_calls')),
  count INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, kind)
);

CREATE TABLE plan_notices (
  day        TEXT NOT NULL,
  limit_name TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (day, limit_name)
);

CREATE TABLE plan_sender_counters (
  day       TEXT NOT NULL,
  principal TEXT NOT NULL,
  kind      TEXT NOT NULL CHECK (kind IN ('ai_requests', 'tool_calls')),
  count     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, principal, kind)
);

-- Origin-bound human approval records.
CREATE TABLE approvals (
  id                    TEXT PRIMARY KEY,
  turn_id               TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
  call_id               TEXT NOT NULL,
  profile_id            TEXT NOT NULL,
  principal_id          TEXT NOT NULL,
  tool                  TEXT NOT NULL,
  args_json             TEXT NOT NULL CHECK (json_valid(args_json)),
  args_hash             TEXT NOT NULL,
  args_summary_redacted TEXT NOT NULL DEFAULT '',
  requested_by          TEXT NOT NULL,
  state                 TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'approved', 'denied', 'expired', 'consumed')),
  decided_by            TEXT,
  expires_at            INTEGER NOT NULL,
  decided_at            INTEGER,
  consumed_at           INTEGER,
  created_at            INTEGER NOT NULL,
  UNIQUE (turn_id, call_id)
);

-- Budget reservations and usage with profile_kind for owner_reserve_percent.
CREATE TABLE budget_reservations (
  id             TEXT PRIMARY KEY,
  profile_id     TEXT NOT NULL,
  profile_kind   TEXT NOT NULL DEFAULT '' CHECK (profile_kind IN ('', 'public', 'customer', 'staff', 'owner')),
  model          TEXT NOT NULL,
  purpose        TEXT NOT NULL,
  day            TEXT NOT NULL, -- YYYY-MM-DD in the tenant time zone
  tokens         INTEGER NOT NULL CHECK (tokens >= 0),
  cost_micro_usd INTEGER NOT NULL CHECK (cost_micro_usd >= 0),
  price_date     TEXT NOT NULL DEFAULT '2026-11-27',
  state          TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'settled', 'released')),
  expires_at     INTEGER NOT NULL,
  created_at     INTEGER NOT NULL,
  settled_at     INTEGER
);
CREATE INDEX budget_reservations_open ON budget_reservations(state, day);

CREATE TABLE usage (
  id              INTEGER PRIMARY KEY,
  reservation_id  TEXT UNIQUE REFERENCES budget_reservations(id) ON DELETE SET NULL,
  day             TEXT NOT NULL,
  profile_id      TEXT NOT NULL,
  profile_kind    TEXT NOT NULL DEFAULT '' CHECK (profile_kind IN ('', 'public', 'customer', 'staff', 'owner')),
  principal_id    TEXT NOT NULL DEFAULT '',
  conversation_id TEXT NOT NULL DEFAULT '',
  model           TEXT NOT NULL,
  purpose         TEXT NOT NULL,
  input_tokens    INTEGER NOT NULL DEFAULT 0,
  cached_tokens   INTEGER NOT NULL DEFAULT 0,
  output_tokens   INTEGER NOT NULL DEFAULT 0,
  thinking_tokens INTEGER NOT NULL DEFAULT 0,
  cost_micro_usd  INTEGER NOT NULL DEFAULT 0,
  price_date      TEXT NOT NULL, -- date of the price table used
  created_at      INTEGER NOT NULL
);
CREATE INDEX usage_day ON usage(day);

-- Tamper-evident hash-chained decision log: no raw prompts or payloads.
CREATE TABLE audit_log (
  id             INTEGER PRIMARY KEY,
  at             INTEGER NOT NULL,
  profile_id     TEXT NOT NULL DEFAULT '',
  principal_id   TEXT NOT NULL DEFAULT '',
  principal_hmac TEXT NOT NULL DEFAULT '',
  turn_id        TEXT NOT NULL DEFAULT '',
  stage          TEXT NOT NULL,
  model          TEXT NOT NULL DEFAULT '',
  tool           TEXT NOT NULL DEFAULT '',
  decision       TEXT NOT NULL CHECK (decision IN ('allow', 'deny', 'hitl')),
  reason         TEXT NOT NULL DEFAULT '',
  input_tokens   INTEGER NOT NULL DEFAULT 0,
  output_tokens  INTEGER NOT NULL DEFAULT 0,
  error          TEXT NOT NULL DEFAULT '',
  prev_hash      TEXT NOT NULL DEFAULT '',
  row_hash       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_at ON audit_log(at);

-- Per-tenant switches.
CREATE TABLE agent_state (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
