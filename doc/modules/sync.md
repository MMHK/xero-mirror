# 同步核心（pkg/sync）

> 本文件說明 `pkg/sync` 的實作契約，對應 `doc/spec.md` §3（資料流）與 §9（指令／cron 語意）。端點能力以 spec §5 為準，本文件不重抄能力矩陣。

**建立日期**: 2026-11-17 ｜ **狀態**: ✅ 已實作（任務 8、9、9b、9c、10–12、13、cursor chunk save 優化）

## 1. 職責與邊界

`pkg/sync` 是唯一的同步核心：cursor 增量、月度回補、webhook 批次三種觸發都走同一條 fetch → upsert 路徑（`AGENTS.md` §1.3）。

- 不碰 SQL：所有讀寫經 `pkg/store`，SQL 只存在 `pkg/store`。
- 不建 client：`*xero.Client` 與 `*store.Store` 由外部注入（`NewRunner`）。
- 不決定流程以外的政策：tenant 清單來自 `store.ListTenants`，實體順序來自 `Entities()`。
- handler 與 `commands.go` 只做接線，不得另寫抓取或寫入邏輯。

## 2. 型別與對外 API

```go
type Entity string   // 值同時寫入 sync_state.entity
type Window struct { // Cursor 與 MonthStart/MonthEnd 互斥；月度兩端必須成對
    Cursor     *time.Time
    MonthStart *time.Time
    MonthEnd   *time.Time
}
type Runner struct { client *xero.Client; store *store.Store }
```

| API | 用途 | 是否推進 cursor |
|-----|------|-----------------|
| `Run(ctx, tenantID, entity, Window)` | 單一實體同步；Window 決定查詢範圍 | 僅 `Cursor` 模式；多查詢實體只在 final flush |
| `RunBatch(ctx, tenantID, entity, ids)` | webhook 批量 IDs（去重保序、每批 30）；Invoices 缺 ID 逐筆補抓 | ❌ |
| `RunSingle(ctx, tenantID, entity, id)` | single get 單筆；404（invoices／credit notes／payments）→ `MarkDeleted` | ❌ |
| `RunIncremental(ctx, tenantID, entity)` | 讀 `sync_state.cursor_time` 後呼叫 `Run` | 依 `Run` |
| `RunTenant(ctx, tenantID)` | 單一 tenant × `Entities()` 增量 | 依 `RunIncremental` |
| `RunAllIncremental(ctx)` | 全部 active tenant 增量（`sync`／cron） | 依 `RunTenant` |
| `RunAllMonth(ctx, start, end)` | 全部 active tenant 指定月度視窗 | ❌ |
| `RunEntityIncremental(ctx, entity)` | 全部 active tenant × 單一實體增量（`sync --entity`） | 依 `RunIncremental` |
| `RunEntityMonth(ctx, start, end, entity)` | 全部 active tenant × 單一實體月度視窗（`sync --month --entity`） | ❌ |
| `ParseEntity(raw)` | 大小寫不敏感解析 entity 名稱（含單數別名） | — |
| `Entities()` | 固定順序：Invoices、CreditNotes、Payments、Contacts、Accounts | — |
| `SupportsBatchIDs(e)` | 端點是否支援 `?IDs=`（供 SyncJobQueue 判斷） | — |
| `SupportsSingleGet(e)` | 端點是否支援 `/{Entity}/{id}` single get（供 fallback／分流判斷） | — |

`RunIncremental` 讀不到 `sync_state`（`sql.ErrNoRows`）時視為首跑，`Cursor = nil` 走全量；其他讀取錯誤直接回錯，不會誤判成首跑。

## 3. 資料流

```
Runner.Run
  ├─ 驗證：未知實體／視窗不合法 → 直接回錯
  ├─ buildRequest：依 entitySpecs 決定 If-Modified-Since、where、order、Statuses／includeArchived
  ├─ extraQueries：credit notes 追加 VOIDED／DELETED 兩支 where 查詢
  ├─ xero.Client.GetPages（分頁端點）或 Get（Accounts），逐支查詢共用同一個 pageApplier
  ├─ decodePage → pageApplier.handle：逐頁累積，達 writeChunkRows（500）即 flush
  └─ mapped > 0 → 最後一次 flush 帶 cursor（-1 秒）；五表 upsert + sync_state（同交易）
```

