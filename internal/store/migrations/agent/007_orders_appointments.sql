-- Structured orders and appointments (docs/features.md, business agent).
-- An order starts as a draft the customer builds in chat; prices are copied from
-- the catalog by the engine, never taken from the model. Amounts are minor
-- units (hundredths). items is a JSON array of {sku, variant, name, qty,
-- unit_price}. contact_id and conversation_id are plain columns (no foreign keys)
-- so that subject erasure deletes these rows explicitly and in one place.
CREATE TABLE orders (
  id              TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL,
  contact_id      TEXT NOT NULL,
  status          TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'confirmed', 'paid', 'shipped', 'delivered', 'cancelled')),
  items           TEXT NOT NULL CHECK (json_valid(items)),
  total_minor     INTEGER NOT NULL DEFAULT 0 CHECK (total_minor >= 0),
  currency        TEXT NOT NULL CHECK (length(currency) = 3),
  notes           TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL
);
CREATE INDEX orders_contact ON orders(contact_id, status, created_at);
CREATE INDEX orders_status ON orders(status, created_at);
CREATE INDEX orders_conversation ON orders(conversation_id, created_at);

-- An appointment is requested by the customer and confirmed by a person. Times
-- are unix milliseconds; the end is always after the start.
CREATE TABLE appointments (
  id              TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL,
  contact_id      TEXT NOT NULL,
  service         TEXT NOT NULL,
  starts_at       INTEGER NOT NULL,
  ends_at         INTEGER NOT NULL,
  status          TEXT NOT NULL DEFAULT 'requested' CHECK (status IN ('requested', 'confirmed', 'cancelled', 'done')),
  notes           TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  CHECK (ends_at > starts_at)
);
CREATE INDEX appointments_contact ON appointments(contact_id, status, starts_at);
CREATE INDEX appointments_slot ON appointments(starts_at, ends_at) WHERE status IN ('requested', 'confirmed');
CREATE INDEX appointments_status ON appointments(status, starts_at);
