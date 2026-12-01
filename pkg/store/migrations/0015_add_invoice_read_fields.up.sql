ALTER TABLE xero_invoices
  ADD COLUMN reference varchar(255) NULL,
  ADD COLUMN amount_paid decimal(18,4) NOT NULL DEFAULT 0,
  ADD COLUMN amount_credited decimal(18,4) NOT NULL DEFAULT 0,
  ADD COLUMN line_items JSON NULL;
