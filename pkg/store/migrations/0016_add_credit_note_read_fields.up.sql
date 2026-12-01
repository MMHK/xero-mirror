ALTER TABLE xero_credit_notes
  ADD COLUMN reference varchar(255) NULL,
  ADD COLUMN line_items JSON NULL;