- **多查詢實體（credit notes）**：一次 `Run` 依序跑主查詢、`where=Status=="VOIDED"`、`where=Status=="DELETED"`，三支共用同一個 `pageApplier`；`multiQuery = len(queries) > 1`。多查詢時**中途 flush 不帶 cursor**（後續查詢可能回傳較舊的列），只有 final flush 推進一次。月度視窗時兩支追加查詢以 `&&` 併入 `Date` 區間條件。
- **DRAFT 過濾**：`mapping` 丟棄 `status = DRAFT` 的 invoice／credit note；`n`（分頁終止判斷）與 `total` 用**原始回應筆數**，`mapped` 才是實際寫入列數。
- **分頁排序**：分頁端點（Contacts、Invoices、CreditNotes、Payments）請求時明確帶 `order=UpdatedDateUTC`，確保資料按時間排序，chunk save 安全。Accounts 不分頁，不需要排序。
- **分塊寫入**：`writeChunkRows = 500`，每頁累積後達門檻即 `flush(cursor, false)`（中間 flush）；以 `ApplyBatch` 單一交易寫入並清空待寫 slice；flush 失敗立即回錯且不清空（該批回滾）。
- **中間 flush 的 cursor 更新**：單查詢實體的中間 flush 帶 cursor（`maxAt - 1 秒`），`ApplyBatch` 只更新 `cursor_time`，不更新 `status` 和 `last_run_at`（避免提前把 status 設為 idle）；多查詢實體（credit notes）中間 flush 一律不帶 cursor。
- **最終 flush**：`mapped > 0` 時執行最終 flush（`isFinal=true`），帶 cursor（`maxAt - 1 秒`，僅 `trackCursor` 時），`ApplyBatch` 更新 `cursor_time`、`last_run_at`、`status = 'idle'`。
- **-1 秒策略**：cursor 儲存時減 1 秒（`cursor.Add(-time.Second)`），下次增量從 `cursor - 1s` 開始抓取。可能會重複抓取部分資料，但冪等 upsert 會處理。這樣做是為了避免因為時間精度差異（HTTP header 精度到秒，Xero `UpdatedDateUTC` 精度到毫秒）而漏資料。
- **空資料處理**：整輪沒有任何可寫入列（`mapped == 0`，例如回應為空或整頁都是 DRAFT）時不呼叫 `ApplyBatch`，但會呼叫 `UpsertSyncStateWithoutTx` 更新 `status = 'idle'` 和 `last_run_at`，避免 status 永遠停留在 `'running'`。
- 中途失敗時，先前已 flush 的 chunk 留在 DB（短期部分更新可見）；單查詢實體的 cursor 已更新到最後一個成功的 chunk，多查詢實體（credit notes）則完全未推進。`ON DUPLICATE KEY UPDATE` 冪等，重跑不會產生重複列。
- `RunBatch` 先 `dedupIDs`（丟空字串、保首次出現順序），再以 `maxBatchIDs = 30` 分批；每批同樣分塊 flush，結束時再 flush 一次但不帶 cursor（不推進水位）。回應中缺少請求 ID 時，Invoices 逐筆 `RunSingle` 補抓（404 → `MarkDeleted`，其他錯誤讓整批失敗），Contacts 只記 Warn。

## 4. cursor 規則

| 觸發 | Window | `trackCursor` | 水位行為 |
|------|--------|---------------|----------|
| `sync`（無 `--month`）／cron | `Cursor`（`nil` = 首跑全量） | true | `Batch.Cursor` = 本批最大 `xero_updated_at` - 1 秒；多查詢實體只在 final flush 帶入 |
| `sync --month` | `MonthStart`／`MonthEnd`（UTC 半開） | false | `Batch.Cursor` 保持 `nil` |
| webhook batch／single | 批量 IDs／single get | false | `Batch.Cursor` 保持 `nil` |

`trackCursor` 在 `Run` 內以 `w.MonthStart == nil` 決定，`RunBatch` 固定 `false`。`nil` 水位由 `pkg/store/queries.go` 的 `upsertSyncStateSQL` 保護，語意是「不動」而非「清空」：

```sql
cursor_time = IF(
    VALUES(cursor_time) IS NULL,
    cursor_time,
    GREATEST(VALUES(cursor_time), IFNULL(cursor_time, VALUES(cursor_time)))
)
```

