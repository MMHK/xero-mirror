ALTER TABLE xero_payments
  ADD COLUMN invoice_id varchar(64) NULL,
  ADD INDEX idx_payments_invoice (tenant_id, invoice_id);
