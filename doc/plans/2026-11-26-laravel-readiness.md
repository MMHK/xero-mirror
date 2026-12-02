# Laravel 讀取契約就緒（mirror 補強）

> **⚠️ AI 生成聲明**：本文件由 AI 輔助生成，僅供參考。所有內容必須經過**人類 Review + 確認**後才能進入實施階段。未經確認前，不得開始任何開發工作。

**建立日期**: 2026-11-26
**修訂日期**: 2026-12-01
**狀態**: 🟢 實作完成（待部署；任務 15 為部署時手動步驟）
**優先級**: High

---

## 背景與目標

Laravel 專案（`motors-laravel-9.x`）提出把 Xero 唯讀查詢改讀 `xero_mirror` DB。經逐項核對本 repo 現況與 `doc/from-client/2026-11-26-laravel-xero-service-db-query-analysis.md`，確認方向可行，但 mirror 目前有 4 類缺口會讓 Laravel 讀到錯誤或不足的資料：

1. **沒有任何查詢索引**：五張實體表只有 PRIMARY KEY，`type + number LIKE` 會變成 tenant 全表掃。
2. **缺少 Laravel 查詢所需欄位**：`reference`、`line_items`、`amount_paid`、`amount_credited`、`account_number`、`description`、payments 的 `invoice_id`。
3. **狀態收斂不完整**：Xero 預設列表排除 `DELETED` / `VOIDED`，cron 增量永遠看不到作廢單；Xero webhook 也**沒有 DELETE event**（只有 CREATE / UPDATE），刪除與作廢不能靠事件類型判斷。
4. **`webhook_events.processed_at` 從未寫入**：status API 的 pending/processed 統計永久失真，無法判斷事件是否被消化。

**目標**：補齊上述四項，讓 Laravel 能以唯讀 DB 連線安全查詢 `xero_*` 表；不新增 entity、不做全量對帳、不改 Laravel repo。

### 已確認的前提（來自使用者）

- **草稿（DRAFT）不需要**：invoices / credit notes 的同步查詢排除 `DRAFT`，mirror 不再保存草稿；「刪除草稿」的幽靈列問題連帶消失。
- **保留 SUBMITTED**：invoices 同步狀態為 `AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED`。
- `items` 只要「有資料」即可：不加 `xero_items` entity、不訂閱 Items webhook；item 資訊隨 line items 進來。
- **`is_supplier` 不做**：Xero 明文說明 `IsSupplier` 變更不觸發 `If-Modified-Since`；`ReferrerReport` 的供應商判斷由 Laravel 直接走 Xero API。
- 刪除語意以 Xero 原生狀態為準，不新增自創狀態；`DELETED` / `VOIDED` / `ARCHIVED` 不可混用。
- 不做每日 full sweep；VOIDED 以「併入主 sync 查詢 + 增量」處理（只有 9a 結果為「時間戳不變」時才啟用退路）。
- 寫入（`save` / `void` / payment）仍留在 Laravel 走 Xero API，mirror 不提供寫入。

---

## 範圍

### In scope

- 五張實體表的查詢索引。
- schema 欄位擴充 + DTO / mapping / upsert 落地（不含 `is_supplier`）。
- `line_items` JSON 落地（invoices、credit_notes），並保證「回應未帶此欄位時不覆寫」。
- 同步查詢調整：invoices 補 `VOIDED`、排除 `DRAFT`；credit notes 補 `VOIDED`、排除 `DRAFT`；contacts 補 `includeArchived`。
- Webhook `data.Status` 解析：credit note / payment 直接依事件更新狀態，不重抓。
- single get 404 → `MarkDeleted` 安全網（credit_notes、payments）。
- `webhook_events.processed_at` 補寫。
- `doc/spec.md` 新增「唯讀查詢契約」章節；修正 `doc/modules/sync.md` 的既有 drift。

### Out of scope（本次不做）

- `xero_items` / `xero_purchase_orders` / attachments / history entity。
- `is_supplier` 欄位（Laravel 走 direct API）。
- `getAgentStatementReport`（Aged Payables）口徑重建。
- 每日 full reconcile、全量刪除比對。
- Laravel repo 的 `XeroMirrorRepository`、feature flag、`bccomp` 等改動。
- 對外新增 entity 讀取 API（Laravel 直連 MySQL，使用唯讀帳號）。

---

## 任務列表

