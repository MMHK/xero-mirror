package sync

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmhk/xero-mirror/pkg/store"
	"github.com/mmhk/xero-mirror/pkg/xero"
	"github.com/mmhk/xero-mirror/tests"
	"github.com/stretchr/testify/require"
)

// newRunner 建立指向 httptest.Server 的 Runner；store 傳 nil（測試回應皆為空，不寫 DB）。
func newRunner(t *testing.T, h http.HandlerFunc) *Runner {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := xero.NewClientWithTokenSource(srv.URL, func(context.Context, string) (string, error) {
		return "tok", nil
	})
	require.NoError(t, err)
	return NewRunner(c, nil)
}

// monthWindow 回傳 2026-05 的半開區間 [2026-05-01, 2026-06-01)。
func monthWindow() Window {
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	return Window{MonthStart: &start, MonthEnd: &end}
}

func TestRunSendsIfModifiedSince(t *testing.T) {
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	got := make(chan string, 1)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.Header.Get("If-Modified-Since")
		fmt.Fprint(w, `{"Invoices":[]}`)
	})
	require.NoError(t, r.Run(context.Background(), "t1", EntityInvoices, Window{Cursor: &cursor}))
	require.Equal(t, cursor.Format(http.TimeFormat), <-got)
}

func TestRunMonthWindowFallback(t *testing.T) {
	got := make(chan url.Values, 1)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.URL.Query()
		fmt.Fprint(w, `{"Contacts":[]}`)
	})
	require.NoError(t, r.Run(context.Background(), "t1", EntityContacts, monthWindow()))
	q := <-got
	// Contacts 現在使用 UpdatedDateUTC 進行月度過濾
	require.Contains(t, q.Get("where"), "UpdatedDateUTC>=DateTime(2026,5,1)")
	require.Contains(t, q.Get("where"), "UpdatedDateUTC<DateTime(2026,6,1)")
	require.Empty(t, q.Get("from"))
	require.Empty(t, q.Get("to"))
	require.Equal(t, "1", q.Get("page"))
}

func TestRunAccountsNoPagination(t *testing.T) {
	got := make(chan url.Values, 1)
	var calls atomic.Int32
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		got <- req.URL.Query()
		fmt.Fprint(w, `{"Accounts":[]}`)
	})
	require.NoError(t, r.Run(context.Background(), "t1", EntityAccounts, Window{}))
	require.Empty(t, (<-got).Get("page"))
	require.Equal(t, int32(1), calls.Load())
}

func TestRunMonthUsesWhereClause(t *testing.T) {
	got := make(chan url.Values, 1)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.URL.Query()
		fmt.Fprint(w, `{"Invoices":[]}`)
	})
	require.NoError(t, r.Run(context.Background(), "t1", EntityInvoices, monthWindow()))
	q := <-got
	require.Contains(t, q.Get("where"), "DateTime(2026,5,1)")
	require.Contains(t, q.Get("where"), "DateTime(2026,6,1)")
	require.Empty(t, q.Get("from"))
	require.Empty(t, q.Get("to"))
}

// TestRunMonthUsesCorrectDateField 驗證各實體使用正確的日期欄位進行月度過濾（表驅動）。
func TestRunMonthUsesCorrectDateField(t *testing.T) {
	cases := []struct {
		entity Entity
		field  string
		json   string
	}{
		{EntityInvoices, "Date", `{"Invoices":[]}`},
		{EntityCreditNotes, "Date", `{"CreditNotes":[]}`},
		{EntityPayments, "Date", `{"Payments":[]}`},
		{EntityContacts, "UpdatedDateUTC", `{"Contacts":[]}`},
		{EntityAccounts, "UpdatedDateUTC", `{"Accounts":[]}`},
	}
	for _, c := range cases {
		// CreditNotes 會追加 VOIDED／DELETED 兩支查詢，buffered 3 避免 handler 阻塞。
		got := make(chan url.Values, 3)
		r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
			got <- req.URL.Query()
			fmt.Fprint(w, c.json)
		})
		require.NoError(t, r.Run(context.Background(), "t1", c.entity, monthWindow()), string(c.entity))
		q := <-got
		where := q.Get("where")
		require.Contains(t, where, c.field+">=DateTime(2026,5,1)", string(c.entity))
		require.Contains(t, where, c.field+"<DateTime(2026,6,1)", string(c.entity))
	}
}

