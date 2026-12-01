ALTER TABLE xero_invoices
  DROP INDEX idx_invoices_type_number,
  DROP INDEX idx_invoices_contact_status,
  DROP INDEX idx_invoices_date;

ALTER TABLE xero_credit_notes
  DROP INDEX idx_credit_notes_type_number,
  DROP INDEX idx_credit_notes_contact_status,
  DROP INDEX idx_credit_notes_date;

ALTER TABLE xero_contacts
  DROP INDEX idx_contacts_name;

ALTER TABLE xero_accounts
  DROP INDEX idx_accounts_code;

ALTER TABLE xero_payments
  DROP INDEX idx_payments_invoice_number;