| # | 任務 | 狀態 | Sub Agent | 備註 |
|---|------|------|-----------|------|
| 1 | migration `0014_add_read_indexes`：五表查詢索引（一組索引，含 down） | ✅ 完成 | general | 已 review；0014 內含 5 句 ALTER，半套用需人工回復（見 §1） |
| 2 | migration `0015`：`xero_invoices` 補 `reference`、`amount_paid`、`amount_credited`、`line_items`(JSON) | ✅ 完成 | general | 已 review；單句 ALTER，原子性安全 |
| 3 | migration `0016`：`xero_credit_notes` 補 `reference`、`line_items`(JSON) | ✅ 完成 | general | 已 review；單句 ALTER |
| 4 | migration `0017`：`xero_contacts` 補 `account_number` | ✅ 完成 | general | 已 review；`status` 的 DTO tag 有既有 bug，併入任務 7 |
| 5 | migration `0018`：`xero_accounts` 補 `description` | ✅ 完成 | general | 已 review；依 Xero 規格修正為 `varchar(4000)` |
| 6 | migration `0019`：`xero_payments` 補 `invoice_id` 與 `idx_payments_invoice` | ✅ 完成 | general | 已 review；欄位落地待任務 7/8 |
| 7 | DTO 擴充：`pkg/xero/types.go` 補 `LineItems json.RawMessage`、`Invoice/CreditNote.Reference`、`AmountPaid/Credited`、`Contact.AccountNumber`、`Account.Description`、`Payment.Invoice`（nested）；**修正 `Contact` 的 `json:"Status"` → `json:"ContactStatus"`** | ✅ 完成 | general | 已 review；Payment 的 `CreditNote` fallback 併入任務 8 |
| 8 | 落地：`models.go`、`mapping.go`、`queries.go` upsert 模板、`bulk.go` bind 同步補欄位 | ✅ 完成 | general | 已 review；欄位順序四處一致，`line_items` 三種空狀態都不覆寫 |
| 9 | 同步查詢調整（見 §3）：invoices `Statuses` 含 VOIDED/DELETED、排除 DRAFT；credit notes 主查詢＋VOIDED＋DELETED 三支、濾 DRAFT；contacts `includeArchived`；webhook IDs 查詢同步套用 | ✅ 完成 | general | 已 review；多查詢中途不推 cursor，`mapped` 計數修正 status 卡 running |
| 9a | **fallback 驗證（可選）**：void 後 `UpdatedDateUTC` 是否變動 | ⚪ 可選 | — | 只影響 webhook 漏送時 cron 能否補；不影響主流程 |
| 9b | Webhook `data.Status` 解析：credit note / payment 產生 `webhook:status:<STATUS>` 的 reason | ✅ 完成 | general | 已 review；事件類型大小寫正規化、Data 只留 Status |
| 9c | Webhook 批次缺 ID 的 fallback：`RunBatch` 記錄實際回傳的 ID，缺者改用單筆 `GET /Invoices/{id}` 補抓 | ✅ 完成 | general | 已 review；404 → `DELETED`、其他錯誤讓批次失敗；DRAFT 已過濾 |
| 10 | Queue 依 `webhook:status:` reason 直接 `MarkStatus`，不呼叫 Xero | ✅ 完成 | general | 已 review；與 11 合併實作 |
| 11 | `store.MarkStatus`：credit_notes、payments 各一支 UPDATE（只改 `status` / `synced_at`） | ✅ 完成 | general | 已 review；no-op 安全 |
| 11a | `RunSingle` 404 → `MarkDeleted` 並回 `nil`（credit_notes、payments 安全網） | ✅ 完成 | general | 已 review；失敗回錯誤進 `failed_sync_jobs` |
| 12 | `webhook_events.processed_at` 補寫（job done 時依 `received_at <= job.created_at` 標記） | ✅ 完成 | general | 已 review；共用 `finishJob` 涵蓋狀態 job；12a 已將上界改為 `enqueued_at` |
| 12a | 修正 job revive／delete-by-id 競態：`sync_jobs` 加 `enqueued_at`、upsert 更新、finish／fail 改 compare-and-delete | ✅ 完成 | general | 已修正（compare-and-delete），見 `doc/plans/2026-12-02-sync-job-revive-race.md` |
| 13 | 測試 5 案例 | ✅ 完成 | general | 已 review；9 支測試全 PASS 非 SKIP |
| 14 | 文件：`doc/spec.md` 唯讀契約章節 + `doc/modules/sync.md` drift 修正 | ✅ 完成 | general | 已 review；含 `sync-queue.md` drift、空批次收尾說明 |
| 15 | 部署後一次性調校：刪 DRAFT 列 + 完整重同步一次（手動，不入 migration） | ⬜ 待處理 | — | 見 §3.5；舊列的新欄位需完整重抓才會補齊 |
| 16 | **條件式**：每日全量 `Statuses=VOIDED` 補掃（`summaryOnly=true`） | ⚪ 待 9a | — | 僅在需要「webhook 漏送 fallback」且 9a 回報「時間戳不變」時實作 |

### 依賴順序

```
1 →（可並行）
2,3,4,5,6 → 7 → 8 → 9 → 13 → 14 → 15
9 → 9a →（若「不變」→ 16）
9b → 10 → 11 → 13
9 → 11a → 13
9 → 9c → 13
12 → 13
```

每個任務完成後由 `code-reviewer` 對照本計畫審查，通過才標 ✅。

---

## 技術設計

### 1. 索引（migration 0014）

```sql
ALTER TABLE xero_invoices
  ADD INDEX idx_invoices_type_number (tenant_id, type, number),
  ADD INDEX idx_invoices_contact_status (tenant_id, contact_id, type, status),
  ADD INDEX idx_invoices_date (tenant_id, date);

ALTER TABLE xero_credit_notes
  ADD INDEX idx_credit_notes_type_number (tenant_id, type, number),
  ADD INDEX idx_credit_notes_contact_status (tenant_id, contact_id, type, status),
  ADD INDEX idx_credit_notes_date (tenant_id, date);

ALTER TABLE xero_contacts   ADD INDEX idx_contacts_name (tenant_id, name);
ALTER TABLE xero_accounts   ADD INDEX idx_accounts_code (tenant_id, code);
ALTER TABLE xero_payments   ADD INDEX idx_payments_invoice_number (tenant_id, invoice_number);
```

- `xero_payments.invoice_id` 尚不存在（`0019` 才新增），其索引 `idx_payments_invoice (tenant_id, invoice_id)` 併入 `0019`，避免 migration 順序失敗。
- `number` 已是 `varchar(255)`，複合索引約 1404 bytes，未超過 InnoDB 3072 bytes 上限。
- 支撐 `LIKE 'prefix%'`（leftmost prefix）。
- **半套用處置（維運）**：0014 是單一版本、5 句獨立 `ALTER TABLE`；MySQL DDL 會隱式提交，若中途失敗，前面已建的索引會留下但版本不會記錄。重跑前需人工對已落地的索引逐一 `DROP INDEX`（或執行 down 後補刪），再重跑 `sync`／`serve` 觸發 migrate。

