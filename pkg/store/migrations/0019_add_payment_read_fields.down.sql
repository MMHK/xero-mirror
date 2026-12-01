ALTER TABLE xero_payments
  DROP INDEX idx_payments_invoice,
  DROP COLUMN invoice_id;
