-- Payment reconciliation (docs/payments.md). The engine never approves a payment:
-- a review is created by the payment_proof_submit tool as 'pending' and only a
-- person moves it to 'confirmed' or 'rejected' through the admin API. A bank
-- confirmation from a configured trusted sender can raise a pending review to
-- priority 'high'; it never changes its status.
-- No raw email bodies are stored: only parsed fields and a hash of the subject.
-- conversation_id and principal_id are plain columns (no foreign keys) so that
-- subject erasure deletes reviews explicitly and in one place.
CREATE TABLE payment_reviews (
  id                       TEXT PRIMARY KEY,
  conversation_id          TEXT NOT NULL,
  profile_id               TEXT NOT NULL,
  principal_id             TEXT NOT NULL,
  method                   TEXT NOT NULL,
  amount_minor             INTEGER NOT NULL CHECK (amount_minor > 0),
  currency                 TEXT NOT NULL,
  reference                TEXT NOT NULL DEFAULT '',
  paid_at                  INTEGER NOT NULL,
  proof_ref                TEXT NOT NULL,
  proof_name               TEXT NOT NULL DEFAULT '',
  proof_mime               TEXT NOT NULL DEFAULT '',
  status                   TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'confirmed', 'rejected')),
  priority                 TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'high')),
  matched_confirmation_id  TEXT,
  created_at               INTEGER NOT NULL,
  decided_at               INTEGER,
  decided_by               TEXT NOT NULL DEFAULT '',
  note                     TEXT NOT NULL DEFAULT '',
  -- A review is decided exactly when it has left 'pending'.
  CHECK ((status = 'pending') = (decided_at IS NULL))
);
CREATE INDEX payment_reviews_queue ON payment_reviews(status, priority, created_at);
-- One pending review per proof: a concurrent duplicate submission is refused here.
CREATE UNIQUE INDEX payment_reviews_pending_proof ON payment_reviews(conversation_id, proof_ref)
  WHERE status = 'pending' AND proof_ref <> '';
CREATE INDEX payment_reviews_principal ON payment_reviews(principal_id);
CREATE INDEX payment_reviews_conversation ON payment_reviews(conversation_id, created_at);

CREATE TABLE payment_confirmations (
  id                TEXT PRIMARY KEY,
  sender            TEXT NOT NULL,
  trusted           INTEGER NOT NULL CHECK (trusted IN (0, 1)),
  received_at       INTEGER NOT NULL,
  amount_minor      INTEGER NOT NULL CHECK (amount_minor > 0),
  currency          TEXT NOT NULL,
  reference         TEXT NOT NULL DEFAULT '',
  raw_subject_hash  TEXT NOT NULL,
  matched_review_id TEXT,
  created_at        INTEGER NOT NULL,
  -- Re-delivering the same email is a no-op.
  UNIQUE (sender, received_at, raw_subject_hash, amount_minor, reference)
);
CREATE INDEX payment_confirmations_open ON payment_confirmations(trusted, matched_review_id, received_at);