func TestRunCursorMonthMutuallyExclusive(t *testing.T) {
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	r := newRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"Invoices":[]}`)
	})
	w := monthWindow()
	w.Cursor = &cursor
	err := r.Run(context.Background(), "t1", EntityInvoices, w)
	require.ErrorContains(t, err, "Cursor 與月度視窗不可同時使用")
	require.Zero(t, calls.Load(), "參數衝突時不得發出任何請求")
}

func TestApplyBatchCursorNeverDowngrades(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("未設定 TEST_MYSQL_DSN")
	}
	tests.LockTestDatabase(t, dsn)
	db, err := store.OpenMigrated(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	s := store.NewStore(db)
	ctx := context.Background()
	t2 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	// 帶 cursor 的中間 flush 前，sync_state 列必須已存在（正式流程由 Runner.Run 建立）。
	require.NoError(t, s.MarkSyncRunning(ctx, "downgrade", "INVOICE"))
	for _, cur := range []time.Time{t2, t2.Add(-time.Hour)} {
		require.NoError(t, s.ApplyBatch(ctx, store.Batch{TenantID: "downgrade", Entity: "INVOICE", Cursor: &cur}))
	}
	st, err := s.GetSyncState(ctx, "downgrade", "INVOICE")
	require.NoError(t, err)
	require.NotNil(t, st.CursorTime)
	require.True(t, st.CursorTime.Equal(t2), "較舊的 cursor 不得覆蓋既有水位")
}

func TestRunBatchDedupKeepsOrder(t *testing.T) {
	var calls atomic.Int32
	got := make(chan string, 1)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		got <- req.URL.Query().Get("IDs")
		fmt.Fprint(w, `{"Invoices":[{"InvoiceID":"inv-a"},{"InvoiceID":"inv-b"}]}`)
	})
	err := r.RunBatch(context.Background(), "t1", EntityInvoices, []string{"inv-a", "inv-b", "inv-a", ""})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load(), "去重後只發一次請求")
	require.Equal(t, "inv-a,inv-b", <-got)
}

func TestRunBatchChunksAt30(t *testing.T) {
	var calls atomic.Int32
	got := make(chan string, 2)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		idsParam := req.URL.Query().Get("IDs")
		got <- idsParam
		objs := make([]string, 0, 30)
		for _, id := range strings.Split(idsParam, ",") {
			objs = append(objs, fmt.Sprintf(`{"InvoiceID":%q}`, id))
		}
		fmt.Fprintf(w, `{"Invoices":[%s]}`, strings.Join(objs, ","))
	})
	ids := make([]string, 31)
	for i := range ids {
		ids[i] = fmt.Sprintf("inv-%d", i)
	}
	require.NoError(t, r.RunBatch(context.Background(), "t1", EntityInvoices, ids))
	require.Equal(t, int32(2), calls.Load())
	first, second := <-got, <-got
	require.Len(t, strings.Split(first, ","), 30)
	require.Len(t, strings.Split(second, ","), 1)
}

func TestRunBatchRejectsUnsupported(t *testing.T) {
	var calls atomic.Int32
	r := newRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"CreditNotes":[]}`)
	})
	err := r.RunBatch(context.Background(), "t1", EntityCreditNotes, []string{"cn-1"})
	require.ErrorContains(t, err, "不支援批量 IDs")
	require.Zero(t, calls.Load(), "不支援的端點不得發出請求")
}

// emptyByEntity 是各實體空陣列回應的 JSON key 對照。
var emptyByEntity = map[Entity]string{
	EntityInvoices:    `{"Invoices":[]}`,
	EntityCreditNotes: `{"CreditNotes":[]}`,
	EntityPayments:    `{"Payments":[]}`,
	EntityContacts:    `{"Contacts":[]}`,
	EntityAccounts:    `{"Accounts":[]}`,
}

// newDBRunner 建立帶 Store 並指向 httptest.Server 的 Runner；無 TEST_MYSQL_DSN 時跳過。
func newDBRunner(t *testing.T, h http.HandlerFunc) (*Runner, *store.Store) {
	t.Helper()
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("未設定 TEST_MYSQL_DSN")
	}
	tests.LockTestDatabase(t, dsn)
	db, err := store.OpenMigrated(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := xero.NewClientWithTokenSource(srv.URL, func(context.Context, string) (string, error) {
		return "tok", nil
	})
	require.NoError(t, err)
	return NewRunner(c, store.NewStore(db)), store.NewStore(db)
}

func TestEntitiesFixedOrder(t *testing.T) {
	want := []Entity{EntityInvoices, EntityCreditNotes, EntityPayments, EntityContacts, EntityAccounts}
	require.Equal(t, want, Entities())
}

