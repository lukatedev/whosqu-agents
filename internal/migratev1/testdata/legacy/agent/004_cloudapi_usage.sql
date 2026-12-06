-- Rows written before this migration are service messages without a recorded number.
ALTER TABLE cloudapi_delivery ADD COLUMN phone_number_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cloudapi_delivery ADD COLUMN kind TEXT NOT NULL DEFAULT 'service' CHECK (kind IN ('service', 'template'));
-- The calling code of the configured price when the recipient is in that market.
ALTER TABLE cloudapi_delivery ADD COLUMN market TEXT NOT NULL DEFAULT '';
ALTER TABLE cloudapi_delivery ADD COLUMN delivered_at INTEGER;
-- The pricing object of status webhooks, when Meta sent one.
ALTER TABLE cloudapi_delivery ADD COLUMN pricing_billable INTEGER;
ALTER TABLE cloudapi_delivery ADD COLUMN pricing_category TEXT;
ALTER TABLE cloudapi_delivery ADD COLUMN pricing_type TEXT;

CREATE INDEX cloudapi_delivery_month ON cloudapi_delivery(account, phone_number_id, delivered_at);
