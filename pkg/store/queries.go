package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const upsertTenantSQL = `
INSERT INTO xero_tenants (
	tenant_id, tenant_name, access_token_enc, refresh_token_enc, token_expiry,
	scopes, auth_status, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	tenant_name = VALUES(tenant_name),
	access_token_enc = VALUES(access_token_enc),
	refresh_token_enc = VALUES(refresh_token_enc),
	token_expiry = VALUES(token_expiry),
	scopes = VALUES(scopes),
	auth_status = VALUES(auth_status),
	updated_at = VALUES(updated_at)`

const updateTenantTokensSQL = `
UPDATE xero_tenants
SET access_token_enc = ?, refresh_token_enc = ?, token_expiry = ?, updated_at = ?
WHERE tenant_id = ?`

const updateTenantAuthStatusSQL = `
UPDATE xero_tenants SET auth_status = ?, updated_at = ? WHERE tenant_id = ?`

const updateTenantRateLimitSQL = `
UPDATE xero_tenants
SET day_limit_remaining = ?, minute_limit_remaining = ?, app_minute_limit_remaining = ?,
    rate_limit_snapshot_at = ?, updated_at = ?
WHERE tenant_id = ?`

const selectTenantSQL = `
SELECT tenant_id, tenant_name, access_token_enc, refresh_token_enc, token_expiry,
	scopes, auth_status, created_at, updated_at,
	day_limit_remaining, minute_limit_remaining, app_minute_limit_remaining, rate_limit_snapshot_at
FROM xero_tenants WHERE tenant_id = ?`

const listTenantsSQL = `
SELECT tenant_id, tenant_name, access_token_enc, refresh_token_enc, token_expiry,
	scopes, auth_status, created_at, updated_at,
	day_limit_remaining, minute_limit_remaining, app_minute_limit_remaining, rate_limit_snapshot_at
FROM xero_tenants WHERE auth_status = 'active' ORDER BY tenant_id`

const deleteTenantSQL = `DELETE FROM xero_tenants WHERE tenant_id = ?`

// upsertSyncStateSQL 保護既有水位：cursor 不得被 NULL 清空，也不得被較舊的值覆蓋。
// GREATEST 遇 NULL 會回 NULL，因此先以 IF 判 NULL 再取較大值；
// 既有為 NULL（如先跑月度回補）時直接採用新值，否則 GREATEST 仍會回 NULL 而永遠寫不進水位。
const upsertSyncStateSQL = `
INSERT INTO sync_state (
	tenant_id, entity, cursor_time, last_run_at, status, last_error
) VALUES (?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	cursor_time = IF(
		VALUES(cursor_time) IS NULL,
		cursor_time,
		GREATEST(VALUES(cursor_time), IFNULL(cursor_time, VALUES(cursor_time)))
	),
	last_run_at = VALUES(last_run_at),
	status = VALUES(status),
	last_error = VALUES(last_error)`

const selectSyncStateSQL = `
SELECT tenant_id, entity, cursor_time, last_run_at, status, last_error
FROM sync_state WHERE tenant_id = ? AND entity = ?`

// markSyncRunningSQL 標記同步開始：列不存在時 INSERT（首次同步），列存在時只更新 status 與清除 last_error，
// 保留 cursor_time 與 last_run_at。
const markSyncRunningSQL = `
INSERT INTO sync_state (tenant_id, entity, status, last_error)
VALUES (?, ?, 'running', NULL)
ON DUPLICATE KEY UPDATE
    status = 'running',
    last_error = NULL`

// markSyncFailedSQL 標記同步失敗：列不存在時 INSERT（首次同步就失敗），列存在時更新 status、last_error 與 last_run_at。
// last_run_at 以 UTC_TIMESTAMP(6) 產生，與應用端寫入的 UTC 時間同一時鐘域。
const markSyncFailedSQL = `
INSERT INTO sync_state (tenant_id, entity, status, last_error, last_run_at)
VALUES (?, ?, 'failed', ?, UTC_TIMESTAMP(6))
ON DUPLICATE KEY UPDATE
    status = 'failed',
    last_error = VALUES(last_error),
    last_run_at = VALUES(last_run_at)`

const insertWebhookEventSQL = `
INSERT INTO webhook_events (
	event_id, tenant_id, entity, xero_id, event_date, received_at, processed_at
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE event_id = event_id`

