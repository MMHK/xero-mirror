package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mmhk/xero-mirror/tests"
	"github.com/stretchr/testify/require"
)

// openTestStore 清空測試庫、套用 migration 並回傳 Store；無 TEST_MYSQL_DSN 時跳過。
func openTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("未設定 TEST_MYSQL_DSN")
	}
	tests.RequireTestDatabase(t, dsn)
	tests.LockTestDatabase(t, dsn)
	cleaner, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	dropAllTables(t, cleaner)
	require.NoError(t, cleaner.Close())
	db, err := OpenMigrated(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return NewStore(db)
}

func TestUpsertInvoiceIdempotent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	inv := Invoice{TenantID: "t1", InvoiceID: "inv-1", Total: "100.0000", AmountDue: "100.0000", SyncedAt: time.Now().UTC()}
	write := func() {
		require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error { return s.UpsertInvoice(ctx, tx, inv) }))
	}
	write()
	status := "PAID"
	inv.Status, inv.Total = &status, "88.0000"
	write()

	var n int
	require.NoError(t, s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM xero_invoices WHERE tenant_id = ? AND invoice_id = ?", "t1", "inv-1").Scan(&n))
	require.Equal(t, 1, n)
	var gotStatus, gotTotal string
	require.NoError(t, s.db.QueryRowContext(ctx,
		"SELECT status, total FROM xero_invoices WHERE tenant_id = ? AND invoice_id = ?", "t1", "inv-1").
		Scan(&gotStatus, &gotTotal))
	require.Equal(t, "PAID", gotStatus)
	require.Equal(t, "88.0000", gotTotal)
}

func TestInsertWebhookEventDedup(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	ev := WebhookEvent{EventID: "ev-1", TenantID: "t1", Entity: "INVOICE", XeroID: "inv-1", ReceivedAt: time.Now().UTC()}
	insert := func() bool {
		var dup bool
		require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			dup, err = s.InsertWebhookEvent(ctx, tx, ev)
			return err
		}))
		return dup
	}
	require.False(t, insert())
	require.True(t, insert())
}

func TestWithTxRollback(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if uerr := s.UpsertContact(ctx, tx, Contact{TenantID: "t1", ContactID: "c-1", SyncedAt: time.Now().UTC()}); uerr != nil {
			return uerr
		}
		return errors.New("故意失敗")
	})
	require.Error(t, err)
	var n int
	require.NoError(t, s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM xero_contacts WHERE tenant_id = ?", "t1").Scan(&n))
	require.Zero(t, n)
}

// TestUpsertInvoiceLongNumber 驗證 255 字元的 Xero 發票號可完整寫入並讀回。
func TestUpsertInvoiceLongNumber(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	number := strings.Repeat("N", 255)
	inv := Invoice{TenantID: "t1", InvoiceID: "inv-long", Number: &number, SyncedAt: time.Now().UTC()}
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error { return s.UpsertInvoice(ctx, tx, inv) }))

	var got string
	require.NoError(t, s.db.QueryRowContext(ctx,
		"SELECT number FROM xero_invoices WHERE tenant_id = ? AND invoice_id = ?", "t1", "inv-long").Scan(&got))
	require.Equal(t, number, got)
}

// TestMarkSyncRunning 驗證首次呼叫 INSERT 列（status='running'）；第二次呼叫 UPDATE（last_error 清空）。
func TestMarkSyncRunning(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.MarkSyncRunning(ctx, "t-running", "INVOICE"))
	st, err := s.GetSyncState(ctx, "t-running", "INVOICE")
	require.NoError(t, err)
	require.Equal(t, "running", st.Status)
	require.Nil(t, st.LastError)

	// 模擬先前有錯誤，再標記 running 應清空 last_error
	require.NoError(t, s.MarkSyncFailed(ctx, "t-running", "INVOICE", "舊錯誤"))
	require.NoError(t, s.MarkSyncRunning(ctx, "t-running", "INVOICE"))
	st, err = s.GetSyncState(ctx, "t-running", "INVOICE")
	require.NoError(t, err)
	require.Equal(t, "running", st.Status)
	require.Nil(t, st.LastError)
}

// TestMarkSyncFailed 驗證首次呼叫 INSERT 列（status='failed', last_error='...'）；第二次呼叫 UPDATE。
func TestMarkSyncFailed(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.MarkSyncFailed(ctx, "t-failed", "INVOICE", "首次失敗"))
	st, err := s.GetSyncState(ctx, "t-failed", "INVOICE")
	require.NoError(t, err)
	require.Equal(t, "failed", st.Status)
	require.NotNil(t, st.LastError)
	require.Equal(t, "首次失敗", *st.LastError)

	require.NoError(t, s.MarkSyncFailed(ctx, "t-failed", "INVOICE", "第二次失敗"))
	st, err = s.GetSyncState(ctx, "t-failed", "INVOICE")
	require.NoError(t, err)
	require.Equal(t, "failed", st.Status)
	require.Equal(t, "第二次失敗", *st.LastError)
}