func TestRunIncrementalUsesCursor(t *testing.T) {
	ctx := context.Background()
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	got := make(chan string, 1)
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.Header.Get("If-Modified-Since")
		fmt.Fprint(w, emptyByEntity[EntityInvoices])
	})
	// 先寫入 cursor 水位，再驗證增量請求有帶 If-Modified-Since。
	// 帶 cursor 的中間 flush 前，sync_state 列必須已存在（正式流程由 Runner.Run 建立）。
	require.NoError(t, st.MarkSyncRunning(ctx, "t1", string(EntityInvoices)))
	require.NoError(t, st.ApplyBatch(ctx, store.Batch{
		TenantID: "t1", Entity: string(EntityInvoices), Cursor: &cursor,
	}))
	require.NoError(t, r.RunIncremental(ctx, "t1", EntityInvoices))
	require.Equal(t, cursor.Format(http.TimeFormat), <-got)
}

func TestRunTenantContinuesOnEntityError(t *testing.T) {
	// 用 400（不觸發 client 重試退避）讓 CreditNotes 立即失敗，驗證其餘實體仍續跑。
	var calls atomic.Int32
	r, _ := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		entity := entityFromPath(req.URL.Path)
		calls.Add(1)
		if entity == EntityCreditNotes {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, emptyByEntity[entity])
	})
	require.NoError(t, r.RunTenant(context.Background(), "t1"), "單一實體失敗應降級續跑且整體回 nil")
	require.Equal(t, int32(len(Entities())), calls.Load(), "五個實體都應被呼叫")
}

// entityFromPath 把測試請求路徑（如 /CreditNotes）對回 Entity。
func entityFromPath(path string) Entity {
	for e, spec := range entitySpecs {
		if spec.path == path {
			return e
		}
	}
	return ""
}

// insertTestTenant 以固定 ID 冪等 upsert 測試 tenant，重跑不會產生重複列。
func insertTestTenant(ctx context.Context, st *store.Store, tenantID string) error {
	now := time.Now().UTC()
	return st.WithTx(ctx, func(tx *sql.Tx) error {
		return st.UpsertTenant(ctx, tx, store.Tenant{
			TenantID: tenantID, TenantName: tenantID,
			AuthStatus: "active", CreatedAt: now, UpdatedAt: now,
		})
	})
}

// TestRunAllMonthCoversTenantsAndEntities 驗證月度回補對每個 tenant 都跑完五個實體，
// 且全部成功時回 nil（DB 可能殘留其他 tenant，斷言只看本測試建立的兩個）。
func TestRunAllMonthCoversTenantsAndEntities(t *testing.T) {
	ctx := context.Background()
	hits := make(map[string]map[Entity]int)
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		tenant, entity := req.Header.Get("Xero-tenant-id"), entityFromPath(req.URL.Path)
		if hits[tenant] == nil {
			hits[tenant] = make(map[Entity]int)
		}
		hits[tenant][entity]++
		fmt.Fprint(w, emptyByEntity[entity])
	})
	tenants := []string{"t13month-a", "t13month-b"}
	for _, id := range tenants {
		require.NoError(t, insertTestTenant(ctx, st, id))
		t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, id)) })
	}
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, r.RunAllMonth(ctx, start, start.AddDate(0, 1, 0)))
	for _, id := range tenants {
		require.Len(t, hits[id], len(Entities()), "tenant %s 應涵蓋五個實體", id)
		for _, e := range Entities() {
			want := 1
			if e == EntityCreditNotes {
				want = 3 // 主查詢 + VOIDED + DELETED 追加查詢
			}
			require.Equal(t, want, hits[id][e], "tenant %s 的 %s 請求次數不符", id, e)
		}
	}
}

// TestRunAllIncrementalReportsFailedTenant 驗證單一 tenant 全實體失敗時回錯誤，
// 且該 tenant 的五個實體都仍被嘗試。
func TestRunAllIncrementalReportsFailedTenant(t *testing.T) {
	ctx := context.Background()
	const badTenant = "t13inc-fail"
	var attempts atomic.Int32
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Xero-tenant-id") == badTenant {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, emptyByEntity[entityFromPath(req.URL.Path)])
	})
	require.NoError(t, insertTestTenant(ctx, st, badTenant))
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, badTenant)) })
	require.ErrorContains(t, r.RunAllIncremental(ctx), "同步失敗")
	require.Equal(t, int32(len(Entities())), attempts.Load(), "五個實體都應嘗試")
}