- 月度與 batch 送 `cursor_time = NULL` → 保留原水位；`last_run_at`／`status` 仍會更新。
- `Cursor` 模式送實際水位 → 只前進不後退；較舊的值或整批 `xero_updated_at` 皆為 `nil` 時也不推進。
- **-1 秒策略**：cursor 儲存時減 1 秒（`maxAt.Add(-time.Second)`），避免漏資料。重複抓取可接受，冪等 upsert 會處理。
- **排序保證**：分頁端點自動加入 `order=UpdatedDateUTC`，確保 chunk save 時 cursor 推進是有序的。

### 4.1 Chunk Save 與 Cursor 更新

分頁端點（Contacts、Invoices、CreditNotes、Payments）支援 chunk save：

- **中間 flush**（達 `writeChunkRows = 500`）：`IsFinalFlush = false`
  - 單查詢實體：帶 cursor（`maxAt - 1s`，cursor 模式；month／batch 不帶），只更新 `cursor_time`，不更新 `status`／`last_run_at`（`UpdateCursor`）
  - 多查詢實體（credit notes）：**不帶 cursor**（`nil`），只寫資料，水位留到 final flush
- **最終 flush**（`mapped > 0` 且 `pending() > 0` 時）：帶 cursor（`maxAt - 1s`），`IsFinalFlush = true`
  - 更新 `cursor_time`、`last_run_at`、`status = 'idle'`
  - 由 `UpsertSyncState` 方法處理（同交易內）
- **收尾 flush 空批次**（`mapped > 0` 但 `pending() == 0`）：資料量剛好為 `writeChunkRows` 整數倍，最後一頁已在中途 flush 寫完
  - 不呼叫 `ApplyBatch`（空批次會被略過），改由 `UpsertSyncStateWithoutTx` 更新 `status = 'idle'` 與 `last_run_at`
- **空資料**（`mapped == 0`）：不呼叫 `ApplyBatch`
  - 由 `UpsertSyncStateWithoutTx` 更新 `status = 'idle'` 和 `last_run_at`
  - cursor 也會更新（`maxAt - 1s`，如果有的話）

**Accounts 端點**不分頁（`paginated = false`），每次全量 sync，不需要 chunk save。

### 4.2 狀態轉換時機

`sync_state.status` 遵循 `idle → running → idle/failed` 狀態機：

| 時機 | 方法 | status | last_error | cursor_time | last_run_at |
|------|------|--------|------------|-------------|-------------|
| `Run`／`RunBatch` 開始前 | `MarkSyncRunning` | `running` | `NULL` | 不變 | 不變 |
| 中間 flush 成功 | `UpdateCursor`（交易內） | 不變 | 不變 | 推進（`maxAt - 1s`；多查詢實體不推進） | 不變 |
| 最終 flush 成功 | `UpsertSyncState`（交易內） | `idle` | `NULL` | 推進（`maxAt - 1s`） | 更新為當前時間 |
| 空資料成功 | `UpsertSyncStateWithoutTx` | `idle` | `NULL` | 推進（`maxAt - 1s`，如果有） | 更新為當前時間 |
| `Run`／`RunBatch` 失敗（defer） | `MarkSyncFailed` | `failed` | 錯誤訊息 | 不變 | 更新為當前時間 |

- `MarkSyncRunning` 與 `MarkSyncFailed` 用 `s.db.ExecContext`，不用交易（失敗時資料交易已回滾，無法用交易）。
- `MarkSyncFailed` 會更新 `last_run_at`，確保從 `sync_state` 可以看出最近一次嘗試同步的時間（即使失敗）；失敗路徑的 `last_run_at` 以 `UTC_TIMESTAMP(6)` 寫入，與應用端 UTC 同一時鐘域。
- `r.store == nil` 時跳過狀態轉換（維持無 DB 的單元測試行為）。
- `defer MarkSyncFailed` 確保所有 return path 都會標記 failed；忽略 `MarkSyncFailed` 自身的錯誤，避免掩蓋原始錯誤。

## 5. 失敗語意

| 層級 | 行為 |
|------|------|
| 單頁 fetch／解析失敗 | `Run` 回錯；先前已 flush 的 chunk 留在 DB；單查詢實體 cursor 已更新到最後一個成功的 chunk（`maxAt - 1s`），多查詢實體（credit notes）完全不推進，status 為 `failed`（重跑冪等覆蓋） |
| `ApplyBatch` 失敗 | 該 chunk 整批回滾，先前已 flush 的資料保留，cursor 已更新到前一個成功的 chunk，回錯 |
| `RunSingle` 非 404 失敗 | 回錯；404 對 invoices／credit notes／payments 改 `MarkDeleted` 並回 `nil` |
| `RunTenant` 單一實體失敗 | `slog.Warn` 後續跑下一個實體 |
| `RunTenant` 五個實體全失敗 | 回錯（`tenant ... 全部 5 個實體同步皆失敗`） |
| `RunAllIncremental` 單一 tenant 失敗 | `slog.Warn` 後續跑下一個 tenant |
| `RunAllMonth` 任一實體失敗 | 記該 tenant 失敗，續跑其餘 entity／tenant |
| `RunEntityIncremental`／`RunEntityMonth` 未知實體 | 讀 tenant 清單前直接回錯 |
| `ListTenants` 失敗 | 直接回錯，不跑任何 tenant |

