ALTER TABLE xero_invoices
  DROP COLUMN line_items,
  DROP COLUMN amount_credited,
  DROP COLUMN amount_paid,
  DROP COLUMN reference;