// TestRunMonthDoesNotAdvanceCursor 驗證月度回補會寫入資料，但不得推進 sync_state 的 cursor。
func TestRunMonthDoesNotAdvanceCursor(t *testing.T) {
	ctx := context.Background()
	const tenant = "t13month-cursor"
	cursor := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	r, st := newDBRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"Invoices":[{"InvoiceID":"inv-month-1","Total":123.4500}]}`)
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	// 帶 cursor 的中間 flush 前，sync_state 列必須已存在（正式流程由 Runner.Run 建立）。
	require.NoError(t, st.MarkSyncRunning(ctx, tenant, string(EntityInvoices)))
	require.NoError(t, st.ApplyBatch(ctx, store.Batch{
		TenantID: tenant, Entity: string(EntityInvoices), Cursor: &cursor,
	}))
	require.NoError(t, r.Run(ctx, tenant, EntityInvoices, monthWindow()))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.NotNil(t, got.CursorTime)
	require.True(t, got.CursorTime.Equal(cursor), "月度回補不得推進 cursor")
	n, err := st.CountInvoicesByTenant(ctx, tenant)
	require.NoError(t, err)
	require.Equal(t, 1, n, "invoice 應已寫入")
}

// TestRunFetchFailureKeepsCursor 驗證抓取失敗時不推進 cursor，下次仍從原水位續跑。
func TestRunFetchFailureKeepsCursor(t *testing.T) {
	ctx := context.Background()
	const tenant = "t13fail-cursor"
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	// 400 不觸發 client 重試，讓抓取立即失敗。
	r, st := newDBRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	// 帶 cursor 的中間 flush 前，sync_state 列必須已存在（正式流程由 Runner.Run 建立）。
	require.NoError(t, st.MarkSyncRunning(ctx, tenant, string(EntityInvoices)))
	require.NoError(t, st.ApplyBatch(ctx, store.Batch{
		TenantID: tenant, Entity: string(EntityInvoices), Cursor: &cursor,
	}))
	require.Error(t, r.Run(ctx, tenant, EntityInvoices, Window{Cursor: &cursor}))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.NotNil(t, got.CursorTime)
	require.True(t, got.CursorTime.Equal(cursor), "抓取失敗不得推進 cursor")
}

// TestParseEntity 驗證別名表大小寫不敏感、可含頭尾空白，未知值回 false（表驅動）。
func TestParseEntity(t *testing.T) {
	cases := []struct {
		raw  string
		want Entity
		ok   bool
	}{
		{"contacts", EntityContacts, true},
		{"contact", EntityContacts, true},
		{"accounts", EntityAccounts, true},
		{"account", EntityAccounts, true},
		{"  Invoices ", EntityInvoices, true},
		{"invoice", EntityInvoices, true},
		{"creditnotes", EntityCreditNotes, true},
		{"credit_notes", EntityCreditNotes, true},
		{"creditnote", EntityCreditNotes, true},
		{"payment", EntityPayments, true},
		{"nonsense", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		e, ok := ParseEntity(c.raw)
		require.Equal(t, c.ok, ok, c.raw)
		require.Equal(t, c.want, e, c.raw)
	}
}

// TestRunEntityRejectsUnknown 驗證未知實體在讀 tenant 清單前就回錯（store 為 nil 也不得 panic）。
func TestRunEntityRejectsUnknown(t *testing.T) {
	r := &Runner{}
	unknown := Entity("NONSENSE")
	require.ErrorContains(t, r.RunEntityIncremental(context.Background(), unknown), "未知的實體")
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	require.ErrorContains(t, r.RunEntityMonth(context.Background(), start, start.AddDate(0, 1, 0), unknown), "未知的實體")
}

// TestRunEntityIncrementalOnlyRequestsEntity 驗證指定 payments 時只打 /Payments，不請求其他實體。
func TestRunEntityIncrementalOnlyRequestsEntity(t *testing.T) {
	ctx := context.Background()
	const tenant = "t17entity-payments"
	var all, invoices atomic.Int32
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Xero-tenant-id") == tenant {
			all.Add(1)
			if req.URL.Path == "/Invoices" {
				invoices.Add(1)
			}
		}
		if req.URL.Path != "/Payments" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, emptyByEntity[EntityPayments])
	})
	require.NoError(t, insertTestTenant(ctx, st, tenant))
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	require.NoError(t, r.RunEntityIncremental(ctx, EntityPayments))
	require.Equal(t, int32(1), all.Load(), "指定 payments 時只應送出一次請求")
	require.Zero(t, invoices.Load(), "指定 payments 時不得請求 /Invoices")
}

// TestRunEntityMonthOnlyRequestsEntity 驗證月度模式只打指定端點、資料寫入但 cursor 不推進。
func TestRunEntityMonthOnlyRequestsEntity(t *testing.T) {
	ctx := context.Background()
	const tenant = "t17entity-month"
	var all atomic.Int32
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Xero-tenant-id") == tenant {
			all.Add(1)
		}
		if req.URL.Path != "/Payments" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"Payments":[{"PaymentID":"pay-month-1","Amount":10.0000,"Date":"/Date(1746057600000+0000)/","UpdatedDateUTC":"/Date(1746057600000+0000)/"}]}`)
	})
	require.NoError(t, insertTestTenant(ctx, st, tenant))
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, r.RunEntityMonth(ctx, start, start.AddDate(0, 1, 0), EntityPayments))
	require.Equal(t, int32(1), all.Load(), "月度模式只應請求 /Payments 一次")
	state, err := st.GetSyncState(ctx, tenant, string(EntityPayments))
	require.NoError(t, err, "資料寫入後應有 sync_state")
	require.Nil(t, state.CursorTime, "月度模式不得推進 cursor")
}