### 2. `line_items` 存 JSON

**決策：JSON 欄位**（`line_items JSON NULL`），整欄覆寫。

- invoice / credit note 重抓一定是完整文件，upsert 語意正確。
- Laravel 用 MySQL 8.4 的 `JSON_TABLE` 查詢（見 §6）。

**關鍵防護**：Xero 取多張 invoice 時**可能不帶 LineItems**（官方：「retrieve multiple invoices → no line details」）。若直接映射成 NULL，會把既有資料洗掉。

設計：

- DTO 用 `LineItems json.RawMessage`；由 `lineItemsOrNil` 把「未帶／`null`／`[]`」都轉成 `nil`。
- upsert SQL 對該欄使用：

```sql
line_items = IF(VALUES(line_items) IS NULL, line_items, VALUES(line_items))
```

- 只有 `nil` 才保留原值；三種空狀態都不覆寫 DB（Xero 可能把 null 物件序列化成 `[]`，且有效發票至少有一行）。

> MySQL 8.4 已將 `VALUES()` 標為 deprecated；本專案既有 upsert 全部使用 `VALUES()`，且 `bulkStatement` 依賴模板格式，本次沿用，待日後統一改成 row alias（`AS new`）。

### 3. 狀態收斂（核心變更）

#### 3.1 已查證的事實

| 事實 | 證據 |
|---|---|
| Webhook 只有 `CREATE` / `UPDATE`，**沒有 DELETE** | 官方 OpenAPI `xero-webhooks.yaml`：`eventType` 只有這兩個 |
| Invoice 事件 payload **沒有 `data`** | 同上，`WebhookEvent` 無 `data` |
| Invoice 的狀態變更（含 void）與 line item 變更都會觸發 `INVOICE/UPDATE` | Xero 官方 DevBlog（2017-12-11） |
| Credit note 事件 `data.Status` 含 **DELETED / VOIDED** | 同上，`CreditNoteWebhookEvent.data.Status` 列舉 |
| Payment 事件 `data.Status` 只有 AUTHORISED / **DELETED** | 同上，`PaymentWebhookEvent.data.Status` |
| `GET /Invoices` 取 DELETED / VOIDED 需用 `Statuses`；預設是否排除**無明文**（官方 paging 範例反而出現 VOIDED） | 官方 Invoices API（推論） |
| `IDs` 與 `Statuses` 可併用於同一請求 | 官方範例為 `ContactIDs` + `Statuses`；SDK 簽名兩者並列，但**未明文舉 `IDs` 組合** |
| `Statuses` 查詢會回 LineItems、強制分頁 | 官方 Invoices API |
| CreditNotes **沒有 `Statuses`**，`Status` 是優化 equals 欄位 | 官方 Credit Notes API |
| Contact 歸檔是 `CONTACT/UPDATE`，需 `includeArchived=true` | 官方 Contacts API |
| paging 會回 line items | 官方文件 + xero-node #200 + xero-ruby #9（維護者說明） |

#### 3.2 Invoices：合併成一個查詢

```
GET /Invoices?Statuses=AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED&page=N
Header: If-Modified-Since: <cursor>
```

- 不含 `DRAFT` → 草稿不進 mirror。
- 含 `VOIDED`、`DELETED` → 作廢／刪除（含 `SUBMITTED` 被刪）都能以 tombstone 收斂，不會留下舊狀態的幽靈列。
- 作廢時會收到 `INVOICE/UPDATE` 並重抓；若 webhook 漏送，`UpdatedDateUTC` 有變時增量也會補上。
- 首次跑（cursor 為空）會 backfill 歷史作廢／刪除單。
- 同一個 cursor，沒有 sweep 順序問題。

**Webhook 重抓也要帶同樣的 `Statuses`**：`?IDs=...&Statuses=AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED&page=1`，避免作廢／刪除單因預設過濾而不回傳。

**若批次回應缺少某個事件 ID**：改用單筆 `GET /Invoices/{id}` 再取一次；`404` → 標記 `DELETED`，其他錯誤會讓該批次失敗（job 進 `failed_sync_jobs`，可人工重放）。contacts 沒有 single get，missing 只記 Warn。原因是 `IDs` + `Statuses` 的組合官方沒有明文範例，屬防禦性處理。

#### 3.3 Credit Notes：三支查詢

`/CreditNotes` 沒有 `Statuses`：

1. 主查詢維持預設（會回 `DRAFT`，在映射階段濾掉，不寫入）；
2. 追加 `?where=Status=="VOIDED"`；
3. 追加 `?where=Status=="DELETED"`（涵蓋 `SUBMITTED` 被刪的情況）。

三支都在同一個 `Run` 內、共用起始 cursor，**中途 flush 不推進 cursor**，最後只 flush 一次、只推進一次 cursor（多查詢實體一律延後到 final flush）。

作廢時 webhook 的 `data.Status=VOIDED` 會直接標記（§3.7）；`where` 查詢主要負責首次 backfill 與 webhook 漏送的 fallback。若 credit note void 不更新 `UpdatedDateUTC`，這支 fallback 對「新增的作廢」可能失效；主路徑仍由 webhook 覆蓋，文件會標明此限制。

**實作注意**：分頁終止條件 `n < 100` 必須用**原始回應筆數**，不能用濾掉 DRAFT 後的列數。

#### 3.4 9a：fallback 驗證（可選，不影響主流程）