// markWebhookEventsProcessedSQL 只標記 received_at <= upTo 且尚未處理的事件，
// 避免把 job 處理期間新到的事件一起標記。
const markWebhookEventsProcessedSQL = `
UPDATE webhook_events
SET processed_at = ?
WHERE tenant_id = ? AND entity = ? AND xero_id = ?
  AND processed_at IS NULL AND received_at <= ?`

// enqueueSyncJobSQL 以 DB 的 UTC_TIMESTAMP(6) 產生 enqueued_at，避免應用端時鐘與 DB 不一致，
// 且不受 session time_zone 影響（呼叫端以 UTC 寫入 received_at，兩者必須同一時鐘域）；
// 重複鍵復活時一併刷新 enqueued_at，作為「處理期間是否有新事件」的比對依據。
const enqueueSyncJobSQL = `
INSERT INTO sync_jobs (
	tenant_id, entity, xero_id, reason, status, created_at, enqueued_at, finished_at
) VALUES (?, ?, ?, ?, 'pending', ?, UTC_TIMESTAMP(6), NULL)
ON DUPLICATE KEY UPDATE
	reason = VALUES(reason),
	status = 'pending',
	enqueued_at = UTC_TIMESTAMP(6),
	finished_at = NULL`

const selectPendingSyncJobsSQL = `
SELECT id, tenant_id, entity, xero_id, reason, status, last_error, created_at, enqueued_at, finished_at
FROM sync_jobs WHERE status = 'pending'
ORDER BY created_at, id LIMIT ?`

const selectPendingSyncJobsByTenantSQL = `
SELECT id, tenant_id, entity, xero_id, reason, status, last_error, created_at, enqueued_at, finished_at
FROM sync_jobs WHERE status = 'pending' AND tenant_id = ?
ORDER BY created_at, id LIMIT ?`

const countWebhookEventsByTenantSQL = `
SELECT COUNT(*) FROM webhook_events WHERE tenant_id = ?`

const countInvoicesByTenantSQL = `
SELECT COUNT(*) FROM xero_invoices WHERE tenant_id = ?`

const deleteSyncJobSQL = `DELETE FROM sync_jobs WHERE id = ? AND enqueued_at = ?`

const insertFailedSyncJobSQL = `
INSERT INTO failed_sync_jobs (
    tenant_id, entity, xero_id, reason, last_error, failed_at
) VALUES (?, ?, ?, ?, ?, ?)`

const upsertContactSQL = `
INSERT INTO xero_contacts (
	tenant_id, contact_id, name, status, account_number, xero_updated_at, synced_at
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	name = VALUES(name),
	status = VALUES(status),
	account_number = VALUES(account_number),
	xero_updated_at = VALUES(xero_updated_at),
	synced_at = VALUES(synced_at)`

const upsertAccountSQL = `
INSERT INTO xero_accounts (
	tenant_id, account_id, code, name, type, status, description, xero_updated_at, synced_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	code = VALUES(code),
	name = VALUES(name),
	type = VALUES(type),
	status = VALUES(status),
	description = VALUES(description),
	xero_updated_at = VALUES(xero_updated_at),
	synced_at = VALUES(synced_at)`

const upsertInvoiceSQL = `
INSERT INTO xero_invoices (
	tenant_id, invoice_id, type, number, reference, contact_id, status, date, due_date,
	total, amount_paid, amount_credited, amount_due, currency, line_items, xero_updated_at, synced_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	type = VALUES(type),
	number = VALUES(number),
	reference = VALUES(reference),
	contact_id = VALUES(contact_id),
	status = VALUES(status),
	date = VALUES(date),
	due_date = VALUES(due_date),
	total = VALUES(total),
	amount_paid = VALUES(amount_paid),
	amount_credited = VALUES(amount_credited),
	amount_due = VALUES(amount_due),
	currency = VALUES(currency),
	line_items = IF(VALUES(line_items) IS NULL, line_items, VALUES(line_items)),
	xero_updated_at = VALUES(xero_updated_at),
	synced_at = VALUES(synced_at)`

const upsertCreditNoteSQL = `
INSERT INTO xero_credit_notes (
	tenant_id, credit_note_id, type, number, reference, contact_id, status, date, due_date,
	total, amount_due, remaining_credit, currency, line_items, xero_updated_at, synced_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	type = VALUES(type),
	number = VALUES(number),
	reference = VALUES(reference),
	contact_id = VALUES(contact_id),
	status = VALUES(status),
	date = VALUES(date),
	due_date = VALUES(due_date),
	total = VALUES(total),
	amount_due = VALUES(amount_due),
	remaining_credit = VALUES(remaining_credit),
	currency = VALUES(currency),
	line_items = IF(VALUES(line_items) IS NULL, line_items, VALUES(line_items)),
	xero_updated_at = VALUES(xero_updated_at),
	synced_at = VALUES(synced_at)`