`RunAllIncremental` 與 `RunAllMonth` 都以 tenant 為失敗計數單位，最後回 `同步失敗 N 個 tenant`；全成功回 `nil`。非致命錯誤一律 `slog.Warn` + 降級續跑，單一 entity／tenant 失敗不得讓整輪崩潰。

呼叫端處理：

- `sync` subcommand（`runSync`）原樣回傳錯誤，`main.go` 記錄後以 exit 1 結束。
- cron（`runCronSync`）只 `slog.Warn("cron sync not all successful")`，不中斷排程。
- `SyncJobQueue` 對 `RunBatch`／`RunSingle` 失敗只記 Warn 並把 job 移到 `failed_sync_jobs`，事件已在 `sync_jobs`／`webhook_events`，交由 cron 增量收斂。

## 6. tenant 清單

`RunAllIncremental`／`RunAllMonth` 都先呼叫 `store.ListTenants`：

```sql
SELECT ... FROM xero_tenants WHERE auth_status = 'active' ORDER BY tenant_id
```

- 只列 `active`；`auth_required` 的 tenant（refresh 回 `invalid_grant`）需重新 `auth` 才會回到排程（spec §6）。
- 空清單回空 slice，不算錯誤（`tenants=0, failed=0`）。
- 計畫文件早期稱 `LoadTenants`，實作名稱為 `store.ListTenants`。

## 7. 端點能力

分頁、增量、月度篩選、批量 IDs 的正式能力矩陣見 `doc/spec.md` §5，本文件不重抄。程式端唯一來源是 `pkg/sync/sync.go` 的 `entitySpecs`：

- `supportsSince`：對 Invoices、CreditNotes、Payments、Contacts 開啟；Accounts 即使帶 `Cursor`，`buildRequest` 也不會加 `If-Modified-Since`，退化為全量 fetch + 冪等 upsert。
- `monthFilter`：**五個實體全部開啟**；`monthFilterField` 決定欄位——Invoices／CreditNotes／Payments 用 `Date`，Contacts／Accounts 用 `UpdatedDateUTC`。組法為 `{field}>=DateTime(...)&&{field}<DateTime(...)`（UTC 半開）。
- `statuses`：只有 Invoices 設定（`AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED`），列表與 `?IDs=` 查詢都套用；`DRAFT` 由 mapping 再過濾。
- `includeArchived`：只有 Contacts 開啟，列表與 `?IDs=` 查詢都帶 `includeArchived=true`。
- `extraQueries`：只有 CreditNotes，每次 `Run` 追加 `where=Status=="VOIDED"` 與 `where=Status=="DELETED"`。
- `supportsBatchIDs`：只對 Invoices、Contacts 開啟，並以 `SupportsBatchIDs` 對外匯出。
- `singlePath`：Invoices／CreditNotes／Payments／Accounts 有單筆端點；Contacts 沒有，`RunSingle` 對它回不支援。
- `paginated`：只對 Accounts 關閉（單次回傳全部）。

未開啟的能力一律關閉，不得假設可用；核對結果先回寫 spec §5，再改 `entitySpecs`。

## 8. 觸發來源

| 觸發 | 入口 | 實際呼叫 |
|------|------|----------|
| `sync`（無 `--month`） | `commands.go` `runSync` → `runSyncMode` | `RunAllIncremental` |
| `sync --month YYYY-MM` | `runSync` → `syncWindow` 組 UTC 半開區間 | `RunAllMonth` |
| `sync --entity NAME` | `runSync` → `parseSyncEntity` → `runSyncMode` | `RunEntityIncremental`／`RunEntityMonth` |
| cron | `commands.go` `runCronSync` | `RunAllIncremental` |
| `POST /webhook` | `pkg/handler` `WebhookHandler` → `SyncJobQueue`（`sync_jobs` → 背景 poll） | `RunBatch`（Invoices／Contacts）、`RunSingle`（其餘實體）、`MarkStatus`（`webhook:status:*`，不呼叫 Xero） |