**待驗**：void 一張 AUTHORISED invoice 後，`UpdatedDateUTC` 有沒有變。

**為什麼只剩這條**：Invoice void **一定會發 `INVOICE/UPDATE`**（官方 DevBlog 明文），主流程靠事件重抓即可，不依賴時間戳。`UpdatedDateUTC` 只在「webhook 漏送／被停用」時，決定 cron 的 `If-Modified-Since` 能不能補上。

**已知證據**：

- 官方 DevBlog：「Approved invoices can only be voided, so again, that's an update」→ 會發事件。
- 官方 Release Notes 只有「contact 合併後，被合併的 archived contact 會更新 `UpdatedDateUTC`」，**不是**一般歸檔的先例。
- 社群（StackOverflow 轉載）說 void 後 `UpdatedDateUTC` 會有最後一次變動；同篇說 void 可能不發 webhook，這一點已被官方 DevBlog 推翻。
- 官方沒有明文保證任何類型的 `UpdatedDateUTC` 在狀態變更時一定更新。

**結果處理**：

| 9a 結果 | 動作 |
|---|---|
| 會變 | 現行機制即可，任務 16 不實作 |
| 不變 | **可選**啟用任務 16（每日 `Statuses=VOIDED&summaryOnly=true` 補掃），作為漏送 fallback |

> 因 Xero webhook 失敗會重試 24 小時、事件保留 31 天，漏送機率低；不需為了 correctness 而強制做這條驗證。

#### 3.5 部署後一次性調校（任務 15，手動）

```sql
DELETE FROM xero_invoices     WHERE status = 'DRAFT';
DELETE FROM xero_credit_notes WHERE status = 'DRAFT';
```

不寫入自動 migration（資料刪除風險），部署時由維運確認後執行；`doc/spec.md` 記錄此步驟。

**完整重同步（必要）**：新增欄位（`amount_paid`、`line_items`、`reference`、`invoice_id`…）只會在下一次抓到該列時才寫入；cursor 增量不會重抓未變動的舊單，所以舊列會停在 `0` / `NULL`。部署後需手動重置一次 cursor 並跑完整同步：

```sql
UPDATE sync_state SET cursor_time = NULL
WHERE entity IN ('INVOICES', 'CREDIT_NOTES', 'PAYMENTS', 'CONTACTS');
```

```bash
go run . sync
```

- 建議離峰執行，會消耗較多每日 API 配額（每 tenant 全量）。
- Accounts 本來就不支援 `If-Modified-Since`，每次都是全量，不需重置。
- 未執行此步驟時，Laravel 會把舊單視為「已付 0」或「無 line items」，屬資料未回填而非程式錯誤。

#### 3.6 Contacts 與 Payments

- **Contacts**：主查詢與 `?IDs=` 都加 `includeArchived=true`。歸檔事件是 `UPDATE`，重抓即可鏡射 `ARCHIVED`。
- **Payments**：事件是 `UPDATE` + `data.Status=DELETED` → **直接用事件狀態標記，不重抓**。

#### 3.7 Webhook `data.Status` 的處理方式

`webhookEvent` 新增：

```go
type webhookEvent struct {
    // ...既有欄位
    Data struct {
        Status string `json:"Status"`
    } `json:"data"`
}
```

`parseTargets` 依類別決定 reason：

> 實作前先以 `strings.ToUpper(eventType)` 正規化：官方文件同時出現 `Update`（invoice / credit note 範例）與 `UPDATE`（OpenAPI）兩種寫法，直接比對會誤判成 `unknown`。

| 類別 | 條件 | reason |
|---|---|---|
| `CREDITNOTE` | `data.Status` ∈ {`DELETED`, `VOIDED`} | `webhook:status:<STATUS>` |
| `PAYMENT` | `data.Status == DELETED` | `webhook:status:DELETED` |
| 其他（含 invoice、一般 update） | — | `webhook:<EventType>`（現狀） |

Queue 分流：

```
reason 以 webhook:status: 開頭 → store.MarkStatus(tenant, entity, xeroID, status)，刪 job
其他                        → RunBatch / RunSingle（現狀）
```

- `MarkStatus` 只做 UPDATE，找不到列就 no-op（例如建立後立刻刪除、mirror 從未收過）。
- 仍照常寫 `webhook_events` 去重。
- `sync_jobs.reason` 是 `varchar(64)`，`webhook:status:VOIDED` 長度足夠，不需 migration。
- 同一 resource 的多個事件在 `sync_jobs` 會被 upsert 成最後一筆 reason；兩種路徑都會收斂，可接受。

#### 3.8 404 安全網

`RunSingle` 收到 404（`xero.IsNotFound`）→ `MarkDeleted` 並回 `nil`。主要覆蓋：

- credit note 在 `where=Status=="VOIDED"` 與事件之外的邊角情況；
- payment 事件遺失、增量才發現已不存在。

### 4. `processed_at` 補寫

```sql
UPDATE webhook_events
SET processed_at = ?
WHERE tenant_id = ? AND entity = ? AND xero_id = ?
  AND processed_at IS NULL AND received_at <= ?
```

- 在 `markJobDone` 的同一交易內呼叫，`upTo = job.EnqueuedAt`。
- `applyStatus` 也走同一個 `finishJob`，狀態 job 的事件同樣會補 `processed_at`。
- 失敗 job 不標記。

**已知限制（任務 12a，已於 2026-12-02 修正）**：`sync_jobs` 的 upsert 會「復活」處理中的同一列並刷新 `enqueued_at`；`finishJob`／`markJobFailed` 改以 `(id, enqueued_at)` compare-and-delete，若處理期間有新事件（欄位已變）或已被其他 worker 刪除，就不刪列、保留 pending 待下一輪重做，避免把處理期間復活的更新一併刪除；`processed_at` 的上界改用 `enqueued_at`。見 `doc/plans/2026-12-02-sync-job-revive-race.md`。