const upsertPaymentSQL = `
INSERT INTO xero_payments (
	tenant_id, payment_id, invoice_id, invoice_number, contact_id, amount, date, status,
	xero_updated_at, synced_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	invoice_id = VALUES(invoice_id),
	invoice_number = VALUES(invoice_number),
	contact_id = VALUES(contact_id),
	amount = VALUES(amount),
	date = VALUES(date),
	status = VALUES(status),
	xero_updated_at = VALUES(xero_updated_at),
	synced_at = VALUES(synced_at)`

const markInvoiceStatusSQL = `
UPDATE xero_invoices SET status = ?, synced_at = ? WHERE tenant_id = ? AND invoice_id = ?`

const markCreditNoteStatusSQL = `
UPDATE xero_credit_notes SET status = ?, synced_at = ? WHERE tenant_id = ? AND credit_note_id = ?`

const markPaymentStatusSQL = `
UPDATE xero_payments SET status = ?, synced_at = ? WHERE tenant_id = ? AND payment_id = ?`

// UpsertTenant 全欄 upsert；token 輪換請用 UpdateTenantTokens，或先 GetTenant 再整筆寫回，
// 避免零值覆寫 tenant_name／scopes／auth_status／created_at。
func (s *Store) UpsertTenant(ctx context.Context, tx *sql.Tx, t Tenant) error {
	_, err := tx.ExecContext(ctx, upsertTenantSQL,
		t.TenantID, t.TenantName, t.AccessTokenEnc, t.RefreshTokenEnc, t.TokenExpiry,
		t.Scopes, t.AuthStatus, t.CreatedAt, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert tenant %s: %w", t.TenantID, err)
	}
	return nil
}

// UpdateTenantTokens 只更新 token 四欄，避免零值覆寫 tenant_name／scopes／auth_status／created_at。
// 找不到 tenant 時回 sql.ErrNoRows，呼叫端可用 errors.Is 判定。
func (s *Store) UpdateTenantTokens(ctx context.Context, tx *sql.Tx, tenantID string,
	accessEnc, refreshEnc *string, expiry, updatedAt time.Time) error {
	res, err := tx.ExecContext(ctx, updateTenantTokensSQL,
		accessEnc, refreshEnc, expiry, updatedAt, tenantID)
	if err != nil {
		return fmt.Errorf("更新 tenant %s 的 token: %w", tenantID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("讀取 tenant %s 的影響列數: %w", tenantID, err)
	}
	if n == 0 {
		return fmt.Errorf("更新 tenant %s 的 token: %w", tenantID, sql.ErrNoRows)
	}
	return nil
}

// UpdateTenantAuthStatus 只更新 auth_status 與 updated_at；refresh 失效時標記 auth_required。
// 找不到 tenant 時回 sql.ErrNoRows，呼叫端可用 errors.Is 判定。
func (s *Store) UpdateTenantAuthStatus(ctx context.Context, tx *sql.Tx, tenantID, status string) error {
	res, err := tx.ExecContext(ctx, updateTenantAuthStatusSQL, status, time.Now().UTC(), tenantID)
	if err != nil {
		return fmt.Errorf("更新 tenant %s 的授權狀態: %w", tenantID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("讀取 tenant %s 的影響列數: %w", tenantID, err)
	}
	if n == 0 {
		return fmt.Errorf("更新 tenant %s 的授權狀態: %w", tenantID, sql.ErrNoRows)
	}
	return nil
}

// UpdateTenantRateLimit 更新 tenant 的 rate limit 快照；不更新 token 或其他欄位。
func (s *Store) UpdateTenantRateLimit(ctx context.Context, tenantID string, info RateLimitInfo) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, updateTenantRateLimitSQL,
		info.DayLimitRemaining, info.MinuteLimitRemaining, info.AppMinuteLimitRemaining,
		now, now, tenantID)
	if err != nil {
		return fmt.Errorf("更新 tenant %s rate limit: %w", tenantID, err)
	}
	return nil
}

