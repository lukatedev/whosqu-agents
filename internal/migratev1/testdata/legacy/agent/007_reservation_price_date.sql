-- Preserve the selected price date if a reservation expires or is settled later.
ALTER TABLE budget_reservations ADD COLUMN price_date TEXT NOT NULL DEFAULT '2026-11-27';