### 5. 欄位對照

| 表 | 新欄位 | Xero DTO 來源 |
|---|---|---|
| `xero_invoices` | `reference varchar(255)` | `Invoice.Reference` |
| | `amount_paid decimal(18,4)` | `Invoice.AmountPaid` |
| | `amount_credited decimal(18,4)` | `Invoice.AmountCredited` |
| | `line_items JSON` | `Invoice.LineItems`（`json.RawMessage`） |
| `xero_credit_notes` | `reference varchar(255)` | `CreditNote.Reference` |
| | `line_items JSON` | `CreditNote.LineItems`（`json.RawMessage`） |
| `xero_contacts` | `account_number varchar(50)` | `Contact.AccountNumber` |

> 既有 bug：`pkg/xero/types.go` 的 `Contact.Status` tag 是 `json:"Status"`，但 Xero 欄位是 `ContactStatus`，導致 `xero_contacts.status` 一直寫入 NULL。任務 7 一併修正 tag（行為變更，任務 14 同步文件）。
| `xero_accounts` | `description varchar(4000)` | `Account.Description`（官方 maxLength = 4000） |
| `xero_payments` | `invoice_id varchar(64)` | `Payment.Invoice.InvoiceID`；空則取 `Payment.CreditNote.CreditNoteID` |

> `payment_type` 本次不加。官方 Payments 文件確認：
> - `Payment` **沒有頂層 `Contact`**，`contact_id` 要取 `Payment.Invoice.Contact` 或 `Payment.CreditNote.Contact`。
> - credit payment 走 `Payment.CreditNote`，不是「`Invoice` 裡放 credit note」。
> - `invoice_number` 取 nested `Invoice.InvoiceNumber` / `CreditNote.CreditNoteNumber`（平面 `InvoiceNumber` 只在有值時當 fallback）。
> 這些語意會寫進任務 14 的 read contract。

**Nullability／Default 慣例**（0016–0019 一律照此）：金額欄位沿用 `0007` 的 `NOT NULL DEFAULT 0`；文字欄位 `NULL`；`line_items` 為 `JSON NULL`；布林（若未來有）用 `tinyint(1) NOT NULL DEFAULT 0`。

`LineItems` 直接保留 Xero 原始 JSON（`json.RawMessage`），不另外定義 `LineItem` struct：

- 避免「定義了 struct 但沒人用」的死碼；Laravel 只需 `JSON_TABLE` 取 `AccountCode` / `ItemCode`。
- 原始 JSON 會一併保留 `Item`（ItemID/Name/Code）、`Tracking` 等欄位，未來要擴充不用改 DTO。
- 存在性判斷：欄位不存在、`null`、或 `[]` 都視為「無資料」，**不覆寫** DB 既有值。理由：Xero 文件註明 null 物件可能被序列化成 `[]`，而有效發票至少會有一行，`[]` 幾乎必然是「本次未帶」。

> `ACCPAY` 的 `InvoiceNumber` 在 UI 顯示為 Reference；`ACCPAYCREDIT` 的 `CreditNoteNumber` 同理。Laravel 查詢時兩種欄位都要考慮。

### 6. Laravel 查詢範例（寫進 `doc/spec.md` 契約章節）

```sql
-- getItemsCodes：從 line items 取不重複 item code
SELECT DISTINCT jt.item_code
FROM xero_invoices i
JOIN JSON_TABLE(i.line_items, '$[*]' COLUMNS (
       item_code VARCHAR(64) PATH '$.ItemCode'
     )) AS jt
WHERE i.tenant_id = ? AND jt.item_code IS NOT NULL AND jt.item_code <> '';

-- refreshXeroReconciliation：判斷 TYPE_INVOICE / TYPE_AGENT_BILL / TYPE_VENDOR_BILL
SELECT i.invoice_id, i.type, jt.account_code
FROM xero_invoices i
JOIN JSON_TABLE(i.line_items, '$[*]' COLUMNS (
       account_code VARCHAR(32) PATH '$.AccountCode'
     )) AS jt
WHERE i.tenant_id = ? AND i.status NOT IN ('VOIDED', 'DELETED');
```

> mirror 不含 `DRAFT`；`DELETED` / `VOIDED` 是 tombstone，保留單號供對帳，Laravel 查詢時要同時排除兩者。

---

## 驗收條件

### 功能

1. `go run . sync` 後，`xero_invoices.line_items` 非 NULL 且含 `AccountCode` / `ItemCode`。
2. 改一張發票的 line item，收到事件後 mirror 的 `line_items` 與 `total` 同步更新；若某次回應未帶 `LineItems`，既有值不被清空。
3. sync 後 mirror **不存在** `status='DRAFT'` 的 invoice / credit note；`DELETED` / `VOIDED` tombstone 允許存在，且 Laravel 查詢會排除兩者。
4. void 一張 AUTHORISED 發票 → 收到 `INVOICE/UPDATE` → 以 `?IDs=...&Statuses=...` 重抓後 `status='VOIDED'`（不依賴 `UpdatedDateUTC`）。
5. 作廢一張 credit note → 收到 `CREDITNOTE/UPDATE` + `data.Status=VOIDED` → `status='VOIDED'`，且**不觸發**額外 API 呼叫。
6. 刪除一筆 payment → 收到 `PAYMENT/UPDATE` + `data.Status=DELETED` → `status='DELETED'`，且不進 `failed_sync_jobs`。
7. 歸檔一個 contact → `CONTACT/UPDATE` → 重抓（帶 `includeArchived=true`）後 `status='ARCHIVED'`。
8. 正常 job 完成後，`webhook_events.processed_at` 有值；失敗 job 對應事件仍為 NULL。
9. 任務 15 的完整重同步後，既有 invoice 的 `amount_paid`、`line_items`、`reference` 與既有 payment 的 `invoice_id` 已補齊（非 `0` / `NULL`，視 Xero 實際資料）。