// TestMarkSyncFailedPreservesCursor 驗證 MarkSyncFailed 不會動到 cursor_time。
func TestMarkSyncFailedPreservesCursor(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	// 正式流程由 Runner.Run 先建立 sync_state 列，這裡照做。
	require.NoError(t, s.MarkSyncRunning(ctx, "t-cursor-preserve", "INVOICE"))
	require.NoError(t, s.ApplyBatch(ctx, Batch{
		TenantID: "t-cursor-preserve", Entity: "INVOICE", Cursor: &cursor,
	}))
	require.NoError(t, s.MarkSyncFailed(ctx, "t-cursor-preserve", "INVOICE", "失敗但 cursor 不動"))
	st, err := s.GetSyncState(ctx, "t-cursor-preserve", "INVOICE")
	require.NoError(t, err)
	require.NotNil(t, st.CursorTime)
	require.True(t, st.CursorTime.Equal(cursor), "MarkSyncFailed 不得動到 cursor_time")
	require.Equal(t, "failed", st.Status)
}

// TestMarkSyncFailedUpdatesLastRunAt 驗證 MarkSyncFailed 會更新 last_run_at。
func TestMarkSyncFailedUpdatesLastRunAt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	// 先建立一筆記錄
	require.NoError(t, s.MarkSyncFailed(ctx, "t-failed-last-run", "INVOICE", "首次失敗"))

	// 再次呼叫 MarkSyncFailed，last_run_at 應該更新為現在
	before := time.Now().UTC().Add(-time.Second)
	require.NoError(t, s.MarkSyncFailed(ctx, "t-failed-last-run", "INVOICE", "新錯誤"))
	after := time.Now().UTC().Add(time.Second)

	st, err := s.GetSyncState(ctx, "t-failed-last-run", "INVOICE")
	require.NoError(t, err)
	require.NotNil(t, st.LastRunAt, "MarkSyncFailed 應更新 last_run_at")
	require.True(t, st.LastRunAt.After(before), "last_run_at 應在呼叫時間之後")
	require.True(t, st.LastRunAt.Before(after), "last_run_at 應在合理範圍內")
}

// TestMarkWebhookEventsProcessedBoundary 驗證只標記同 tenant／entity／xero_id 且 received_at <= upTo 的事件。
func TestMarkWebhookEventsProcessedBoundary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	upTo := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	events := []WebhookEvent{
		{EventID: "ev-early", TenantID: "t1", Entity: "CREDIT_NOTES", XeroID: "cn-1", ReceivedAt: upTo.Add(-time.Hour)},
		{EventID: "ev-late", TenantID: "t1", Entity: "CREDIT_NOTES", XeroID: "cn-1", ReceivedAt: upTo.Add(time.Hour)},
		{EventID: "ev-other", TenantID: "t2", Entity: "CREDIT_NOTES", XeroID: "cn-1", ReceivedAt: upTo.Add(-time.Hour)},
	}
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, e := range events {
			if _, err := s.InsertWebhookEvent(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return s.MarkWebhookEventsProcessed(ctx, tx, "t1", "CREDIT_NOTES", "cn-1", upTo, upTo)
	}))
	for _, c := range []struct {
		id   string
		want bool
	}{{"ev-early", true}, {"ev-late", false}, {"ev-other", false}} {
		var processed sql.NullTime
		require.NoError(t, s.db.QueryRowContext(ctx,
			"SELECT processed_at FROM webhook_events WHERE event_id = ?", c.id).Scan(&processed))
		require.Equal(t, c.want, processed.Valid, c.id)
	}
}

// seedMarkStatusNotes 種入 t-a／t-b 各一筆 AUTHORISED credit note。
func seedMarkStatusNotes(t *testing.T, s *Store, ctx context.Context, syncedAt time.Time) {
	t.Helper()
	status := "AUTHORISED"
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, tenant := range []string{"t-a", "t-b"} {
			if err := s.UpsertCreditNote(ctx, tx, CreditNote{
				TenantID: tenant, CreditNoteID: "cn-1", Status: &status, SyncedAt: syncedAt,
			}); err != nil {
				return err
			}
		}
		return nil
	}))
}

// assertMarkStatus 驗證指定 tenant 的 credit note 狀態與 synced_at。
func assertMarkStatus(t *testing.T, s *Store, ctx context.Context, tenant, want string, wantAt time.Time) {
	t.Helper()
	var status string
	var syncedAt time.Time
	require.NoError(t, s.db.QueryRowContext(ctx,
		"SELECT status, synced_at FROM xero_credit_notes WHERE tenant_id = ? AND credit_note_id = ?",
		tenant, "cn-1").Scan(&status, &syncedAt))
	require.Equal(t, want, status, tenant)
	require.True(t, syncedAt.Equal(wantAt), tenant)
}