// TestRunSendsIfModifiedSinceByEntity 驗證 CreditNotes／Payments／Contacts 帶 Cursor 時送出
// If-Modified-Since，格式為 http.TimeFormat（表驅動）。
func TestRunSendsIfModifiedSinceByEntity(t *testing.T) {
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for _, entity := range []Entity{EntityCreditNotes, EntityPayments, EntityContacts} {
		got := make(chan string, 3)
		r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
			got <- req.Header.Get("If-Modified-Since")
			fmt.Fprint(w, emptyByEntity[entity])
		})
		require.NoError(t, r.Run(context.Background(), "t1", entity, Window{Cursor: &cursor}))
		require.Equal(t, cursor.Format(http.TimeFormat), <-got, string(entity))
	}
}

// TestRunOmitsIfModifiedSinceWithoutCursor 驗證首跑（Cursor 為 nil）不送 If-Modified-Since。
func TestRunOmitsIfModifiedSinceWithoutCursor(t *testing.T) {
	for _, entity := range []Entity{EntityCreditNotes, EntityPayments, EntityContacts} {
		got := make(chan bool, 3)
		r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
			got <- req.Header.Get("If-Modified-Since") != ""
			fmt.Fprint(w, emptyByEntity[entity])
		})
		require.NoError(t, r.Run(context.Background(), "t1", entity, Window{}))
		require.False(t, <-got, string(entity))
	}
}

// invoicePage 產生 n 筆 invoice 的單頁 JSON，UpdatedDateUTC 全部為 at（毫秒精度）。
func invoicePage(prefix string, n int, at time.Time) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(
			`{"InvoiceID":"%s-%d","Total":1.0000,"UpdatedDateUTC":"/Date(%d+0000)/"}`,
			prefix, i, at.UnixMilli())
	}
	return `{"Invoices":[` + strings.Join(items, ",") + `]}`
}

// TestRunChunkedWriteAdvancesCursor 驗證 600 筆分 6 頁（超過 writeChunkRows）會中途 flush，
// 最終資料完整，且 cursor 只在整輪結束時推進到最大 UpdatedDateUTC。
func TestRunChunkedWriteAdvancesCursor(t *testing.T) {
	ctx := context.Background()
	const tenant = "t4chunk-ok"
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page > 6 {
			fmt.Fprint(w, `{"Invoices":[]}`)
			return
		}
		fmt.Fprint(w, invoicePage(fmt.Sprintf("inv-%d", page), 100, base.Add(time.Duration(page)*time.Minute)))
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	require.NoError(t, r.Run(ctx, tenant, EntityInvoices, Window{}))
	n, err := st.CountInvoicesByTenant(ctx, tenant)
	require.NoError(t, err)
	require.Equal(t, 600, n, "六頁共 600 筆都應寫入")
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.NotNil(t, got.CursorTime)
	// -1 秒策略：cursor = maxAt - 1s
	expected := base.Add(6 * time.Minute).Add(-time.Second)
	require.True(t, got.CursorTime.Equal(expected), "cursor 應為最大 UpdatedDateUTC - 1s")
}