### 測試（5 個案例）

1. `pkg/xero` + `pkg/sync`：DTO 解碼與映射一起驗——`ContactStatus`、`LineItems` 缺失/`null`/`[]` 都為 nil、`AmountPaid` 為 `json.Number`；`Payment` 的 `Invoice`/`CreditNote` 為物件、`[]`、`null` 都不報錯；credit payment 取 `CreditNote` 的 ID/Number/Contact。
2. `pkg/sync`（mock client）：請求參數 — invoices `Statuses` 含 `VOIDED` 且不含 `DRAFT`；IDs 查詢同樣帶 `Statuses`；contacts 帶 `includeArchived=true`。
3. `pkg/handler`：`parseTargets` 對 `CREDITNOTE` + `data.Status=VOIDED`、`PAYMENT` + `data.Status=DELETED` 產生 `webhook:status:*`；一般 invoice 事件維持 `webhook:UPDATE`。
4. `pkg/handler`（DB 案例，`TEST_MYSQL_DSN` 未設時 `t.Skip()`）：`webhook:status:VOIDED` job 走 `MarkStatus`、不呼叫 client；同一交易寫入 `processed_at`。
5. `pkg/store`（DB 案例）：`MarkStatus` 只更新目標 tenant / entity / xero_id，不動其他列；找不到列時不報錯。

> 分頁終止條件（濾 DRAFT 後仍以原始筆數計）由案例 1 涵蓋；`bulkStatement` placeholder 由既有 bulk 測試把關。

### 驗證指令

```bash
go fmt ./... && go vet ./...
go build -o xero-mirror.exe .
go test ./...
docker compose -f docker-compose.test.yml up -d
TEST_MYSQL_DSN="root:root@tcp(127.0.0.1:13315)/xero_mirror_test?parseTime=true&loc=UTC" go test ./pkg/sync ./pkg/handler ./pkg/store -count=1
```

---

## 待決事項（Review 時請確認）

1. 任務 15 的 DRAFT 清理由誰執行、何時執行？（建議：部署後由維運手動跑，計畫附 SQL）
2. 9a 若回報「`UpdatedDateUTC` 不變」，是否啟用任務 16 的每日補掃？（屬可選 fallback，不影響主流程）
3. 若啟用補掃，頻率用每日或每 6 小時？預設每日。

---

## 人類 Review 記錄

| 日期 | 動作 | 備註 |
|------|------|------|
| 2026-11-26 | ⏳ 等待 Review | 由 AI 依對話分析整理 |
| 2026-12-01 | 🔄 修訂（仍待 Review） | 擴為 `DELETED`／`VOIDED`／`ARCHIVED` 分流 |
| 2026-12-01 | 🔄 修訂 2（仍待 Review） | 確認無 DELETE event、草稿不同步、SUBMITTED 保留、`is_supplier` 不做 |
| 2026-12-01 | 🔄 修訂 3（仍待 Review） | 只保留 9a 第 1 條；credit note / payment 改用 `data.Status`；line_items 缺失不覆寫；invoice 重抓帶 `Statuses` |
| 2026-12-01 | 🔄 修訂 4（仍待 Review） | 查證官方 DevBlog：invoice void 會發 UPDATE、line item 變更也會觸發事件；9a 降級為可選 fallback |
| 2026-12-01 | 🔄 修訂 5（仍待 Review） | 上網校對全份計畫：釐清 3 項「文件未明文」的假設並加上防禦設計 |
| 2026-12-01 | ✅ 已批准 | 使用者確認「確認並開始」；同日完成實作（任務 1–14），任務 15 留待部署執行 |

---

## Review 日誌