// GetTenant 讀取單一 tenant；找不到回 sql.ErrNoRows。
func (s *Store) GetTenant(ctx context.Context, tenantID string) (Tenant, error) {
	var t Tenant
	err := s.db.QueryRowContext(ctx, selectTenantSQL, tenantID).Scan(
		&t.TenantID, &t.TenantName, &t.AccessTokenEnc, &t.RefreshTokenEnc, &t.TokenExpiry,
		&t.Scopes, &t.AuthStatus, &t.CreatedAt, &t.UpdatedAt,
		&t.DayLimitRemaining, &t.MinuteLimitRemaining, &t.AppMinuteLimitRemaining, &t.RateLimitSnapshotAt)
	if err != nil {
		return Tenant{}, fmt.Errorf("查詢 tenant %s: %w", tenantID, err)
	}
	return t, nil
}

// ListTenants 列出 auth_status = 'active' 的 tenant（依 tenant_id 排序）；auth_required 需重新
// 授權才會再入列。無資料回空 slice，供 cron 與整 tenant 同步使用。
func (s *Store) ListTenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.db.QueryContext(ctx, listTenantsSQL)
	if err != nil {
		return nil, fmt.Errorf("查詢 tenant 清單: %w", err)
	}
	defer rows.Close()

	tenants := make([]Tenant, 0)
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(
			&t.TenantID, &t.TenantName, &t.AccessTokenEnc, &t.RefreshTokenEnc, &t.TokenExpiry,
			&t.Scopes, &t.AuthStatus, &t.CreatedAt, &t.UpdatedAt,
			&t.DayLimitRemaining, &t.MinuteLimitRemaining, &t.AppMinuteLimitRemaining, &t.RateLimitSnapshotAt); err != nil {
			return nil, fmt.Errorf("讀取 tenant: %w", err)
		}
		tenants = append(tenants, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("讀取 tenant 清單: %w", err)
	}
	return tenants, nil
}

// DeleteTenant 刪除指定 tenant；供測試清理使用，tenant 不存在不算錯誤。
func (s *Store) DeleteTenant(ctx context.Context, tenantID string) error {
	if _, err := s.db.ExecContext(ctx, deleteTenantSQL, tenantID); err != nil {
		return fmt.Errorf("刪除 tenant %s: %w", tenantID, err)
	}
	return nil
}

// UpsertSyncState 寫入同步水位；呼叫端負責與資料 upsert 放同一交易。
func (s *Store) UpsertSyncState(ctx context.Context, tx *sql.Tx, st SyncState) error {
	_, err := tx.ExecContext(ctx, upsertSyncStateSQL,
		st.TenantID, st.Entity, st.CursorTime, st.LastRunAt, st.Status, st.LastError)
	if err != nil {
		return fmt.Errorf("upsert sync_state %s/%s: %w", st.TenantID, st.Entity, err)
	}
	return nil
}

// GetSyncState 讀取單一實體的同步狀態；找不到回 sql.ErrNoRows。
func (s *Store) GetSyncState(ctx context.Context, tenantID, entity string) (SyncState, error) {
	var st SyncState
	err := s.db.QueryRowContext(ctx, selectSyncStateSQL, tenantID, entity).Scan(
		&st.TenantID, &st.Entity, &st.CursorTime, &st.LastRunAt, &st.Status, &st.LastError)
	if err != nil {
		return SyncState{}, fmt.Errorf("查詢 sync_state %s/%s: %w", tenantID, entity, err)
	}
	return st, nil
}

// MarkSyncRunning 標記同步開始：列不存在時 INSERT，列存在時只更新 status 與清除 last_error，
// 保留 cursor_time 與 last_run_at。不用交易（status 轉換獨立於資料交易）。
func (s *Store) MarkSyncRunning(ctx context.Context, tenantID, entity string) error {
	_, err := s.db.ExecContext(ctx, markSyncRunningSQL, tenantID, entity)
	if err != nil {
		return fmt.Errorf("標記同步開始 %s/%s: %w", tenantID, entity, err)
	}
	return nil
}

// MarkSyncFailed 標記同步失敗：列不存在時 INSERT，列存在時只更新 status 與 last_error。
// 不用交易（失敗時資料交易已回滾，無法使用交易）。
func (s *Store) MarkSyncFailed(ctx context.Context, tenantID, entity, errMsg string) error {
	_, err := s.db.ExecContext(ctx, markSyncFailedSQL, tenantID, entity, errMsg)
	if err != nil {
		return fmt.Errorf("標記同步失敗 %s/%s: %w", tenantID, entity, err)
	}
	return nil
}