// TestRunChunkedWriteFailureAdvancesCursorToLastChunk 驗證第 7 頁失敗時，前段已 flush 的資料留在 DB，
// 中間 flush 已推進 cursor 到 maxAt - 1 秒（-1 秒策略），status 為 failed。
func TestRunChunkedWriteFailureAdvancesCursorToLastChunk(t *testing.T) {
	ctx := context.Background()
	const tenant = "t4chunk-fail"
	old := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page > 6 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, invoicePage(fmt.Sprintf("inv-fail-%d", page), 100, base.Add(time.Duration(page)*time.Minute)))
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	// 帶 cursor 的中間 flush 前，sync_state 列必須已存在（正式流程由 Runner.Run 建立）。
	require.NoError(t, st.MarkSyncRunning(ctx, tenant, string(EntityInvoices)))
	require.NoError(t, st.ApplyBatch(ctx, store.Batch{
		TenantID: tenant, Entity: string(EntityInvoices), Cursor: &old,
	}))
	require.Error(t, r.Run(ctx, tenant, EntityInvoices, Window{Cursor: &old}))
	n, err := st.CountInvoicesByTenant(ctx, tenant)
	require.NoError(t, err)
	require.Equal(t, 500, n, "DB 應只有第一次 flush 的 500 筆")
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.NotNil(t, got.CursorTime)
	// 中間 flush 已推進 cursor 到前 5 頁的 maxAt - 1 秒
	expectedCursor := base.Add(5 * time.Minute).Add(-time.Second)
	require.True(t, got.CursorTime.Equal(expectedCursor), "中間 flush 應推進 cursor 到 maxAt - 1 秒")
	require.Equal(t, "failed", got.Status, "最終 fetch 失敗時 status 應為 failed")
}

// TestRunMonthChunkBoundaryFinalizesIdle 驗證 month 模式資料量剛好是 writeChunkRows 整數倍時，
// 最後一頁的中途 flush 已寫完全部資料，收尾仍要把 sync_state.status 從 running 收成 idle。
func TestRunMonthChunkBoundaryFinalizesIdle(t *testing.T) {
	ctx := context.Background()
	const tenant = "t4chunk-boundary"
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	pages := writeChunkRows / 100
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page > pages {
			fmt.Fprint(w, `{"Invoices":[]}`)
			return
		}
		fmt.Fprint(w, invoicePage(fmt.Sprintf("inv-bound-%d", page), 100, base))
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	require.NoError(t, r.Run(ctx, tenant, EntityInvoices, monthWindow()))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.Equal(t, "idle", got.Status, "整倍數批次收尾後 status 應為 idle")
	require.Nil(t, got.CursorTime, "month 模式不推進 cursor")
}

// TestRunSingleUsesSingleGetEndpoint 驗證 RunSingle 以 /{Entity}/{id} 端點抓取，
// 且回應格式與 list 相同（包在 array 裡）可正確解析。
func TestRunSingleUsesSingleGetEndpoint(t *testing.T) {
	got := make(chan string, 1)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.URL.Path
		// Xero single get 回應格式與 list 相同，包在 array 裡
		fmt.Fprint(w, `{"CreditNotes":[{"CreditNoteID":"cn-123","Type":"ACCRECCREDIT","Status":"AUTHORISED"}]}`)
	})
	err := r.RunSingle(context.Background(), "t1", EntityCreditNotes, "cn-123")
	require.NoError(t, err)
	require.Equal(t, "/CreditNotes/cn-123", <-got, "應使用 single get 端點")
}

// TestRunSingleRejectsUnsupported 驗證不支援 single get 的實體（如 Contacts）會回錯。
func TestRunSingleRejectsUnsupported(t *testing.T) {
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		t.Fatal("不應發出請求")
	})
	err := r.RunSingle(context.Background(), "t1", EntityContacts, "c-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "不支援 single get")
}

// TestRunSingleSkipsEmptyID 驗證空白 ID 直接略過，不發請求。
func TestRunSingleSkipsEmptyID(t *testing.T) {
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		t.Fatal("空白 ID 不應發出請求")
	})
	require.NoError(t, r.RunSingle(context.Background(), "t1", EntityPayments, "  "))
	require.NoError(t, r.RunSingle(context.Background(), "t1", EntityPayments, ""))
}

// TestSupportsSingleGetCoversExpectedEntities 驗證 single get 支援度矩陣正確。
func TestSupportsSingleGetCoversExpectedEntities(t *testing.T) {
	require.True(t, SupportsSingleGet(EntityCreditNotes))
	require.True(t, SupportsSingleGet(EntityPayments))
	require.True(t, SupportsSingleGet(EntityAccounts))
	require.True(t, SupportsSingleGet(EntityInvoices))
	require.False(t, SupportsSingleGet(EntityContacts), "Contacts 支援 batch IDs，不需要 single get")
}