| 日期 | Reviewer | 發現 | 處理方式 |
|------|----------|------|----------|
| 2026-12-01 | Main Agent（修訂） | 原計畫把五表刪除一律寫 `DELETED`、忽略 `VOIDED` | 改為 entity-aware 狀態對映 |
| 2026-12-01 | Main Agent（修訂 2） | 官方 webhook 只有 CREATE/UPDATE；contacts 歸檔是 UPDATE；`IsSupplier` 不受 IMS 支援 | 移除 DELETE 分流與 `is_supplier`；contacts 加 `includeArchived` |
| 2026-12-01 | Main Agent（修訂 3） | 查證：paging 保證回 line items、CreditNotes `Status` 是優化欄位、credit note/payment 事件帶 `data.Status` | 刪除 9a 第 2–5 條；改用 `data.Status` 直接標記；新增 line_items 不覆寫防護 |
| 2026-12-01 | Main Agent（修訂 4） | 官方 DevBlog 明文：invoice void 是 UPDATE、line item 變更會發事件；社群「void 不發 webhook」的說法被推翻 | 主流程改為事件驅動重抓；9a 僅保留為 fallback 驗證（可選）；修正 contact 歸檔的錯誤引用 |
| 2026-12-01 | Main Agent（修訂 5，校對） | ①「預設排除 DELETED/VOIDED」官方無明文，且 paging 範例出現 VOIDED；②`IDs`+`Statuses` 組合無明文；③MySQL 8.4 `VALUES()` 已 deprecated | ①一律明確帶 `Statuses`，不再依賴預設；②批次缺 ID 時改用單筆 GET 防禦；③沿用 `VALUES()` 並記錄技術債 |
| 2026-12-01 | code-reviewer（任務 1） | 0014 通過；唯一中等風險是單版本 5 句 ALTER 的半套用 | 接受現狀，於計畫 §1 補「人工 DROP INDEX 後重跑」的維運說明；不拆版本避免打亂 0015–0019 |
| 2026-12-01 | code-reviewer（任務 2） | 0015 通過；指出舊列新欄位不會因增量同步補齊 | 於 §3.5 新增「重置 cursor + 完整重同步」步驟，並列為驗收 9 |
| 2026-12-01 | code-reviewer（任務 3） | 0016 通過；提醒 `line_items` nil 不覆寫要同時套用到 credit note | 計畫任務 8 備註補「invoices 與 credit_notes 都要套」 |
| 2026-12-01 | code-reviewer（任務 4） | 0017 通過；發現 `Contact` DTO tag 誤用 `json:"Status"`（應為 `ContactStatus`），導致 status 恆為 NULL | 併入任務 7 DTO 擴充與 §5 說明；列為行為變更，任務 14 同步文件 |
| 2026-12-01 | code-reviewer（任務 5） | 0018 初版 `varchar(255)` 與 Xero `Description` maxLength 4000 不符 | 改為 `varchar(4000)`，計畫 §5 同步；複核通過 |
| 2026-12-01 | code-reviewer（任務 6） | 0019 通過；`Payment.Invoice` 在 `*CREDITPAYMENT` 可能是 credit note，`invoice_id` 會存 CreditNoteID | 本次不加 `payment_type`，於 §5 與任務 14 read contract 註明語意 |
| 2026-12-01 | code-reviewer（側修：DB 測試） | 5 個 `pkg/store` + 5 個 `pkg/sync` 測試因 `UpdateCursor` 不 INSERT 而失敗（既有問題）；兩個 `TestUpsertSyncState*` 未真正覆蓋 `UpsertSyncState` | 測試前置補 `MarkSyncRunning`、`IsFinalFlush=true`；只改測試與註解，`go test -p 1 ./...`（有 DSN）全綠 |
| 2026-12-01 | code-reviewer（任務 7） | DTO tag 全部正確；但官方 `Payment` 無頂層 `Contact`，credit payment 走 `Payment.CreditNote`（不是 `Invoice` 內放 credit note） | 修正計畫 §5；任務 8 加 `PaymentCreditNoteRef`、`invoice_id`/`contact_id` fallback、`Contact.Status` 改名 |
| 2026-12-01 | code-reviewer（任務 8） | 通過；欄位順序四處一致；另提醒 `ContactRef` 對 `[]` 會解碼失敗、§2 與 §5 對 `[]` 描述矛盾 | 補 `ContactRef.UnmarshalJSON`、修正 §2；任務 13 案例已納入 DTO 解碼 |
| 2026-12-01 | code-reviewer（任務 9） | 初版通過但發現：中途 flush 提前推 cursor（VOIDED 可能漏抓）、全 DRAFT 讓 status 卡 running、SUBMITTED 被刪會留幽靈列 | 多查詢不中途推 cursor；改用 `mapped`；`Statuses` 加 DELETED、credit notes 加第三支查詢；DELETED 契約列入任務 14 |
| 2026-12-01 | code-reviewer（任務 9b） | 通過；移除 `webhookTarget.eventType` 死欄位、`Data` 只留 `Status`、unknown log 精確化 | 已完成並複核；reason 分類測試留任務 13 |
| 2026-12-01 | code-reviewer（任務 10/11） | 通過；`applyStatus` 未經 `markJobDone`，任務 12 若只改 `markJobDone` 會漏補 `processed_at` | 任務 12 備註改為抽共用 `finishJob`；狀態分流加 entity 白名單列入 11a |
| 2026-12-01 | code-reviewer（任務 11a） | 通過；`MarkDeleted` 失敗只 Warn 會讓安全網失效無痕 | 改為回錯誤（進 `failed_sync_jobs`）；`statusFromReason` 改 entity-aware |
| 2026-12-01 | code-reviewer（任務 12） | 通過；發現 job revive／`DeleteSyncJob(id)` 競態會遺失一次更新（既有問題），且 `processed_at` 可能永久 pending | 已知限制寫入 §4；獨立任務 12a 待處理；`at` 改由呼叫端傳入、log 修正 |
| 2026-12-01 | code-reviewer（任務 9c） | 通過；發現單筆 fallback 會把 DRAFT invoice 寫進 mirror、`RunBatch` total==0 未收 idle | mapping 濾 DRAFT、`n` 用原始筆數、補 idle 收尾、fallback 錯誤讓批次失敗 |
| 2026-12-01 | code-reviewer（任務 13） | 測試通過；要求補 `statusFromReason`／`MarkStatus`、壓回 30 行、參數 ≤6、cleanup、鑑別力 | 已補齊並複核；測試全 PASS 非 SKIP |
| 2026-12-01 | code-reviewer（任務 14） | 文件初版有 4 項中級不一致（spec §3 水位、DRAFT 收尾、sync_jobs.status、credit note IMS 限制）；另發現 `lastSyncAt` 用 `status='ok'` 永遠空、`RunBatch` 全濾時卡 running、500 整數倍空批次卡 running | 文件已修正；`lastSyncAt` 改 `'idle'`；`RunBatch` 改 `mapped > 0`；`pending()==0` 改以 `UpsertSyncStateWithoutTx` 收尾；補邊界測試 |
| 2026-12-02 | Main Agent（任務 12a 修正） | `sync_jobs.enqueued_at`（DB `UTC_TIMESTAMP(6)`）＋ `DeleteSyncJob` compare-and-delete 已落地；`processed_at` 上界改用 `enqueued_at` | 已修正，見 `doc/plans/2026-12-02-sync-job-revive-race.md`；同步更新 spec／sync／sync-queue 文件 |