// InsertWebhookEvent 以 event_id 去重寫入；duplicate 表示該事件已存在。
func (s *Store) InsertWebhookEvent(ctx context.Context, tx *sql.Tx, e WebhookEvent) (bool, error) {
	res, err := tx.ExecContext(ctx, insertWebhookEventSQL,
		e.EventID, e.TenantID, e.Entity, e.XeroID, e.EventDate, e.ReceivedAt, e.ProcessedAt)
	if err != nil {
		return false, fmt.Errorf("insert webhook_event %s: %w", e.EventID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("讀取 webhook_event 影響列數: %w", err)
	}
	return n == 0, nil
}

// MarkWebhookEventsProcessed 標記「已處理」的事件；只標 received_at <= upTo 的列。
// at 為寫入的處理時間（由呼叫端提供，便於測試）；沒有對應列時 UPDATE 0 列，屬正常 no-op。
func (s *Store) MarkWebhookEventsProcessed(ctx context.Context, tx *sql.Tx,
	tenantID, entity, xeroID string, at, upTo time.Time) error {
	_, err := tx.ExecContext(ctx, markWebhookEventsProcessedSQL,
		at, tenantID, entity, xeroID, upTo)
	if err != nil {
		return fmt.Errorf("標記 webhook_events 已處理 %s/%s/%s: %w", tenantID, entity, xeroID, err)
	}
	return nil
}

// EnqueueSyncJob 依 (tenant_id, entity, xero_id) 去重入列，重送時刷新為 pending。
// done/failed 後再收到同資源新事件屬正常重排，故刻意復活為 pending；重複執行由冪等 upsert 吸收。
func (s *Store) EnqueueSyncJob(ctx context.Context, tx *sql.Tx, j SyncJob) error {
	_, err := tx.ExecContext(ctx, enqueueSyncJobSQL,
		j.TenantID, j.Entity, j.XeroID, j.Reason, j.CreatedAt)
	if err != nil {
		return fmt.Errorf("enqueue sync_job %s/%s/%s: %w", j.TenantID, j.Entity, j.XeroID, err)
	}
	return nil
}

// UpsertContact 冪等寫入 contact，重複時更新全部非鍵欄位；
// production 由 bulk 版本使用，單列版本保留給單筆補寫／測試。
func (s *Store) UpsertContact(ctx context.Context, tx *sql.Tx, c Contact) error {
	_, err := tx.ExecContext(ctx, upsertContactSQL,
		c.TenantID, c.ContactID, c.Name, c.Status, c.AccountNumber, c.XeroUpdatedAt, c.SyncedAt)
	if err != nil {
		return fmt.Errorf("upsert contact %s: %w", c.ContactID, err)
	}
	return nil
}

// UpsertAccount 冪等寫入 account，重複時更新全部非鍵欄位；
// production 由 bulk 版本使用，單列版本保留給單筆補寫／測試。
func (s *Store) UpsertAccount(ctx context.Context, tx *sql.Tx, a Account) error {
	_, err := tx.ExecContext(ctx, upsertAccountSQL,
		a.TenantID, a.AccountID, a.Code, a.Name, a.Type, a.Status, a.Description,
		a.XeroUpdatedAt, a.SyncedAt)
	if err != nil {
		return fmt.Errorf("upsert account %s: %w", a.AccountID, err)
	}
	return nil
}

// UpsertInvoice 冪等寫入 invoice；金額字串直接綁 DECIMAL。
// production 由 bulk 版本使用，單列版本保留給單筆補寫／測試。
func (s *Store) UpsertInvoice(ctx context.Context, tx *sql.Tx, inv Invoice) error {
	_, err := tx.ExecContext(ctx, upsertInvoiceSQL,
		inv.TenantID, inv.InvoiceID, inv.Type, inv.Number, inv.Reference, inv.ContactID, inv.Status,
		inv.Date, inv.DueDate, amountOrZero(inv.Total), amountOrZero(inv.AmountPaid),
		amountOrZero(inv.AmountCredited), amountOrZero(inv.AmountDue), inv.Currency, inv.LineItems,
		inv.XeroUpdatedAt, inv.SyncedAt)
	if err != nil {
		return fmt.Errorf("upsert invoice %s: %w", inv.InvoiceID, err)
	}
	return nil
}

// UpsertCreditNote 冪等寫入 credit note；金額字串直接綁 DECIMAL。
// production 由 bulk 版本使用，單列版本保留給單筆補寫／測試。
func (s *Store) UpsertCreditNote(ctx context.Context, tx *sql.Tx, cn CreditNote) error {
	_, err := tx.ExecContext(ctx, upsertCreditNoteSQL,
		cn.TenantID, cn.CreditNoteID, cn.Type, cn.Number, cn.Reference, cn.ContactID, cn.Status,
		cn.Date, cn.DueDate, amountOrZero(cn.Total), amountOrZero(cn.AmountDue),
		amountOrZero(cn.RemainingCredit), cn.Currency, cn.LineItems, cn.XeroUpdatedAt, cn.SyncedAt)
	if err != nil {
		return fmt.Errorf("upsert credit_note %s: %w", cn.CreditNoteID, err)
	}
	return nil
}

// UpsertPayment 冪等寫入 payment；金額字串直接綁 DECIMAL。
// production 由 bulk 版本使用，單列版本保留給單筆補寫／測試。
func (s *Store) UpsertPayment(ctx context.Context, tx *sql.Tx, p Payment) error {
	_, err := tx.ExecContext(ctx, upsertPaymentSQL,
		p.TenantID, p.PaymentID, p.InvoiceID, p.InvoiceNumber, p.ContactID, amountOrZero(p.Amount),
		p.Date, p.Status, p.XeroUpdatedAt, p.SyncedAt)
	if err != nil {
		return fmt.Errorf("upsert payment %s: %w", p.PaymentID, err)
	}
	return nil
}

// MarkStatus 只更新指定實體的 status 與 synced_at；列不存在時 no-op。
func (s *Store) MarkStatus(ctx context.Context, tx *sql.Tx, tenantID, entity, xeroID, status string, at time.Time) error {
	switch entity {
	case "INVOICES":
		if _, err := tx.ExecContext(ctx, markInvoiceStatusSQL, status, at, tenantID, xeroID); err != nil {
			return fmt.Errorf("更新狀態 %s/%s: %w", entity, xeroID, err)
		}
	case "CREDIT_NOTES":
		if _, err := tx.ExecContext(ctx, markCreditNoteStatusSQL, status, at, tenantID, xeroID); err != nil {
			return fmt.Errorf("更新狀態 %s/%s: %w", entity, xeroID, err)
		}
	case "PAYMENTS":
		if _, err := tx.ExecContext(ctx, markPaymentStatusSQL, status, at, tenantID, xeroID); err != nil {
			return fmt.Errorf("更新狀態 %s/%s: %w", entity, xeroID, err)
		}
	default:
		return fmt.Errorf("更新狀態 %s/%s: 不支援的實體", entity, xeroID)
	}
	return nil
}

// MarkDeleted 把實體標記為 DELETED（single get 404 的安全網）。
// 只支援 invoices、credit_notes 與 payments；其他 entity 回錯。
func (s *Store) MarkDeleted(ctx context.Context, tenantID, entity, xeroID string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return s.MarkStatus(ctx, tx, tenantID, entity, xeroID, "DELETED", time.Now().UTC())
	})
}