// TestRunMarksRunningThenIdle 驗證成功流程：先標記 running，最終 status='idle'。
func TestRunMarksRunningThenIdle(t *testing.T) {
	ctx := context.Background()
	const tenant = "t-status-ok"
	r, st := newDBRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		// 回傳一筆資料，確保 ApplyBatch 被呼叫、status 更新為 idle
		fmt.Fprint(w, `{"Invoices":[{"InvoiceID":"inv-ok-1","Total":10.0000}]}`)
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	require.NoError(t, r.Run(ctx, tenant, EntityInvoices, Window{}))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.Equal(t, "idle", got.Status, "成功後 status 應為 idle")
	require.Nil(t, got.LastError)
}

// TestRunMarksFailedOnError 驗證 mock 400 錯誤後 status='failed'，last_error 非空，cursor 不變。
func TestRunMarksFailedOnError(t *testing.T) {
	ctx := context.Background()
	const tenant = "t-status-fail"
	cursor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	r, st := newDBRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	// 先寫入 cursor 水位（sync_state 列由 MarkSyncRunning 建立，模擬正式流程）
	require.NoError(t, st.MarkSyncRunning(ctx, tenant, string(EntityInvoices)))
	require.NoError(t, st.ApplyBatch(ctx, store.Batch{
		TenantID: tenant, Entity: string(EntityInvoices), Cursor: &cursor,
	}))
	require.Error(t, r.Run(ctx, tenant, EntityInvoices, Window{Cursor: &cursor}))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.Equal(t, "failed", got.Status, "失敗後 status 應為 failed")
	require.NotNil(t, got.LastError, "失敗後 last_error 應非空")
	require.NotNil(t, got.CursorTime)
	require.True(t, got.CursorTime.Equal(cursor), "失敗不得推進 cursor")
}

// TestChunkSaveIntermediateFlushUpdatesCursor 驗證中間 flush 時 cursor 正確更新（-1 秒策略）。
// 模擬 chunk save 中途失敗：前 5 頁成功觸發中間 flush，第 7 頁失敗。
// 確認 cursor 已更新到最後一個成功的 chunk（maxAt - 1 秒），status 是 'failed'。
func TestChunkSaveIntermediateFlushUpdatesCursor(t *testing.T) {
	ctx := context.Background()
	const tenant = "t5chunk-mid-cursor"
	old := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	r, st := newDBRunner(t, func(w http.ResponseWriter, req *http.Request) {
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page > 6 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, invoicePage(fmt.Sprintf("inv-mid-%d", page), 100, base.Add(time.Duration(page)*time.Minute)))
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	// 帶 cursor 的中間 flush 前，sync_state 列必須已存在（正式流程由 Runner.Run 建立）。
	require.NoError(t, st.MarkSyncRunning(ctx, tenant, string(EntityInvoices)))
	require.NoError(t, st.ApplyBatch(ctx, store.Batch{
		TenantID: tenant, Entity: string(EntityInvoices), Cursor: &old,
	}))
	require.Error(t, r.Run(ctx, tenant, EntityInvoices, Window{Cursor: &old}))
	// 中間 flush 已更新 cursor 到 maxAt - 1 秒（前 5 頁的 maxAt = base + 5min）
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.NotNil(t, got.CursorTime)
	expectedCursor := base.Add(5 * time.Minute).Add(-time.Second)
	require.True(t, got.CursorTime.Equal(expectedCursor), "中間 flush 應更新 cursor 到 maxAt - 1 秒")
	require.Equal(t, "failed", got.Status, "最終 flush 失敗時 status 應為 failed")
}

// TestEmptyDataUpdatesStatusToIdle 驗證空資料時 status 正確更新為 'idle'，last_run_at 有更新。
func TestEmptyDataUpdatesStatusToIdle(t *testing.T) {
	ctx := context.Background()
	const tenant = "t5empty-idle"
	r, st := newDBRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"Invoices":[]}`)
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	before := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, r.Run(ctx, tenant, EntityInvoices, Window{}))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.Equal(t, "idle", got.Status, "空資料時 status 應為 idle")
	require.NotNil(t, got.LastRunAt, "空資料時 last_run_at 應有更新")
	require.True(t, got.LastRunAt.After(before), "last_run_at 應在測試開始之後")
}

// TestFinalFlushCursorMinusOneSecond 驗證最終 flush 的 cursor 正確減 1 秒。
// 模擬正常同步完成，確認 cursor 是 maxAt - 1 秒（-1 秒策略）。
func TestFinalFlushCursorMinusOneSecond(t *testing.T) {
	ctx := context.Background()
	const tenant = "t5final-cursor-1s"
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	maxTime := base.Add(10 * time.Minute)
	r, st := newDBRunner(t, func(w http.ResponseWriter, _ *http.Request) {
		// 回傳一筆資料，UpdatedDateUTC 為 maxTime
		fmt.Fprint(w, invoicePage("inv-final", 1, maxTime))
	})
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	require.NoError(t, r.Run(ctx, tenant, EntityInvoices, Window{}))
	got, err := st.GetSyncState(ctx, tenant, string(EntityInvoices))
	require.NoError(t, err)
	require.NotNil(t, got.CursorTime)
	expectedCursor := maxTime.Add(-time.Second)
	require.True(t, got.CursorTime.Equal(expectedCursor), "最終 cursor 應為 maxAt - 1 秒")
}

// seedBatchInvoices 種入 inv-a（PAID）與 inv-b（AUTHORISED），供批次 upsert 鑑別。
func seedBatchInvoices(t *testing.T, st *store.Store, tenant string) {
	t.Helper()
	paid, authorised := "PAID", "AUTHORISED"
	rows := []struct {
		id     string
		status *string
	}{{"inv-a", &paid}, {"inv-b", &authorised}}
	require.NoError(t, st.WithTx(context.Background(), func(tx *sql.Tx) error {
		for _, r := range rows {
			if err := st.UpsertInvoice(context.Background(), tx, store.Invoice{
				TenantID: tenant, InvoiceID: r.id, Status: r.status, SyncedAt: time.Now().UTC(),
			}); err != nil {
				return err
			}
		}
		return nil
	}))
}

// newBatchInvoiceRunner 建立 mock client：/Invoices 只回 inv-a（AUTHORISED），其他路徑回 404。
func newBatchInvoiceRunner(t *testing.T, st *store.Store) *Runner {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/Invoices" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"Invoices":[{"InvoiceID":"inv-a","Status":"AUTHORISED"}]}`)
	}))
	t.Cleanup(srv.Close)
	c, err := xero.NewClientWithTokenSource(srv.URL, func(context.Context, string) (string, error) {
		return "tok", nil
	})
	require.NoError(t, err)
	return NewRunner(c, st)
}