// TestMarkStatusTenantIsolationAndNoop 驗證 MarkStatus 只更新目標 tenant，且不存在的 ID 為 no-op。
func TestMarkStatusTenantIsolationAndNoop(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() {
		require.NoError(t, s.DeleteTenant(ctx, "t-a"))
		require.NoError(t, s.DeleteTenant(ctx, "t-b"))
	})
	seed := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	seedMarkStatusNotes(t, s, ctx, seed)
	at := seed.Add(time.Hour)
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return s.MarkStatus(ctx, tx, "t-a", "CREDIT_NOTES", "cn-1", "VOIDED", at)
	}))
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return s.MarkStatus(ctx, tx, "t-a", "CREDIT_NOTES", "missing", "VOIDED", at)
	}))
	assertMarkStatus(t, s, ctx, "t-a", "VOIDED", at)
	assertMarkStatus(t, s, ctx, "t-b", "AUTHORISED", seed)
}

// TestGetLastSyncAtByTenantUsesIdle 驗證只取 status='idle' 的 last_run_at，忽略更晚的 failed。
func TestGetLastSyncAtByTenantUsesIdle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, s.DeleteTenant(ctx, "t-last-sync")) })
	idleAt := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	failedAt := idleAt.Add(time.Hour)
	require.NoError(t, s.UpsertSyncStateWithoutTx(ctx, SyncState{
		TenantID: "t-last-sync", Entity: "INVOICE", LastRunAt: &idleAt, Status: "idle",
	}))
	require.NoError(t, s.UpsertSyncStateWithoutTx(ctx, SyncState{
		TenantID: "t-last-sync", Entity: "CONTACT", LastRunAt: &failedAt, Status: "failed",
	}))
	got, err := s.GetLastSyncAtByTenant(ctx)
	require.NoError(t, err)
	at, ok := got["t-last-sync"]
	require.True(t, ok, "應回傳 idle 的 tenant")
	require.True(t, at.Equal(idleAt), "應取 idle 時間而非較晚的 failed")
}

// enqueueTestJob 以固定租戶入列一筆 job，供 sync_jobs 相關測試共用。
func enqueueTestJob(t *testing.T, s *Store, reason string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		return s.EnqueueSyncJob(ctx, tx, SyncJob{
			TenantID: "t-jobs", Entity: "INVOICES", XeroID: "inv-1",
			Reason: reason, CreatedAt: time.Now().UTC(),
		})
	}))
}

// TestEnqueueSyncJobReviveRefreshesEnqueuedAt 驗證同鍵重送會刷新 enqueued_at 與 reason。
func TestEnqueueSyncJobReviveRefreshesEnqueuedAt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, s.DeleteTenant(ctx, "t-jobs")) })
	enqueueTestJob(t, s, "webhook:CREATE")
	first, err := s.GetPendingSyncJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, first, 1)

	// 不依賴時間前進（微秒解析度下 Sleep 不保證），直接比對重送後 enqueued_at 必須改變；
	// 若 ON DUPLICATE KEY UPDATE 未刷新 enqueued_at（舊行為），兩者會相等而失敗。
	enqueueTestJob(t, s, "webhook:UPDATE")

	second, err := s.GetPendingSyncJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, "webhook:UPDATE", second[0].Reason)
	require.False(t, second[0].EnqueuedAt.Equal(first[0].EnqueuedAt), "重送應刷新 enqueued_at")
}

// TestDeleteSyncJobSkipsRevivedJob 驗證處理期間被復活的 job 不會被舊快照刪掉。
func TestDeleteSyncJobSkipsRevivedJob(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, s.DeleteTenant(ctx, "t-jobs")) })
	enqueueTestJob(t, s, "webhook:CREATE")
	jobs, err := s.GetPendingSyncJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	stale := jobs[0]

	time.Sleep(2 * time.Millisecond)
	enqueueTestJob(t, s, "webhook:UPDATE")

	var deleted bool
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		var derr error
		deleted, derr = s.DeleteSyncJob(ctx, tx, stale.ID, stale.EnqueuedAt)
		return derr
	}))
	require.False(t, deleted)
	jobs, err = s.GetPendingSyncJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1, "被復活的 job 應保留 pending")
}

// TestDeleteSyncJobDeletesUnchangedJob 驗證 enqueued_at 未變時 compare-and-delete 會真的刪除。
func TestDeleteSyncJobDeletesUnchangedJob(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() { require.NoError(t, s.DeleteTenant(ctx, "t-jobs")) })
	enqueueTestJob(t, s, "webhook:CREATE")
	jobs, err := s.GetPendingSyncJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)

	var deleted bool
	require.NoError(t, s.WithTx(ctx, func(tx *sql.Tx) error {
		var derr error
		deleted, derr = s.DeleteSyncJob(ctx, tx, jobs[0].ID, jobs[0].EnqueuedAt)
		return derr
	}))
	require.True(t, deleted)
	jobs, err = s.GetPendingSyncJobs(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, jobs)
}
