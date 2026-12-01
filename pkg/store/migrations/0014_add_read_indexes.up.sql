ALTER TABLE xero_invoices
  ADD INDEX idx_invoices_type_number (tenant_id, type, number),
  ADD INDEX idx_invoices_contact_status (tenant_id, contact_id, type, status),
  ADD INDEX idx_invoices_date (tenant_id, date);

ALTER TABLE xero_credit_notes
  ADD INDEX idx_credit_notes_type_number (tenant_id, type, number),
  ADD INDEX idx_credit_notes_contact_status (tenant_id, contact_id, type, status),
  ADD INDEX idx_credit_notes_date (tenant_id, date);

ALTER TABLE xero_contacts
  ADD INDEX idx_contacts_name (tenant_id, name);

ALTER TABLE xero_accounts
  ADD INDEX idx_accounts_code (tenant_id, code);

ALTER TABLE xero_payments
  ADD INDEX idx_payments_invoice_number (tenant_id, invoice_number);