---

## 參考來源

| 主題 | 來源 | 連結 |
|------|------|------|
| Laravel 端可行性分析（客戶提供） | 本 repo | `doc/from-client/2026-11-26-laravel-xero-service-db-query-analysis.md` |
| Webhook 事件表（僅 CREATE/UPDATE） | Xero Developer | <https://developer.xero.com/documentation/guides/webhooks/overview> |
| Webhook OpenAPI schema（invoice 無 `data`；credit note / payment 的 `data.Status` 列舉） | XeroAPI/Xero-OpenAPI | <https://raw.githubusercontent.com/XeroAPI/Xero-OpenAPI/master/xero-webhooks.yaml> |
| Webhook payload（payments，removal = `UPDATE` + `Status: DELETED`） | Xero Developer | <https://developer.xero.com/documentation/guides/webhooks/payments> |
| Invoices：`Statuses`、paging 回 LineItems、多筆查詢不含 line details | Xero Developer | <https://developer.xero.com/documentation/api/accounting/invoices> |
| paging 回 line items（維護者說明） | XeroAPI/xero-node #200 | <https://github.com/XeroAPI/xero-node/issues/200> |
| paging 回 line items（維護者說明） | XeroAPI/xero-ruby #9 | <https://github.com/XeroAPI/xero-ruby/issues/9> |
| Credit Notes：無 `Statuses`、`Status` 為優化 equals、draft 可 delete / approved 只能 void | Xero Developer | <https://developer.xero.com/documentation/api/accounting/creditnotes> |
| Contacts：`includeArchived`、`IsSupplier` 不受 IMS 影響 | Xero Developer | <https://developer.xero.com/documentation/api/accounting/contacts> |
| Invoice 狀態轉移 | Xero Developer | <https://developer.xero.com/documentation/best-practices/user-experience/invoice-status> |
| `Statuses=DELETED,VOIDED` 官方範例 | Xero Developer | <https://developer.xero.com/documentation/api/accounting/requests-and-responses> |
| `UpdatedDateUTC` 變更盲點 | Xero Developer | <https://developer.xero.com/documentation/api/accounting/requests-and-responses> |
| `UpdatedDateUTC` 於 contact 合併後更新（僅 merge 情境，非一般歸檔） | Xero Release Notes | <https://developer.xero.com/documentation/api/accounting/releasenotes> |
| Invoice void 會觸發 UPDATE；line item 變更也會觸發事件（官方 DevBlog） | Xero DevBlog | <https://devblog.xero.com/getting-hooked-on-xero-with-aws-lambda-9ed4075c5c23> |
| Void 後 `UpdatedDateUTC` 與 webhook 例外（社群說法，部分已被官方 DevBlog 推翻） | SolutionFall 轉載 | <https://solutionfall.com/question/using-the-xero-api-how-can-i-return-voided-invoices-with-added-notes-post-voiding-222811> |
| `If-Modified-Since` 支援端點 | Xero Developer | <https://developer.xero.com/documentation/best-practices/api-call-efficiencies/if-modified-since> |
| 過濾參數總覽（`IDs` / `Statuses` / `summaryOnly` / paging） | Xero Developer | <https://developer.xero.com/documentation/best-practices/api-call-efficiencies/filtering> |
| Rate limits（5 併發 / 60 每分 / 1,000 免費或 5,000 付費每日） | Xero Developer | <https://developer.xero.com/documentation/guides/oauth2/limits> |
| MySQL 8.4 `ON DUPLICATE KEY UPDATE` 與 `VALUES()` deprecated | MySQL 8.4 Reference | <https://dev.mysql.com/doc/refman/8.4/en/insert-on-duplicate.html> |
| 現況同步核心與實體能力 | 本 repo | `pkg/sync/sync.go`、`doc/modules/sync.md` |
| 現況 webhook 與 queue | 本 repo | `pkg/handler/webhook.go`、`pkg/handler/sync_queue.go` |
| 現況 schema | 本 repo | `pkg/store/migrations/0005`–`0013` |

---

## 備註

- 本次不動 `main.go` / `commands.go`；`pkg/sync` 只調整查詢參數與映射，不改 cursor 推進語意。
- `webhook.go` 的 `webhookEventTypes` 保留 `DELETE`（Xero 目前不送，接受也無害）。
- accounts 不納入刪除語意：沒有 account webhook，且 Xero 只允許歸檔。
- 所有 migration 需成對 `.up.sql` / `.down.sql`，且一支只做一件事（一張表或一組索引）。
- `doc/modules/sync.md` 既有 drift（§7 `monthFilter`、§8 `WebhookBuffer`、§10 未記「實體表不刪列」）在任務 14 一併修正。
- `webhook_events.processed_at` 修好後，`status` API 的 pending/processed 才有意義。
- `eventDateUtc` 解析以最新官方範例為準：毫秒精度、無 `Z` 後綴（Go layout `2006-01-02T15:04:05.999`），**不實作多格式容忍**；若 Xero 日後改格式，再依當時文件調整。
- mirror 不刪列；`DELETED` / `VOIDED` / `ARCHIVED` 都是合法 tombstone。`DRAFT` 永不寫入；Laravel 查詢必須排除 `VOIDED` 與 `DELETED`。