// GetPendingSyncJobs 取出待處理 job（依建立時間排序）；limit <= 0 時採預設上限 100，需要更多請明確指定。
func (s *Store) GetPendingSyncJobs(ctx context.Context, limit int) ([]SyncJob, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, selectPendingSyncJobsSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("查詢待處理 sync_jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]SyncJob, 0, limit)
	for rows.Next() {
		var j SyncJob
		if err := rows.Scan(&j.ID, &j.TenantID, &j.Entity, &j.XeroID,
			&j.Reason, &j.Status, &j.LastError, &j.CreatedAt, &j.EnqueuedAt, &j.FinishedAt); err != nil {
			return nil, fmt.Errorf("讀取 sync_job: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("讀取 sync_job: %w", err)
	}
	return jobs, nil
}

// GetPendingSyncJobsByTenant 取出指定 tenant 的待處理 job（依建立時間排序）；
// limit <= 0 時採預設上限 100。
func (s *Store) GetPendingSyncJobsByTenant(ctx context.Context, tenantID string, limit int) ([]SyncJob, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, selectPendingSyncJobsByTenantSQL, tenantID, limit)
	if err != nil {
		return nil, fmt.Errorf("查詢 tenant %s 的待處理 sync_jobs: %w", tenantID, err)
	}
	defer rows.Close()

	jobs := make([]SyncJob, 0, limit)
	for rows.Next() {
		var j SyncJob
		if err := rows.Scan(&j.ID, &j.TenantID, &j.Entity, &j.XeroID,
			&j.Reason, &j.Status, &j.LastError, &j.CreatedAt, &j.EnqueuedAt, &j.FinishedAt); err != nil {
			return nil, fmt.Errorf("讀取 sync_job: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("讀取 sync_job: %w", err)
	}
	return jobs, nil
}

// CountWebhookEventsByTenant 回傳指定 tenant 已記錄的 webhook 事件筆數。
func (s *Store) CountWebhookEventsByTenant(ctx context.Context, tenantID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, countWebhookEventsByTenantSQL, tenantID).Scan(&n); err != nil {
		return 0, fmt.Errorf("統計 tenant %s 的 webhook_events: %w", tenantID, err)
	}
	return n, nil
}

// CountInvoicesByTenant 回傳指定 tenant 已寫入的 invoice 筆數，供同步測試確認寫入結果。
func (s *Store) CountInvoicesByTenant(ctx context.Context, tenantID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, countInvoicesByTenantSQL, tenantID).Scan(&n); err != nil {
		return 0, fmt.Errorf("統計 tenant %s 的 xero_invoices: %w", tenantID, err)
	}
	return n, nil
}

// DeleteSyncJob 以 compare-and-delete 刪除指定 job：只有 enqueued_at 仍等於快照值才刪。
// 回傳 false 代表處理期間被新事件復活（enqueued_at 已變），應保留 pending 待下一輪重做。
func (s *Store) DeleteSyncJob(ctx context.Context, tx *sql.Tx, id int64, enqueuedAt time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, deleteSyncJobSQL, id, enqueuedAt)
	if err != nil {
		return false, fmt.Errorf("刪除 sync_job %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("讀取 sync_job %d 的影響列數: %w", id, err)
	}
	return n > 0, nil
}

// InsertFailedSyncJob 插入失敗的 job 到 failed_sync_jobs 表，供除錯與重試。
func (s *Store) InsertFailedSyncJob(ctx context.Context, tx *sql.Tx, j FailedSyncJob) error {
	_, err := tx.ExecContext(ctx, insertFailedSyncJobSQL,
		j.TenantID, j.Entity, j.XeroID, j.Reason, j.LastError, j.FailedAt)
	if err != nil {
		return fmt.Errorf("插入 failed_sync_job: %w", err)
	}
	return nil
}

const updateCursorSQL = `
UPDATE sync_state
SET cursor_time = IF(
    ? IS NULL,
    cursor_time,
    GREATEST(?, IFNULL(cursor_time, ?))
)
WHERE tenant_id = ? AND entity = ?`

// UpdateCursor 只更新 cursor_time，不更新 status 和 last_run_at。
// 用於中間 flush，讓 sync_state 記錄進度但不改變狀態。
// 前置條件：帶 cursor 的中間 flush 前，sync_state 列必須已存在（Runner.Run／RunBatch 會先呼叫 MarkSyncRunning）。
func (s *Store) UpdateCursor(ctx context.Context, tx *sql.Tx, tenantID, entity string, cursor *time.Time) error {
	_, err := tx.ExecContext(ctx, updateCursorSQL, cursor, cursor, cursor, tenantID, entity)
	if err != nil {
		return fmt.Errorf("更新 cursor %s/%s: %w", tenantID, entity, err)
	}
	return nil
}

// UpsertSyncStateWithoutTx 不需要交易，用於空資料時更新 status。
func (s *Store) UpsertSyncStateWithoutTx(ctx context.Context, st SyncState) error {
	_, err := s.db.ExecContext(ctx, upsertSyncStateSQL,
		st.TenantID, st.Entity, st.CursorTime, st.LastRunAt, st.Status, st.LastError)
	if err != nil {
		return fmt.Errorf("upsert sync_state %s/%s: %w", st.TenantID, st.Entity, err)
	}
	return nil
}

const listSyncStatesSQL = `
SELECT tenant_id, entity, cursor_time, last_run_at, status, last_error
FROM sync_state
WHERE (? = '' OR tenant_id = ?) AND (? = '' OR entity = ?)
ORDER BY tenant_id, entity`

// ListSyncStates 列出同步狀態，支援 tenant 與 entity 過濾；空字串代表不過濾。
func (s *Store) ListSyncStates(ctx context.Context, tenantFilter, entityFilter string) ([]SyncState, error) {
	rows, err := s.db.QueryContext(ctx, listSyncStatesSQL, tenantFilter, tenantFilter, entityFilter, entityFilter)
	if err != nil {
		return nil, fmt.Errorf("查詢 sync_state 清單: %w", err)
	}
	defer rows.Close()

	states := make([]SyncState, 0)
	for rows.Next() {
		var st SyncState
		if err := rows.Scan(&st.TenantID, &st.Entity, &st.CursorTime, &st.LastRunAt, &st.Status, &st.LastError); err != nil {
			return nil, fmt.Errorf("讀取 sync_state: %w", err)
		}
		states = append(states, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("讀取 sync_state 清單: %w", err)
	}
	return states, nil
}

const countSyncJobsByStatusSQL = `
SELECT status, COUNT(*) FROM sync_jobs GROUP BY status`

// CountSyncJobsByStatus 統計 sync_jobs 各狀態的筆數。
func (s *Store) CountSyncJobsByStatus(ctx context.Context) (pending, processing, failed int, err error) {
	rows, err := s.db.QueryContext(ctx, countSyncJobsByStatusSQL)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("統計 sync_jobs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return 0, 0, 0, fmt.Errorf("讀取 sync_jobs 統計: %w", err)
		}
		switch status {
		case "pending":
			pending = count
		case "processing":
			processing = count
		case "failed":
			failed = count
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, fmt.Errorf("讀取 sync_jobs 統計: %w", err)
	}
	return pending, processing, failed, nil
}

const listAllTenantsSQL = `
SELECT tenant_id, tenant_name, auth_status, token_expiry,
	day_limit_remaining, minute_limit_remaining, app_minute_limit_remaining, rate_limit_snapshot_at
FROM xero_tenants ORDER BY tenant_id`

// ListAllTenants 列出全部 tenant（不限 auth_status），供 status API 使用；不查詢敏感欄位（token 密文、scopes）。
func (s *Store) ListAllTenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.db.QueryContext(ctx, listAllTenantsSQL)
	if err != nil {
		return nil, fmt.Errorf("查詢全部 tenant 清單: %w", err)
	}
	defer rows.Close()

	tenants := make([]Tenant, 0)
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(
			&t.TenantID, &t.TenantName, &t.AuthStatus, &t.TokenExpiry,
			&t.DayLimitRemaining, &t.MinuteLimitRemaining, &t.AppMinuteLimitRemaining, &t.RateLimitSnapshotAt); err != nil {
			return nil, fmt.Errorf("讀取 tenant: %w", err)
		}
		tenants = append(tenants, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("讀取全部 tenant 清單: %w", err)
	}
	return tenants, nil
}

const lastSyncAtByTenantSQL = `
SELECT tenant_id, MAX(last_run_at)
FROM sync_state
WHERE status = 'idle' AND last_run_at IS NOT NULL
GROUP BY tenant_id`

// GetLastSyncAtByTenant 查詢各 tenant 最後一次成功同步時間；回傳 map[tenantID]lastRunAt。
func (s *Store) GetLastSyncAtByTenant(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, lastSyncAtByTenantSQL)
	if err != nil {
		return nil, fmt.Errorf("查詢 last_sync_at: %w", err)
	}
	defer rows.Close()

	result := make(map[string]time.Time)
	for rows.Next() {
		var tenantID string
		var lastRunAt time.Time
		if err := rows.Scan(&tenantID, &lastRunAt); err != nil {
			return nil, fmt.Errorf("掃描 last_sync_at: %w", err)
		}
		result[tenantID] = lastRunAt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("迭代 last_sync_at: %w", err)
	}
	return result, nil
}

const countWebhookEventsSQL = `
SELECT
  IFNULL(SUM(CASE WHEN processed_at IS NULL THEN 1 ELSE 0 END), 0),
  IFNULL(SUM(CASE WHEN processed_at IS NOT NULL THEN 1 ELSE 0 END), 0),
  COUNT(*)
FROM webhook_events`

// CountWebhookEvents 統計 webhook_events 的 pending、processed 與總筆數。
func (s *Store) CountWebhookEvents(ctx context.Context) (pending, processed, total int, err error) {
	err = s.db.QueryRowContext(ctx, countWebhookEventsSQL).Scan(&pending, &processed, &total)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("統計 webhook_events: %w", err)
	}
	return pending, processed, total, nil
}