// TestRunBatchMissingIDMarksDeleted 驗證缺少的 invoice 走 single GET 後標記 DELETED，
// 有回傳的 inv-a 由 PAID upsert 成 AUTHORISED。
func TestRunBatchMissingIDMarksDeleted(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("未設定 TEST_MYSQL_DSN")
	}
	tests.LockTestDatabase(t, dsn)
	ctx := context.Background()
	db, err := store.OpenMigrated(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	st := store.NewStore(db)
	tenant := "t13batch-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() { require.NoError(t, st.DeleteTenant(ctx, tenant)) })
	seedBatchInvoices(t, st, tenant)
	require.NoError(t, newBatchInvoiceRunner(t, st).RunBatch(ctx, tenant, EntityInvoices, []string{"inv-a", "inv-b"}))

	var kept, deleted string
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT status FROM xero_invoices WHERE tenant_id = ? AND invoice_id = ?", tenant, "inv-a").Scan(&kept))
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT status FROM xero_invoices WHERE tenant_id = ? AND invoice_id = ?", tenant, "inv-b").Scan(&deleted))
	require.Equal(t, "AUTHORISED", kept)
	require.Equal(t, "DELETED", deleted)
}

// TestRequestQueryFilters 驗證 buildRequest／extraQueries 的狀態與歸檔過濾參數。
func TestRequestQueryFilters(t *testing.T) {
	q, _ := buildRequest(entitySpecs[EntityInvoices], Window{})
	require.Equal(t, "AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED", q.Get("Statuses"))
	require.NotContains(t, q.Get("Statuses"), "DRAFT")

	cq, _ := buildRequest(entitySpecs[EntityContacts], Window{})
	require.Equal(t, "true", cq.Get("includeArchived"))

	extra := extraQueries(EntityCreditNotes, entitySpecs[EntityCreditNotes], Window{})
	require.Len(t, extra, 2)
	require.Equal(t, `Status=="VOIDED"`, extra[0].Get("where"))
	require.Equal(t, `Status=="DELETED"`, extra[1].Get("where"))
}

// TestRunBatchSendsInvoiceStatuses 驗證批量 IDs 查詢同樣帶 Statuses。
func TestRunBatchSendsInvoiceStatuses(t *testing.T) {
	got := make(chan string, 1)
	r := newRunner(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.URL.Query().Get("Statuses")
		fmt.Fprint(w, `{"Invoices":[{"InvoiceID":"inv-a"}]}`)
	})
	require.NoError(t, r.RunBatch(context.Background(), "t1", EntityInvoices, []string{"inv-a"}))
	require.Equal(t, "AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED", <-got)
}