## 9. 指令與測試入口

```bash
go run . sync                            # 依 cursor 增量（全部 active tenant）
go run . sync --month 2026-05            # 月度回補（不推進 cursor）
go run . sync --entity payments          # 只同步指定實體
go run . serve                           # cron 增量 + webhook

go test ./pkg/sync                       # 本模組全部測試
go test ./pkg/sync -run TestRunBatch -v  # 單一主題
```

需要 DB 的案例（cursor 不倒退、月度不推進、fetch 失敗保留水位）走測試 MySQL：

```bash
docker compose -f docker-compose.test.yml up -d
TEST_MYSQL_DSN="root:root@tcp(127.0.0.1:13315)/xero_mirror_test?parseTime=true&loc=UTC" \
  go test ./pkg/sync -count=1
```

未設 `TEST_MYSQL_DSN` 時 DB 案例一律 `t.Skip()`，`go test ./...` 不會因為沒有 MySQL 而紅；Xero 呼叫全部以 `httptest.Server` mock，不需真實憑證。

## 10. 已知限制

- **mirror 不刪列**：`DELETED` / `VOIDED` / `ARCHIVED` 都是 tombstone，同步只更新 `status`，不 `DELETE` 本地列；`DRAFT` 永不寫入（mapping 過濾）。查詢端（Laravel）必須自行排除 `VOIDED` 與 `DELETED`，契約見 `doc/spec.md` §4.3。
- **多查詢實體的中途 flush 不推進 cursor**：credit notes 三支查詢共用累積器，避免後續查詢回傳較舊的列被跳過；代價是單次 `Run` 的記憶體與交易尾段較大。
- **Invoices 缺 ID 補抓**：`IDs` + `Statuses` 組合無官方明文範例，`RunBatch` 對未回傳的 ID 逐筆 `RunSingle`（404 → `DELETED`）；Contacts 沒有 single get，缺 ID 只記 Warn。
- **credit notes 補查屬 best-effort**：`where=Status=="VOIDED"`／`"DELETED"` 在 cursor 模式同樣帶 `If-Modified-Since`，若作廢／刪除未更新 `UpdatedDateUTC` 就會漏抓；主路徑是 webhook `data.Status`，首跑與月度回補不受此限。
- **`RunBatch` 以 `mapped > 0` 判斷 final flush**；`mapped == 0`（全部被 mapping 濾掉）時會以 `UpsertSyncStateWithoutTx` 收 `idle`，不推進 cursor。
- **job revive 競態（任務 12a，已修正 2026-12-02）**：`sync_jobs.enqueued_at` 由 DB `UTC_TIMESTAMP(6)` 產生、upsert 復活時刷新；`finishJob`／`markJobFailed` 以 `(id, enqueued_at)` compare-and-delete，處理期間被復活或已被其他 worker 刪除時保留 pending、不寫 `failed_sync_jobs`，下一輪重做（同步冪等）；`processed_at` 上界改用 `enqueued_at`。
- 分塊寫入：每累積 500 列就 `flush` 一次，記憶體上限約 600 列（未達門檻的尾段）＋單頁 JSON；交易時間短，不會因資料量大而拉長。
- 中途失敗時先前已 flush 的 chunk 會留在 DB（可能見到部分新資料）；單查詢實體的 cursor 已更新到最後一個成功的 chunk（`maxAt - 1s`），多查詢實體則未推進；下次重跑從該 cursor 繼續，靠 `ON DUPLICATE KEY UPDATE` 冪等覆蓋重複抓取的資料。
- -1 秒策略可能導致重複抓取部分資料（最多 1 秒內的資料），但冪等 upsert 會處理，不會產生重複列。
- 月度視窗對不支援日期篩選的實體退化為全量（本版五個實體都已開啟月度過濾，僅 Accounts 的 cursor 增量恆為全量）。
- `RunBatch` 只支援 Invoices／Contacts；其他實體回 `端點不支援批量 IDs`，正常流程由 `SyncJobQueue` 依 `SupportsBatchIDs` 先分流到 `RunSingle`。
- `RunTenant` 部分成功時回 `nil`（錯誤已記 log），呼叫端無法從回傳值區分「全成功」與「部分失敗」；需要精確結果時以 log 的 `failed` 欄位為準。
