# xero-mirror 規格（spec）

> 本文件是 `AGENTS.md` 的落地版規格；衝突時一律以 `AGENTS.md` 為準。開工前必讀，行為／介面變更後必須同步更新本文件。

**建立日期**: 2026-11-16 ｜ **狀態**: 🟢 已建立（bootstrap 任務 1） ｜ **範圍**: 第一版 mirror 服務（單一 binary）

## 1. 專案定位

`xero-mirror` 是一個**單一 Go 服務**，把 Xero Accounting 資料**單向鏡射**到本地 MySQL。Xero 是唯一來源，本服務不寫回 Xero。

| 項目 | 內容 |
|------|------|
| 技術棧 | Go 1.24+、MySQL、`database/sql`（手寫 SQL，不用 ORM / codegen）、stdlib `log/slog`、`net/http` |
| 入口 | root `main.go`（≤ 80 行）：讀 config、subcommand 分派、graceful shutdown |
| 部署 | 單實例常駐；不引入跨 process 分散式鎖 |
| 非目標 | 雙向寫回 Xero、UI／報表、Items／TaxRates、`AGENTS.md` §3 白名單外的依賴 |

**四種觸發，一套核心**

| 觸發 | 用途 | 進入點 |
|------|------|--------|
| cursor 增量 | 日常增量，靠 `sync_state.cursor_time` 續跑 | `sync` subcommand／cron |
| 按月視窗回補 | 重跑或補歷史月份 | `sync --month YYYY-MM` |
| cron 排程 | `serve` 常駐時定期觸發增量 | `commands.go` 的 `runServe` 以 `SYNC_CRON` 註冊 `cron.AddFunc`；`runCronSync` 直接呼叫 `sync.Runner.RunAllIncremental`（`ListTenants` 只取 active），逐 tenant 對五個實體跑 `RunTenant` 增量 |
| webhook 批次 | 只重同步事件影響到的資源 | `POST /webhook` |

四者**共用同一套 fetch → upsert 核心**，不得各自實作抓取或寫入邏輯。

## 2. 目錄結構

```
.
├── main.go               # 入口（≤80 行）：config、subcommand 分派、graceful shutdown
├── commands.go           # subcommand 接線（同 package main）：runSync / runServe / runAuth
├── pkg/
│   ├── config/           # .env 載入、必填驗證、DSN 組裝
│   ├── xero/             # OAuth2、一次性授權流程、tenant header、分頁、429 重試、DTO、XeroTime
│   ├── store/            # repository：手寫 SQL（唯一碰 SQL 的層）＋內嵌 migration
│   │   └── migrations/   # 內嵌 DDL（NNN_name.up.sql / NNN_name.down.sql，經 //go:embed 打包）
│   ├── sync/             # 同步編排：cursor、月度視窗、冪等 upsert
│   └── handler/          # webhook、health、admin 觸發（cron 在 commands.go 註冊，同步邏輯一律轉 pkg/sync）
├── scripts/              # Docker 初始化腳本（init-dev.sql）
├── tests/                # 測試 helper：RequireTestDatabase／LockTestDatabase／OpenTestDB
├── doc/
│   ├── spec.md           # 架構與規格（必讀）
│   ├── dev-setup.md      # 本機開發環境（dev／測試 MySQL、live 測試）
│   ├── modules/          # 各模組設計（sync-queue.md、sync.md）
│   └── plans/            # 實作計畫
├── docker-compose.yml        # 本機 dev MySQL 8.4（host port 3307）
├── docker-compose.test.yml   # 測試 MySQL（host port 13315，拋棄式、無 volume）
├── README.md                 # 專案入口：快速啟動、指令、環境變數（使用者指定）
├── .env.example
└── go.mod
```

**硬性限制**

- `pkg/` 底下**只允許** `config`、`xero`、`store`、`sync`、`handler` 五個模組，不新增第六個；新檔案優先放進既有模組，不要塞 root。
- root 只允許 `main.go` 與 `commands.go`。`main.go` 的 ≤80 行只約束入口檔；subcommand 實作放 `commands.go`，且只做接線（config → DB → 呼叫 `pkg/`），業務邏輯一律在 `pkg/`。
- **禁止目錄**：`internal/`、`domain/`、`application/`、`infrastructure/`、`adapter/`、`lib/`、`common/`、`layers/`、`features/`、`cmd/`。
- subcommand 用 stdlib `flag` + `switch`，**禁** cobra／viper；文件只放 `doc/`（root `README.md` 為使用者要求的專案入口，不在此限），**禁** `docs/`、`architecture.md`、其他 README。
- `store` 是**唯一**碰 SQL 的層；`handler` 不寫同步邏輯，一律轉呼叫 `pkg/sync`。
- `pkg/store/migrations/*.sql` 以 `//go:embed all:migrations` 內嵌；`go:embed` 屬 stdlib，**不需新增依賴**，也不引入 migration 工具。

## 3. 資料流

```
Xero webhook ─► POST /webhook ─驗簽─┬ 簽章錯 → 401
                                    ├ body 不合法 → 400
                                    └ 正確 → 立即回 200（先回應、後處理）
                                          ▼
                     webhook_events（resourceId+eventDate 去重）＋ sync_jobs（待辦入列）
                                          ├─► SyncJobQueue（背景 poll sync_jobs）
                                          │    ├─ 按 (tenant, entity) 分組
                                          │    ├─ reason=webhook:status:* → MarkStatus（只改 status，不呼叫 Xero）
                                          │    ├─ 支援 IDs → RunBatch（Invoices／Contacts；Invoices 缺 ID 逐筆補抓）
                                          │    └─ 不支援 IDs → RunSingle 逐筆（其餘實體）

cron／sync 手動／--month ─► Runner.RunAllIncremental／RunAllMonth
                                          ▼
                          Runner.Run(ctx, tenantID, entity, Window)
                                          ├─► pkg/xero（分頁、限流、429 退避、token refresh）
                                          ▼
                     pkg/store（每 chunk 一個交易：該 chunk 實體 upsert；水位只在 final flush）
                                          ▼
                                        MySQL
```

**分塊寫入**：`Runner.Run`／`RunBatch` 每累積 `writeChunkRows = 500` 列就 `ApplyBatch` 一次。**單查詢實體**的中間 flush 會帶 `maxAt - 1 秒` cursor（cursor 模式；month／batch 不帶），且只更新 `cursor_time`，不動 `status`／`last_run_at`；**多查詢實體（credit notes）**的中途 flush 一律不帶 cursor。全部頁完成後再 flush 一次，僅此時帶入本輪水位並寫回 `status = 'idle'`；若資料量剛好是 `writeChunkRows` 整數倍、最後一頁已在中途 flush 寫完，改由 `UpsertSyncStateWithoutTx` 收尾 `status = 'idle'`，避免空批次被 `ApplyBatch` 略過而卡在 `running`。

**中途失敗的水位**：單查詢實體的 cursor 已推進到最後一個成功 chunk，重跑從該水位續抓；多查詢實體（credit notes）則完全不推進，停在上一輪水位（最多重抓整輪，靠 `ON DUPLICATE KEY UPDATE` 冪等覆蓋）。

**多查詢實體**：credit notes 每次 `Run` 會依序跑主查詢、`where=Status=="VOIDED"`、`where=Status=="DELETED"` 三支查詢，共用同一個累積器。為避免後續查詢回傳較舊的列被中途水位跳過，**多查詢實體的中途 flush 一律不帶水位，只有 final flush 推進一次 cursor**；`RunBatch` 與 `RunSingle` 亦不推進水位。

**DRAFT 過濾**：`mapping` 階段丟棄 `status = DRAFT` 的 invoice／credit note，不寫入 mirror。兩個判斷用的是不同計數，不可混用：

- **分頁終止**：用**原始回應筆數** `n`（未濾 DRAFT 前），否則會提早結束分頁。
- **idle 收尾**：用 `mapped`（實際寫入列數）；`mapped == 0` 時走 `UpsertSyncStateWithoutTx` 把 `status` 從 `running` 收成 `idle`，避免整輪都是 DRAFT 時卡在 `running`。

**同步核心契約**

```go
// 唯一 fetch → upsert 核心；Window 只決定時間範圍，流程完全相同。
func (r *Runner) Run(ctx context.Context, tenantID string, entity Entity, w Window) error

// 批量抓取多個 entry IDs（用於 SyncJobQueue 處理支援 batch IDs 的實體）。
// 只支援有 IDs 參數的端點（Invoices、Contacts）；不支援的端點回錯誤。
// Invoices 的回應若缺少請求中的 ID，會逐筆走 single get 補抓，404 → 標記 DELETED。
func (r *Runner) RunBatch(ctx context.Context, tenantID string, entity Entity, ids []string) error

// 單筆抓取（single get）；用於不支援批量 IDs 的實體與 RunBatch 的缺 ID 補抓。
// 404 對 invoices／credit notes／payments 視為已刪除 → MarkDeleted；不推進 cursor。
func (r *Runner) RunSingle(ctx context.Context, tenantID string, entity Entity, id string) error

// 全部 active tenant 的入口：sync（無 --month）與 cron 都走 RunAllIncremental，
// sync --month YYYY-MM 走 RunAllMonth；以 tenant 為失敗計數單位。
func (r *Runner) RunAllIncremental(ctx context.Context) error
func (r *Runner) RunAllMonth(ctx context.Context, start, end time.Time) error
```

| `Window` 種類 | 欄位 | 推算 Xero 查詢條件 |
|---------------|------|--------------------|
| Cursor | `Cursor *time.Time`（讀自 `sync_state.cursor_time`；`nil` 代表首跑全量） | 端點支援時用 `If-Modified-Since`（`http.TimeFormat`，GMT）；不支援則全量 |
| Month | `MonthStart` / `MonthEnd *time.Time`（該月 00:00 起、下月 00:00 止，UTC，半開區間；必須成對，且與 `Cursor` 互斥） | 端點支援日期篩選時以區間回補（`/Invoices` 用 `where=Date>=DateTime(y,m,d)&&Date<DateTime(...)`），配合冪等 upsert |
| Batch IDs | `ids []string`（由 SyncJobQueue 從 sync_jobs 拉取並按 entity 分組的去重 entry IDs） | `?IDs=uuid1,uuid2,...`（URL 長度限制約 40 個，超過需分批） |

**Window 退化規則**：月度視窗在本版五個實體都已啟用，但**欄位依端點能力不同**：`/Invoices`、`/CreditNotes`、`/Payments` 用 `Date`；`/Contacts`、`/Accounts` 無 `Date` 欄位，改用 `UpdatedDateUTC`。不得假設兩者可互換。若日後新增不支援日期篩選的端點，其 Month 視窗才退化為**全量 fetch + 冪等 upsert**（結果必須與全量 sync 相同）。`/Accounts` 的 **cursor 增量**仍不支援 `If-Modified-Since`，每次都是全量。

**規則**

1. 只有 `sync` subcommand、cron 與 handler（webhook／admin）轉發時建立 `Window`；webhook **不得**自組 HTTP 請求或寫 SQL。
2. 單一 entity 失敗 → `slog.Warn` 降級，同輪其他 entity 繼續。
3. cursor 更新必須與該批資料 upsert **同一交易**提交，否則失敗後漏資料。
4. 冪等：同一批資料連跑兩次，DB 結果必須相同（`ON DUPLICATE KEY UPDATE`）。
5. **進入點固定**：`sync`（無 `--month`）與 cron 都走 `Runner.RunAllIncremental`；`sync --month YYYY-MM` 走 `Runner.RunAllMonth`。cursor 增量用 `Window{Cursor}`，月度回補用 `Window{MonthStart, MonthEnd}`（UTC 半開）。
6. **只有 `Cursor` 模式推進水位**：月度回補與 webhook batch 同步送 `Batch.Cursor = nil`，`upsertSyncStateSQL` 以 `IF(VALUES(cursor_time) IS NULL, cursor_time, ...)` 保留原 `cursor_time`，只更新 `last_run_at`／`status`；因此重跑歷史月份不會動到既有增量水位（既不前進也不回退），也不會清空。
7. **失敗語意**：單一 entity 失敗只 `slog.Warn` 續跑；`RunAll*` 以 tenant 為失敗單位，部分 tenant 失敗只 Warn 並在最後回 `同步失敗 N 個 tenant`——`sync` subcommand 以 exit 1 結束，cron 只記 Warn 不中斷排程。

## 4. 資料表與同步實體（本版五個）

Schema 唯一來源是 `pkg/store/migrations/` 的編號 DDL（`NNN_name.up.sql` 與成對的 `.down.sql`），以 `//go:embed all:migrations` 打包進 binary；`//go:embed` 屬 stdlib，不需新增依賴。SQL 全部手寫在 `pkg/store`，用 `?` placeholder、禁字串拼接，`pkg/store` 是唯一 SQL 層、其他套件不得出現 SQL 字串；禁止用 struct tag 當 schema。所有表：`utf8mb4_unicode_ci`、`DATETIME(6)` 存 UTC、金額 `DECIMAL(18,4)`、禁 `FLOAT`/`DOUBLE`。

| 表 | 主鍵 | Xero 端點 | 關鍵欄位 |
|----|------|-----------|----------|
| `schema_migrations` | `version`（`varchar(64)`） | — | `applied_at`（`DATETIME(6)`）；系統表，由 `store.Migrate` 建立與維護，**不算業務表** |
| `xero_tenants` | `tenant_id` | — | `tenant_name`、`access_token_enc`、`refresh_token_enc`、`token_expiry`、`scopes`、`auth_status`、`day_limit_remaining`、`minute_limit_remaining`、`app_minute_limit_remaining`、`rate_limit_snapshot_at`、`updated_at` |
| `sync_state` | `(tenant_id, entity)` | — | `cursor_time`、`last_run_at`、`status`、`last_error` |
| `webhook_events` | `event_id` | — | `tenant_id`、`entity`、`xero_id`、`event_date`、`received_at`、`processed_at` |
| `sync_jobs` | `id`（自增） | — | `tenant_id`、`entity`、`xero_id`、`reason`、`status`（恆為 `pending`）、`last_error`（保留，目前未寫入）、`created_at`、`enqueued_at`（DB 產生，upsert 復活時刷新）、`finished_at`（保留，目前未寫入）；成功即刪列、失敗移至 `failed_sync_jobs` |
| `failed_sync_jobs` | `id`（自增） | — | `tenant_id`、`entity`、`xero_id`、`reason`、`last_error`、`failed_at`；不設唯一鍵，允許同資源多次失敗 |
| `xero_invoices` | `(tenant_id, invoice_id)` | `GET /Invoices` | `type`、`number`、`reference`、`contact_id`、`status`、`date`、`due_date`、`total`、`amount_due`、`amount_paid`、`amount_credited`、`currency`、`line_items`(JSON)；查詢索引 `idx_invoices_type_number`／`idx_invoices_contact_status`／`idx_invoices_date` |
| `xero_credit_notes` | `(tenant_id, credit_note_id)` | `GET /CreditNotes` | `type`、`number`、`reference`、`contact_id`、`status`、`date`、`due_date`、`total`、`amount_due`、`remaining_credit`、`currency`、`line_items`(JSON)；**沒有** `amount_paid`／`amount_credited`（這兩欄只屬 invoices）；查詢索引 `idx_credit_notes_type_number`／`idx_credit_notes_contact_status`／`idx_credit_notes_date` |
| `xero_payments` | `(tenant_id, payment_id)` | `GET /Payments` | `invoice_id`、`invoice_number`、`contact_id`、`amount`、`date`、`status`；索引 `idx_payments_invoice_number`／`idx_payments_invoice` |
| `xero_contacts` | `(tenant_id, contact_id)` | `GET /Contacts` | `name`、`account_number`、`status`；索引 `idx_contacts_name` |
| `xero_accounts` | `(tenant_id, account_id)` | `GET /Accounts` | `code`、`name`、`type`、`status`、`description`；索引 `idx_accounts_code` |

**強制**

- 上表欄位由 migration `0014`–`0019` 落地（索引 `0014`；invoices `0015`；credit notes `0016`；contacts `0017`；accounts `0018`；payments `0019`）。`line_items` 為 `JSON NULL`，存 Xero 原始 line items 陣列，回應未帶時**不覆寫**既有值。
- 每張實體表必含 `synced_at`（本地寫入時間）與 `xero_updated_at`（Xero `UpdatedDateUTC`）；上表為省版面未逐列列出。
- 金額保留 Xero 回傳字串，加總／比較用十進位字串或整數最小單位，**禁 `float64`**。
- 軟刪除只鏡射 Xero 原生狀態（`DELETED` / `VOIDED` / `ARCHIVED`），**不得**因 API 沒回傳就 `DELETE` 本地列；`DRAFT` 永不寫入 mirror。
- `xero_contacts.status` 來源是 Xero 的 `ContactStatus`（DTO tag 為 `json:"ContactStatus"`），不是 `Status`。
- `sync_state.status` 列舉值固定為 `idle` / `running` / `failed` / `auth_required`；`auth_required` 目前為**保留值**（未實作寫入），授權失效由 `xero_tenants.auth_status` 表達、`ListTenants` 只列 `active` 來跳過，**不得**把 refresh 回傳的 `invalid_grant` 直接寫進 entity 級狀態。
- `sync_state` 狀態機：`idle → running → idle/failed`。`Run` 與 `RunBatch` 開始前呼叫 `MarkSyncRunning`（status='running'、清除 last_error），成功時由 `ApplyBatch` 寫回 `status='idle'` 並更新 `last_run_at`，失敗時由 `defer MarkSyncFailed` 標記 `status='failed'`、記錄 `last_error` 並更新 `last_run_at`（失敗路徑以 `UTC_TIMESTAMP(6)` 寫入，與應用端 UTC 同一時鐘域）。`MarkSyncRunning` 與 `MarkSyncFailed` 不用交易（失敗時資料交易已回滾），且保留 `cursor_time` 不變。
- `xero_tenants.auth_status` 為 `active` / `auth_required`：refresh 失敗（`invalid_grant`）時只在此標記需重新授權。
- **權責集中**（§4／§6 共用）：refresh 層**只**寫 `xero_tenants.auth_status`；`sync_state.status` 由同步編排讀 `auth_status` 後投影，任何層都不得直接把 `invalid_grant` 寫進 `sync_state`。
- `sync_jobs` 去重：唯一鍵 `(tenant_id, entity, xero_id)`（**不含**可變的 `status`），`status` 為可變欄位，入列時用 `ON DUPLICATE KEY UPDATE` 只刷新待辦狀態；webhook 重送不得產生重複 job。
- `sync_jobs.status` 實際**只寫 `pending`**：處理成功直接刪列，失敗刪列後插入 `failed_sync_jobs`（含 `last_error`、`failed_at`）。`running`／`done`／`failed`／`processing` 只是保留列舉，目前不會寫入，查詢時不可依賴（`sync_jobs` 永遠只剩待辦）。
- `sync_jobs.enqueued_at` 由 DB 以 `UTC_TIMESTAMP(6)` 產生（migration `0020` 的 `DEFAULT (UTC_TIMESTAMP(6))`，insert 與 upsert 復活皆用 `UTC_TIMESTAMP(6)`），應用端不自行寫入；不受 session `time_zone` 影響，避免與應用端寫入的 UTC `received_at` 跨時鐘域比較。`DELETE` 以 `(id, enqueued_at)` 做 compare-and-delete，只有快照值仍相符才刪除，用以避免處理期間被復活的事件遭一併刪除。

### 4.1 Migration 自動套用

- **執行時機**：`store.Migrate(ctx, *sql.DB)` 在建立 MySQL 連線後、任何業務邏輯前執行。`sync`／`serve`／`auth` 三個 subcommand 都必須先 migrate；連不上 MySQL 時 `slog.Error` + `os.Exit(1)`，**不得半啟動**。
- **流程**：先確保 `schema_migrations` 存在 → `SELECT GET_LOCK('xero-mirror:migrate', n)` 取 advisory lock（避免多實例同時 migrate）→ 依檔名排序比對已套用版本 → 只跑未套用的 up 檔 → 成功後寫入版本列 → 最後 `RELEASE_LOCK`。全程綁同一條 `*sql.Conn`（`GET_LOCK`／`RELEASE_LOCK` 為 session 級，跨連線 release 會回 0 並讓鎖洩漏）。
- **註解限制**：不做完整 SQL parser，略過整行 `--` 註解；新註解必須獨占整行，不支援區塊註解與行內 `--`。
- **冪等**：空 DB 連跑兩次結果相同；第二次不重套任何已記錄版本。
- **語句切分**：SQL 檔以 `;` 結尾的語句分行執行，檔案內不得在字串中出現 `;`。
- **不可回滾**：MySQL DDL 隱式提交無法交易回滾，每支 migration 只做一件事（一張表或一組索引）；失敗時**不寫版本**，修好後重跑。若 DDL 已成功但版本列寫入失敗（斷線／逾時），錯誤訊息會要求人工確認後補 `INSERT schema_migrations`，或先執行該支 `.down.sql` 再重跑，避免重跑撞 `already exists`。
- **檔案配對**：每個 `.up.sql` 必須有對應 `.down.sql`，缺檔視為設定錯誤（啟動即報錯）；DB 已記錄但檔案已移除的版本只 `slog.Warn`，不阻擋啟動。
- **`.down.sql`** 只供人工回滾（執行後刪掉 `schema_migrations` 對應列），程式**不自動**執行 down。

### 4.2 DB 連線池設定

`store.OpenMigrated` 在 `sql.Open` 後、`PingContext` 前設定連線池參數，確保連線穩定：

| 參數 | 值 | 理由 |
|------|-----|------|
| `MaxOpenConns` | 25 | 避免超過 MySQL `max_connections` |
| `MaxIdleConns` | 10 | 保留空閒連線，減少重建開銷 |
| `ConnMaxLifetime` | 5 min | 遠小於 MySQL `wait_timeout`（預設 8h），避免被無聲斷開 |

- **連線時機**：Eager connect。`sql.Open` 本身是 lazy，但緊接的 `PingContext` 強制立即連線；MySQL 掛掉時啟動即失敗。
- **Auto reconnect**：Go `database/sql` 內建連線池管理，連線斷線時自動重連、自動剔除壞連線。
- **硬編碼**：連線池參數是底層基礎設施，不引入 env 變數；需調整時改 `pkg/store/migrate.go` 常數即可。

### 4.3 唯讀查詢契約（給 Laravel）

Laravel（`motors-laravel-9.x`）不經本服務 API，直接以唯讀 DB 連線查 `xero_*` 表。本節是雙方契約，改動同步行為時必須同步本節。

**連線與租戶**

- 建議開一個 **SELECT-only** DB 帳號給 Laravel，本服務仍用讀寫帳號。
- **所有查詢都必須帶 `tenant_id`**；表為 `(tenant_id, xero_id)` 複合主鍵，缺少 `tenant_id` 會跨租戶掃描且走不到索引。

**狀態語意（tombstone）**

| 狀態 | 是否寫入 mirror | Laravel 查詢 |
|------|-----------------|--------------|
| `DRAFT` | ❌ 永不寫入 | 不會出現 |
| `AUTHORISED` / `PAID` / `SUBMITTED` | ✅ | 納入 |
| `VOIDED` | ✅（tombstone） | **排除** |
| `DELETED` | ✅（tombstone） | **排除** |
| `ARCHIVED`（contacts／accounts） | ✅ | 依情境決定；歸檔聯絡人預設排除 |

- mirror **不刪列**；`DELETED` / `VOIDED` / `ARCHIVED` 都是合法 tombstone，保留單號供對帳。
- Laravel 的一般查詢要同時排除 `VOIDED` 與 `DELETED`（只排除 `VOIDED` 是舊敘述，已不適用）。

**金額**

- 金額欄位為 `DECIMAL(18,4)`，PHP 以字串讀取，比較／加總用 `bccomp` / `bcadd`，**不要**轉 `float`。

**`line_items`（JSON）**

- 內容是 Xero 原始 line items 陣列（保留 `ItemCode`、`AccountCode`、`Description`、`Item`、`Tracking` 等）。
- 用 MySQL 8 `JSON_TABLE` 攤平，範例：

```sql
-- 取不重複 item code
SELECT DISTINCT jt.item_code
FROM xero_invoices i
JOIN JSON_TABLE(i.line_items, '$[*]' COLUMNS (
       item_code VARCHAR(64) PATH '$.ItemCode'
     )) AS jt
WHERE i.tenant_id = ?
  AND i.status NOT IN ('VOIDED', 'DELETED')
  AND jt.item_code IS NOT NULL AND jt.item_code <> '';

-- 對帳：取 account code
SELECT i.invoice_id, i.type, jt.account_code
FROM xero_invoices i
JOIN JSON_TABLE(i.line_items, '$[*]' COLUMNS (
       account_code VARCHAR(32) PATH '$.AccountCode'
     )) AS jt
WHERE i.tenant_id = ? AND i.status NOT IN ('VOIDED', 'DELETED');
```

**`xero_payments` 的 `invoice_id` 語意**

- `invoice_id` 一般指向發票；但 credit payment（`*CREDITPAYMENT`）會存 **`CreditNoteID`**，不是 invoice。
- `invoice_number` 取自 nested `Invoice.InvoiceNumber`，credit payment 改取 `CreditNote.CreditNoteNumber`；平面 `InvoiceNumber` 只在有值時當 fallback。
- 需要區分兩者時，請以 `invoice_id` 另查 `xero_invoices` / `xero_credit_notes` 是否存在，本版**不提供** `payment_type` 欄位。

**部署後一次性步驟（人工，不入 migration）**

1. 清理舊草稿列：`DELETE FROM xero_invoices WHERE status = 'DRAFT';`、`DELETE FROM xero_credit_notes WHERE status = 'DRAFT';`
2. 重置下列實體水位，讓舊列補上新欄位（`reference`、`line_items`、`amount_paid`、`invoice_id` 等）：

```sql
UPDATE sync_state SET cursor_time = NULL
WHERE entity IN ('INVOICES', 'CREDIT_NOTES', 'PAYMENTS', 'CONTACTS');
```

3. 跑一次 `go run . sync` 完整重同步（建議離峰；會消耗較多每日配額）。未執行時 Laravel 會把舊單視為「未付 0」或「無 line items」，屬資料未回填，不是程式錯誤。

**已知限制**

- ~~webhook job revive 競態（任務 12a）~~ **已修正（2026-12-02）**：`sync_jobs.enqueued_at` 由 DB `UTC_TIMESTAMP(6)` 產生、upsert 復活同一列時刷新；`DeleteSyncJob` 改以 `(id, enqueued_at)` compare-and-delete，處理期間被復活或已被其他 worker 刪除時不刪列、保留 pending，下一輪重做（同步冪等），以 compare-and-delete 避免處理期間復活的事件被一併刪除；`webhook_events.processed_at` 的上界也改用 `enqueued_at`。詳見 `doc/plans/2026-12-02-sync-job-revive-race.md`。
- `line_items` 若某次回應未帶，DB 保留上一次的值（不覆寫），因此少數列可能落後於 Xero 最新內容，直到再次抓到帶 line items 的回應。

## 5. Xero API 約定（強制）

| 項目 | 約定 |
|------|------|
| Base URL | `https://api.xero.com/api.xro/2.0` |
| `/connections` 例外 | 掛 `https://api.xero.com`，**不可**加 `/api.xro/2.0` |
| 必要 header | `Authorization: Bearer <accessToken>` ＋ `Xero-tenant-id: <tenantID>`；header 缺失先懷疑 tenant 綁定，不要直接判定 token 過期 |
| 分頁 | 依端點能力（見下表）；支援者 `page=1..N`、每頁 100，直到回傳 < 100 或空陣列；`/Accounts` 不分頁，單次回傳全部；一律不假設總頁數 |
| 限流 | per-tenant：5 併發、約 60 次/分（`golang.org/x/time/rate`），**另**有每日呼叫上限（值由 config 決定，不硬編碼）；**禁**全域 fan-out |
| 配額快照 | 每個 Xero response 的 `X-DayLimit-Remaining`／`X-MinLimit-Remaining`／`X-AppMinLimit-Remaining` 由 client 解析後非同步寫入 `xero_tenants` 的 rate limit 欄位（`-1` 表缺值），供 `/api/status/tenants` 查詢 |
| 429 | 讀 `Retry-After` 退避重試；屬預期狀況，不算錯誤告警 |
| timeout | 對外請求一律帶 `context.Context` 與 timeout，禁無 timeout client |
| 增量 | 優先 `If-Modified-Since` 或 `where=UpdatedAtUTC>...`（支援度依端點，見下表），實際水位寫進 `sync_state.cursor_time` |
| 不支援增量 | 退回全量 + 冪等 upsert，不得重設或跳過水位 |
| 時間 | `UpdatedDateUTC` 可能為 `/Date(1234567890000+0000)/`，顯式解析毫秒 + 時區偏移，**禁** RFC3339 |
| JSON tag | Xero DTO 照原樣 PascalCase（`json:"InvoiceID"`），不統一成 `snake_case`；DTO 與 DB 模型分開定義 |

**端點能力矩陣**（2026-11 核對）

| 端點 | 分頁 | 增量／篩選方式 | 批量 IDs | 備註 |
|------|------|----------------|----------|------|
| `GET /Invoices` | `page=1..N`，每頁 100 | `If-Modified-Since`（cursor）；Month 用 `where=Date>=DateTime(YYYY,MM,DD)&&Date<DateTime(YYYY,MM,DD)` | ✅ `?IDs=uuid1,uuid2,...`（約 40 個/請求） | 列表與 IDs 查詢都固定帶 `Statuses=AUTHORISED,PAID,SUBMITTED,VOIDED,DELETED`（不含 `DRAFT`）；支援 single get `GET /Invoices/{id}` |
| `GET /CreditNotes` | `page=1..N`，每頁 100 | `If-Modified-Since`（cursor）；Month 用 `where=Date>=DateTime(YYYY,MM,DD)&&Date<DateTime(YYYY,MM,DD)` | ❌ 不支援 | 無 `Statuses`；每次 `Run` 跑 3 支查詢：主查詢、`where=Status=="VOIDED"`、`where=Status=="DELETED"`（主查詢回 `DRAFT` 由 mapping 過濾）；支援 single get `GET /CreditNotes/{id}`。兩支 `where` 查詢在 cursor 模式同樣帶 `If-Modified-Since`，屬 **best-effort**（見下方註） |
| `GET /Payments` | `page=1..N`，每頁 100 | `If-Modified-Since`（cursor）；Month 用 `where=Date>=DateTime(YYYY,MM,DD)&&Date<DateTime(YYYY,MM,DD)` | ❌ 不支援 `IDs`，可用 `where=PaymentID=guid("...") OR ...` | OR 條件有長度限制；狀態變更主要靠 webhook `data.Status` 直接標記，single get 404 → `DELETED` |
| `GET /Contacts` | `page=1..N`，每頁 100 | `If-Modified-Since`（cursor）；Month 用 `where=UpdatedDateUTC>=DateTime(YYYY,MM,DD)&&UpdatedDateUTC<DateTime(YYYY,MM,DD)` | ✅ `?IDs=uuid1,uuid2,...`（約 40 個/請求） | 列表與 IDs 查詢都帶 `includeArchived=true`，才能鏡射 `ARCHIVED`；無 `Date` 欄位，月度改用 `UpdatedDateUTC` |
| `GET /Accounts` | 不分頁（單次回傳全部） | Cursor 模式：全量（不支援 `If-Modified-Since`）；Month 模式：`where=UpdatedDateUTC>=DateTime(YYYY,MM,DD)&&UpdatedDateUTC<DateTime(YYYY,MM,DD)` | ❌ 不支援 | 無 `Date` 欄位，月度過濾改用 `UpdatedDateUTC`；Xero API 不支援此端點的 `If-Modified-Since`，cursor 增量退化为全量 |

**預設規則**：矩陣中標「未啟用」或尚未核對的能力，一律走全量 fetch + 冪等 upsert，**不得假設** `If-Modified-Since` 可用；核對結果須回寫本矩陣。

**CreditNotes 補查限制**：兩支 `where`（`Status=="VOIDED"`／`Status=="DELETED"`）查詢在 cursor 模式同樣帶 `If-Modified-Since`；若作廢／刪除**未更新 `UpdatedDateUTC`**，增量就抓不到該變更。因此這條路徑屬 **best-effort fallback**，主路徑是 webhook 的 `data.Status` 直接標記。**首跑（cursor 為空）與月度回補不受此限**，一定涵蓋既有作廢／刪除單。

**月度回補**：所有五個實體都支援月度過濾。`/Invoices`、`/CreditNotes`、`/Payments` 使用 `where=Date>=DateTime(YYYY,MM,DD)&&Date<DateTime(YYYY,MM,DD)`；`/Contacts`、`/Accounts` 使用 `where=UpdatedDateUTC>=DateTime(YYYY,MM,DD)&&UpdatedDateUTC<DateTime(YYYY,MM,DD)`（UTC 年月日、半開區間，不送 `from`／`to`）。

**批量查詢**：`/Invoices` 與 `/Contacts` 支援 `IDs` 參數，SyncJobQueue 按 `(tenant, entity)` 分組後一次抓取多個 entry，並分別帶上 `Statuses`／`includeArchived`。`/CreditNotes`、`/Payments` 與 `/Accounts` 不支援批量 IDs，SyncJobQueue 以 `RunSingle` 逐筆抓取。URL 長度限制約 40 個 IDs，程式保守取 30 個一批。Invoices 的批量回應若缺少請求中的某個 ID（`IDs` + `Statuses` 組合屬防禦性處理），會改以 single get 逐筆補抓；404 → 標記 `DELETED`，其他錯誤讓該批次失敗並進 `failed_sync_jobs`。Contacts 沒有 single get，缺 ID 只記 Warn。

本服務自己的端點只允許 `GET`／`POST`，其他方法回 `405`；此限制不適用於呼叫 Xero API（詳見 §7.1）。

## 6. OAuth2 與 token 生命週期

本專案是**服務**：Authorization Code + `offline_access`，**不要**照搬 `xero-cli` 的 PKCE 本機 CLI 流程。首次授權可用一次性 `auth` subcommand，但 token 必須落地 MySQL。授權流程實作在 `pkg/xero/auth.go` 的 `Authorize`（state、授權 URL 輸出、臨時 callback server、token 交換、逐 tenant 加密寫庫），root `commands.go` 的 `runAuth` 只做設定 → migration → 呼叫；等待 callback 的 10 分鐘上限不涵蓋寫庫，寫庫使用獨立 timeout。

| 項目 | 規格 |
|------|------|
| Scope | `openid profile email accounting.transactions accounting.settings accounting.contacts offline_access` |
| Redirect URI | `http://localhost:{port}/callback`（port 3000–9000）；**禁** `127.0.0.1`（註冊不匹配會直接失敗） |
| token 壽命 | access 約 30 分鐘；refresh 約 60 天且**每次 refresh 都輪換**，舊值立即作廢 |
| 寫回 | 新 access + 新 refresh **同一交易**寫回 `xero_tenants`；只更新 access 等於下次必斷線 |
| 併發 | 同 tenant refresh 序列化（process 內 `sync.Mutex` 單飛），避免兩個 token 都失效 |
| 加密 | DB 只存 AES-256-GCM 密文（版本號 + 隨機 nonce + ciphertext）；金鑰 `XERO_TOKEN_ENC_KEY`，**禁**硬編碼／明文存 token／寫進 log |

**單飛 refresh**：取鎖 → 重讀 DB token（避免吃到別人剛換好的值）→ access 未過期（留安全邊界）直接用 → 否則以 refresh 換新 token，同交易寫回 access + refresh + expiry → 解鎖。`invalid_grant` 視為需重新授權：`slog.Error` 並在 `xero_tenants` 標記 `auth_status = auth_required`（**不寫入** entity 級 `sync_state.status`），不無限重試；該 tenant 會因 `xero_tenants.auth_status = auth_required` 被 `ListTenants`（只列 `active`）排除於 cron 與手動同步之外，直到重新授權；`sync_state` 不會實際寫入 `auth_required`。權責與 §4 一致：refresh 只寫 `xero_tenants.auth_status`，任何層不得直接寫 `invalid_grant`。

**單一 tenant 假設**：本服務目前只接一個 Xero organisation。`auth` 寫入多筆 connection 時，各 tenant 會存入同一組 refresh token，但 refresh 輪換只回寫當前 tenant；多 tenant 情境下其餘 tenant 的 refresh token 會失效。若未來要支援多 tenant，需改為 user 級單飛並同步更新所有 tenant（計畫任務 15）。

## 7. Webhook 規則（強制）

| 情境 | 回應 |
|------|------|
| 簽章驗證失敗 | `401` |
| 簽章正確但 body 不合法 | `400` |
| 簽章正確且 body 合法 | `200`（**先回應，再入列處理**） |

驗簽失敗（`401`）時**不寫入** `webhook_events`／`sync_jobs`，不留任何待辦；只有簽章正確且 body 合法才入列。

**驗簽與入列**

1. 讀 **raw body**（`io.ReadAll`）；驗簽前**不得** `json.Unmarshal` 覆蓋或丟棄 raw bytes。
2. `HMAC-SHA256(XERO_WEBHOOK_KEY, rawBody)` → base64，與 `x-xero-signature` 以 **constant-time** 比較（`hmac.Equal`）。
3. 通過後才 `json.Unmarshal`；Xero event 無 `eventId`，去重鍵固定為 `resourceId` + `eventDate`（毫秒，格式 `resourceId_eventDateUnixMilli`），重複事件**不得**重複入列；跨 tenant 不加 tenant 維度（`resourceId` 為 Xero GUID，全域唯一）。`event_id` 長度：GUID 36 + `_` + 13 位毫秒 = 50，安全落在 `varchar(64)`；若日後 `xero_id` 改用非 GUID 格式，須先放寬欄位（新開 migration，不改舊檔）。
4. 立即回 200，再把事件寫入 `webhook_events` 與 `sync_jobs`；處理太慢會被 Xero 停用 webhook。
5. webhook 只決定「重同步什麼」（entity + xero_id），抓取與寫入一律呼叫 `sync.Run` 或 `sync.RunBatch`。
6. 任一 `eventDateUtc` 解析失敗 → **整批**回 `400`，不部分入列。
7. 入列失敗（`webhook_events`／`sync_jobs` 寫入錯誤）→ 回 `500`，刻意讓 Xero 重送以避免遺失；此為第 4 點「先回 200」的明文例外。

### 7.0 Sync Job Queue（取代 Webhook Buffer）

**問題**：同一個 entry（如 Invoice A）短時間內可能觸發多個 webhook event（建立、更新、付款）。如果每個 event 都立即呼叫 API，會浪費配額。

**解法**：webhook handler 只做入列（`sync_jobs`），由背景 `SyncJobQueue` 定期 pull 並批量處理。

```
收到 event (inv-A) ─┐
收到 event (inv-B) ─┤
收到 event (inv-A) ─┼─► sync_jobs 去重入列（UNIQUE KEY: tenant_id, entity, xero_id）
收到 event (inv-C) ─┘    │
                          ▼
                   SyncJobQueue 背景 poll（忙輪詢 + 空閒等待）
                          │
                          ▼
                   按 (tenant, entity) 分組
                          │
                          ├─ reason=webhook:status:* → MarkStatus（只改 status，不呼叫 Xero）
                          │
                          ▼
                   支援 IDs: GET /Invoices?IDs=inv-A,inv-B（1 次 API，缺 ID 逐筆補抓）
                   不支援 IDs: GET /CreditNotes/{id}（逐筆）
                          │
                          ▼
                   寫入資料 → finishJob（同交易補 processed_at + 刪 sync_jobs）
                              失敗則插入 failed_sync_jobs
```

**狀態事件（不重抓）**：credit note 與 payment 的 webhook 帶 `data.Status`，`parseTargets` 會把 `CREDITNOTE` 的 `DELETED`／`VOIDED` 與 `PAYMENT` 的 `DELETED` 轉成 `webhook:status:<STATUS>` reason。Queue 看到此前綴直接 `store.MarkStatus`（只 UPDATE `status` / `synced_at`，找不到列 no-op），**不呼叫 Xero**。invoice 事件沒有 `data`，一律維持重抓。

**processed_at**：`finishJob` 在同一交易內把對應 `webhook_events.processed_at` 補上（條件 `received_at <= job.enqueued_at`）；狀態 job 與一般 job 共用，失敗 job 不標記。

**SyncJobQueue 設計**

單一背景 goroutine 持續 poll `sync_jobs`，有數據時處理完立即 pull 下一批（不等待），無數據時等待 `SYNC_JOB_POLL_INTERVAL` 後再試。

```go
// pkg/handler/sync_queue.go
type SyncJobQueue struct {
    runner       *pkgsync.Runner
    store        *store.Store
    batchSize    int           // 每次 poll 上限（預設 100）
    pollInterval time.Duration // 佇列為空時的等待間隔（預設 5000ms）
    baseCtx      context.Context
    // ...
}
```

**各端點策略**

| 端點 | 策略 | 說明 |
|------|------|------|
| `/Invoices` | ✅ RunBatch 批量 | 支援 `IDs`，`GET /Invoices?IDs=uuid1,uuid2,...&Statuses=...`；缺 ID 逐筆 single get，404 → `DELETED` |
| `/Contacts` | ✅ RunBatch 批量 | 支援 `IDs`，`GET /Contacts?IDs=uuid1,uuid2,...&includeArchived=true`；缺 ID 只 Warn |
| `/CreditNotes` | ✅ RunSingle 逐筆 | 不支援 `IDs`，`GET /CreditNotes/{id}`；404 → `DELETED` |
| `/Payments` | ✅ RunSingle 逐筆 | 不支援 `IDs`，`GET /Payments/{id}`；404 → `DELETED` |
| `/Accounts` | ✅ RunSingle 逐筆 | 不支援 `IDs`，`GET /Accounts/{id}` |

**失敗處理**

失敗的 job 會從 `sync_jobs` 刪除，並插入獨立的 `failed_sync_jobs` 表（`last_error`、`failed_at`）：

- `RunBatch` 失敗：整組 job 刪除，插入 `failed_sync_jobs`，記錄錯誤訊息
- `RunSingle` 失敗：單筆 job 刪除，插入 `failed_sync_jobs`，記錄錯誤訊息
- `sync_jobs` 永遠只包含 `status = 'pending'` 的 job，新的 webhook 事件可以正常 INSERT
- `running`／`done`／`failed`／`processing` 均為保留列舉，**目前不會寫入**；狀態 API 只會看到 pending
- 失敗的 job 不自動重試，可由 cron 增量補抓或從 `failed_sync_jobs` 手動重試
- **revive 競態（任務 12a，已修正 2026-12-02）**：`sync_jobs.enqueued_at` 由 DB `UTC_TIMESTAMP(6)` 產生，upsert 復活時刷新；`finishJob`／`markJobFailed` 以 `(id, enqueued_at)` compare-and-delete，若處理期間同資源再收到事件（`enqueued_at` 已變）或已被其他 worker 刪除，則保留 pending、不寫 `failed_sync_jobs`，下一輪重做（同步冪等）；`processed_at` 的上界改用 `enqueued_at`，避免把處理期間新到的事件誤標為已處理。

**配置參數**

| 環境變數 | 說明 | 預設 |
|---------|------|------|
| `SYNC_JOB_BATCH_SIZE` | 每次 poll 拉取的 sync_jobs 上限 | 100 |
| `SYNC_JOB_POLL_INTERVAL` | 佇列為空時的等待間隔（毫秒） | 5000 |

### 7.1 HTTP 路由表面

| 方法 | 路徑 | 用途 | 契約 |
|------|------|------|------|
| `POST` | `/webhook` | Xero 回呼 | HMAC-SHA256 驗簽；成功 `200`、簽章錯 `401`、body 不合法 `400` |
| `GET` | `/health` | 健康檢查 | DB ping 正常 `200`（body `{"status":"ok"}`），異常 `503`（`{"status":"unhealthy"}`） |
| `GET` | `/` | 介紹頁 | 靜態 `text/html`；非 `/` 的未知路徑回 `404` |
| `GET` | `/setup` | Xero App Setup 頁面 | petite-vue SPA，動態載入 `/api/setup/*`；受 Zoho Auth 保護（若啟用），未登入時 302 重導到 `/login` |
| `GET` | `/swagger` | Swagger UI | 靜態 `text/html`，由 CDN 載入 swagger-ui-dist 並讀 `/openapi.json`；受 `SWAGGER_ENABLED` 控制（預設 `false`），關閉時回 `404` |
| `GET` | `/openapi.json` | OpenAPI 文件 | `application/json`；OpenAPI 3.0.3，契約與本節一致；受 `SWAGGER_ENABLED` 控制，關閉時回 `404` |
| `GET` | `/api/setup/config` | Xero App 配置資訊 | 回傳 webhook URL、redirect URI、client ID（根據 request host 動態推演）；公開（不敏感配置），Zoho Auth 啟用時額外回傳 `zoho_redirect_uri` |
| `GET` | `/api/setup/status` | Xero 授權狀態 | 回傳 tenant 清單與授權狀態；受 Zoho Auth 保護（若啟用） |
| `POST` | `/api/auth/xero/start` | 啟動 Xero OAuth | 產生 state 並回傳 authorize URL；受 Zoho Auth 保護（若啟用） |
| `GET` | `/callback` | Xero OAuth 回調 | 接收 Xero 授權碼，交換 token 並寫入 DB，302 重導到 `/setup` |
| `GET` | `/login` | 啟動 Zoho OAuth | 產生 state 並 302 重導到 Zoho 授權頁；僅當 `ZOHO_AUTH_ENABLED=true` 時存在 |
| `GET` | `/oauth/zoho/callback` | Zoho OAuth 回調 | 接收 Zoho 授權碼，驗證 email，設定 session cookie，302 重導到 `/setup`；僅當 `ZOHO_AUTH_ENABLED=true` 時存在 |
| `GET` | `/logout` | 登出 | 清除 session cookie，302 重導到 `/`；僅當 `ZOHO_AUTH_ENABLED=true` 時存在 |
| `GET` | `/api/status/sync` | 同步狀態 | 查詢各 tenant × entity 的 `sync_state`；可選 `tenant`／`entity` 查詢參數過濾；受 Zoho Auth 保護（若啟用） |
| `GET` | `/api/status/jobs` | 同步佇列統計 | 回傳 `sync_jobs` 各狀態計數；實務上只有 `pending` 會非零，`processing`／`failed` 恆為 0（失敗 job 在 `failed_sync_jobs`，不由本端點統計），`total = pending + processing + failed`；受 Zoho Auth 保護（若啟用） |
| `GET` | `/api/status/tenants` | Tenant 狀態 | 合併 tenant 資訊（`auth_status`、`token_expiry`）與 rate limit 快照（`day_limit_remaining` 等）；受 Zoho Auth 保護（若啟用） |
| `GET` | `/api/status/webhooks` | Webhook 事件統計 | 回傳 `webhook_events` 的 pending／processed／total 計數（`processed_at` 為 `NULL` 即 pending）；受 Zoho Auth 保護（若啟用） |

- 本服務端點**只允許** `GET`／`POST`；其他方法（`PUT`／`PATCH`／`DELETE`）一律回 `405 Method Not Allowed`，並帶 `Allow` header 標示允許的方法；未知路徑回 `404`。
- `/health` 只做 `store.Ping`：成功回 JSON `{"status":"ok"}`，失敗先 `slog.Warn` 再回 `{"status":"unhealthy"}`。
- `/api/status/*`、`/api/setup/status` 與 `/api/auth/xero/start` 路由受 Zoho Auth 保護（若 `ZOHO_AUTH_ENABLED=true`）；`/api/setup/config` 為公開的非敏感配置（webhook URL／redirect URI／client ID），不需登入。未啟用時假設部署於內網或反向代理後方；只讀取 DB 狀態，不觸發同步或寫入。
- 此限制只針對本服務提供的端點；呼叫 Xero API 照 Xero 要求（例如註冊 webhook 是 `PUT /webhooks`）。
- 頁面路由（`/`、`/setup`、`/swagger`、`/openapi.json`）一律只允許 `GET`，其他方法回 `405 Method Not Allowed` 並帶 `Allow: GET`。
- `GET /` 是 `ServeMux` 的 catch-all，handler 必須以 `r.URL.Path == "/"` 精確判斷；其餘未知路徑回 `404`，不得回介紹頁。
- 頁面路由由 `pkg/handler/static.go` 的 `StaticHandler` 提供，資產以 `os.DirFS(cfg.WebDir)` 讀取（`WEB_DIR` 環境變數，預設 `web`），或用 `embed.FS` 打包進 binary，**不新增 Go 依賴**。
- `StaticHandler` 先判斷方法再判斷路徑，故未註冊路徑的非 `GET` 請求回 `405`，`GET` 未註冊路徑回 `404`。
- Swagger UI（`swagger-ui-dist@5`）以 jsDelivr CDN 載入：內網無外網時頁面只缺工具，`/openapi.json` 與既有 API 端點不受影響；頁面本身不含認證。
- `/setup` 頁面使用 petite-vue（~6KB CDN），動態載入 `/api/setup/config` 與 `/api/setup/status`，顯示 Xero App 配置資訊與授權狀態；Zoho Auth 啟用時，配置區會額外顯示 `zoho_redirect_uri`（Zoho App 需登錄的 Authorized Redirect URI）。
- Zoho Auth Gate 為選用功能（`ZOHO_AUTH_ENABLED=true` 時啟用），使用 signed cookie（HMAC-SHA256）管理 session，有效期 24 小時。未啟用時所有 API 路由直接放行。

## 8. 環境變數

`.env` 已 gitignore，`.env.example` 只放模板不含真值。**必填變數缺一即 `slog.Error` + `os.Exit(1)`，禁止半啟動**；選用變數帶預設值，若已設定則驗格式（正整數或列舉值，如 `LOG_LEVEL`）。

| 變數 | 說明 |
|------|------|
| `XERO_CLIENT_ID` | Xero app client id |
| `XERO_CLIENT_SECRET` | Xero app client secret |
| `XERO_REDIRECT_URI` | 必須 `http://localhost:{port}/callback`，port 3000–9000 |
| `XERO_WEBHOOK_KEY` | webhook signing key（HMAC-SHA256 驗簽） |
| `XERO_TOKEN_ENC_KEY` | 32 bytes base64（AES-256-GCM 金鑰） |
| `MYSQL_DSN` | 例：`user:pass@tcp(host:port)/dbname?parseTime=true&loc=UTC`；必須含 `parseTime=true`、`loc=UTC`，且不可開 `clientFoundRows`；啟動時驗證，缺一即 exit |
| `SYNC_CRON` | cron 表示式，例：`0 */2 * * *` |
| `HTTP_ADDR` | `serve` 監聽位址，例：`:8080` |
| `XERO_DAILY_CALL_LIMIT` | 選用；每 tenant 每日呼叫上限，未設定時採 `pkg/config` 內建預設（**禁**硬編碼在限流器） |
| `SYNC_JOB_BATCH_SIZE` | 選用；sync job queue 每次 poll 上限，未設定時預設 100 |
| `SYNC_JOB_POLL_INTERVAL` | 選用；sync job queue 佇列為空時的等待間隔（毫秒），未設定時預設 5000 |
| `LOG_LEVEL` | 選用；日誌等級 `debug`／`info`／`warn`／`error`（大小寫不敏感），未設定時預設 `info`；非法值啟動即報錯 |
| `SWAGGER_ENABLED` | 選用；是否開放 `/swagger` 與 `/openapi.json`（`"true"` / `"false"`，大小寫不敏感），未設定時預設 `false`；關閉時兩路由回 `404` |
| `WEB_DIR` | 選用；靜態檔案目錄路徑，未設定時預設 `web`；部署時可指定絕對路徑或相對路徑 |
| `ZOHO_AUTH_ENABLED` | 選用；是否啟用 Zoho Auth Gate 保護敏感路由（`"true"` / `"false"`，大小寫不敏感），未設定時預設 `false`；啟用時需同時設定 `ZOHO_CLIENT_ID`、`ZOHO_CLIENT_SECRET`、`ZOHO_SESSION_SECRET` |
| `ZOHO_CLIENT_ID` | `ZOHO_AUTH_ENABLED=true` 時必填；Zoho OAuth Client ID |
| `ZOHO_CLIENT_SECRET` | `ZOHO_AUTH_ENABLED=true` 時必填；Zoho OAuth Client Secret |
| `ZOHO_ACCOUNTS_DOMAIN` | 選用；Zoho Accounts domain，未設定時預設 `accounts.zoho.com`；支援 `.com.cn`/`.eu`/`.in`/`.com.au` 等區域 |
| `ZOHO_ALLOWED_DOMAINS` | 選用；允許登入的 email domain 清單（逗號分隔），未設定時允許任何已認證的 Zoho 使用者 |
| `ZOHO_SESSION_SECRET` | `ZOHO_AUTH_ENABLED=true` 時必填；32 bytes base64（session cookie HMAC-SHA256 簽名金鑰） |

新增變數固定三步：`pkg/config` 讀取並驗證 → 補 `.env.example` → 更新本文件。

## 9. 指令與固定順序

```bash
go build -o xero-mirror.exe .            # 唯一 binary
go run . sync --month 2026-05            # 回補/重跑單月（不推進 cursor）
go run . sync                            # 依 cursor 增量（全部 active tenant）
go run . sync --entity payments          # 只同步指定實體（contacts|accounts|invoices|creditnotes|payments）
go run . serve                           # cron + webhook 常駐
go run . auth                            # 一次性授權（token 落地 MySQL）
go fmt ./... && go vet ./...             # 提交前必跑
go test ./...                            # 全套（無 DB／憑證時整合測試 SKIP）
go test ./pkg/sync -run TestRunBatch -v  # 單一模組 / 單一測試

# 需要 DB 的整合測試：測試 MySQL（host port 13315，拋棄式）
docker compose -f docker-compose.test.yml up -d
TEST_MYSQL_DSN="root:root@tcp(127.0.0.1:13315)/xero_mirror_test?parseTime=true&loc=UTC" \
  go test ./... -count=1
docker compose -f docker-compose.test.yml down
```

Migration 已 `//go:embed` 進 binary（stdlib，無額外依賴）：`sync`／`serve`／`auth` 任一 subcommand 啟動、連上 MySQL 後**自動套用**，不需要再手動以 mysql 客戶端載入 SQL 檔。

變更順序固定，不得跳步：**改 `pkg/store/migrations/*.sql` → `go build` → 跑任一 subcommand 觸發 migrate → `go test`**。

- **`sync` 語意**：無 `--month` 與 cron 同走 `Runner.RunAllIncremental`；`--month YYYY-MM` 走 `Runner.RunAllMonth`；`--entity NAME`（別名見 `pkg/sync.ParseEntity`）改走 `Runner.RunEntityIncremental`／`Runner.RunEntityMonth`，只跑指定實體。月度回補**不推進** `sync_state.cursor_time`（`Batch.Cursor = nil`，見 §3 規則 6）。部分 tenant 失敗只 `slog.Warn` 並續跑，最後回 `同步失敗 N 個 tenant`，subcommand 以 exit 1 結束；cron 對同一個錯誤只 Warn，不中斷排程。
- 回滾：人工執行對應 `.down.sql`，並刪掉 `schema_migrations` 裡該版本那一列（程式不自動跑 down）。
- 建置與單元測試可在 host 直接跑；需要 DB 的整合測試走 `docker compose -f docker-compose.test.yml up -d`（測試 MySQL 不保留資料），DSN 以 `TEST_MYSQL_DSN` 傳入。
- migration 與 `pkg/store` 對應的 SQL 修改要同一 commit；commit 前看 `git status`，用 Conventional Commits。
- **graceful shutdown（`serve`）**：收到 `SIGINT`／`SIGTERM`（`main.go` 以 `signal.NotifyContext` 取消 root ctx）後，`commands.go` 的 `serveDeps.shutdown` 依固定順序關閉，單步失敗只 `slog.Warn` 續行、不中斷後續步驟。關機流程自建 `context.WithTimeout(context.Background(), 30s)`（常數 `shutdownTimeout`，**總上限**、各步共用同一預算），不依賴已被信號取消的 root ctx，因此等待必定有上限：
  1. **context 生命週期**：`runServe` 建立兩條獨立於 signal ctx、派生自 `context.Background()` 的 context —— `cronCtx`（cron 同步用）與 `queueCtx`（`SyncJobQueue` 的 `baseCtx`，poll 用）。signal ctx 取消只觸發關機流程，不會連帶讓在飛同步或最後 poll 立刻失效；兩者皆 `defer cancel` 防洩漏，並由 shutdown 路徑掌控實際取消時機。
  2. `cron.Stop()`：停止排新 job。robfig/cron v3 的 `Stop()` 回傳一個 `context.Context`，會在所有執行中 job 結束時 done；服務在 30 秒總預算內 `select` 等待，**逾時才呼叫 `cancelCron()`** 取消 cronCtx，讓仍在飛的 cron／HTTP／DB 呼叫收斂後繼續關機（job 及時結束則不取消）。
  3. `http.Server.Shutdown(shutdownCtx)`：停止接收新連線並讓進行中請求收尾，等待受 30 秒總預算約束。
  4. `SyncJobQueue.Shutdown(shutdownCtx)`：等待當前處理中的 job 完成（或逾時）；**此時 `queueCtx` 尚未取消**，處理中的同步仍有效，此步不得被前一步的錯誤跳過。處理完成（或等待逾時）後才取消 `queueCtx`。
  5. `*sql.DB.Close()`：關閉連線池。
- **cron 重疊防護（M1）**：cron 以 `cron.New(cron.WithChain(cron.SkipIfStillRunning(cron.DefaultLogger)))` 建立；上一輪 `runCronSync` 還在執行時，到點的下一輪直接跳過（記 logger 訊息），避免長同步與下一輪重疊、互相踩到 `sync_state` 水位。
- **cron 同步語意（`runCronSync`）**：cron 回呼只負責 `slog.Info("cron sync started")` 後呼叫 `sync.Runner.RunAllIncremental`，不再自行列 tenant 或另寫同步流程；失敗只 `slog.Warn("cron sync not all successful", "err", err)`，不讓排程中斷。`RunAllIncremental` 先用 `store.ListTenants` 取 `auth_status = 'active'` 的 tenant（`auth_required` 需重新授權才會再入列），再逐 tenant 呼叫 `sync.RunTenant`；`RunTenant` 依 `Entities()` 固定順序（Invoices、CreditNotes、Payments、Contacts、Accounts）對各實體跑 `RunIncremental`（讀 `sync_state.cursor_time`，無紀錄視為首跑全量）。單一實體失敗只 `slog.Warn` 並續跑，全部實體都失敗 `RunTenant` 才回錯；單一 tenant 失敗同樣 Warn 後續跑下一個 tenant。失敗計數一律以 tenant 為單位（`RunAllMonth` 任一實體失敗即記該 tenant 失敗，錯誤訊息為 `同步失敗 N 個 tenant`）。
- `serve` 的 HTTP server 必須設 `ReadHeaderTimeout`（常數 `readHeaderTimeout`，10 秒），避免無 timeout 的常駐 server；`AddFunc` 回傳 error 視為啟動失敗，不得靜默略過。

## 10. 錯誤處理、日誌與測試

| 主題 | 規則 |
|------|------|
| 錯誤包裝 | 只用 `if err != nil` / `return err` / `fmt.Errorf("同步 invoice: %w", err)`；**禁**自訂 error type／wrapper |
| 非致命錯誤 | `slog.Warn` + 降級續跑；單一 entity 失敗不得讓整輪崩潰；429 以 `slog.Debug`／`Warn` 記錄退避 |
| 致命錯誤 | 缺設定、DB 連不上 → `slog.Error` 後 exit |
| 日誌庫 | 只用 stdlib `log/slog`，**禁** logrus／zap／`log.Printf` |
| 訊息格式 | 英文 + 結構化欄位：`slog.Info("sync completed", "tenant", tenantID, "entity", entity, "count", n)` |
| 敏感資料 | **禁**印 token、client secret、完整 payload；必要時只印 entity／xero_id／筆數 |

命名：縮寫大寫（`tenantID`、`invoiceID`）、環境變數 `UPPER_SNAKE_CASE`、DB 欄位 `snake_case`、常數 PascalCase + iota；註解一律繁體中文，函數註解 ≤ 6 行。

**必測三項**：冪等（同批資料跑兩次結果相同）、續跑（中途失敗後 cursor 可從上次水位續跑）、webhook 簽章錯誤回 `401`。

- Xero 一律 `httptest.Server` mock 並斷言 header（`Authorization`、`Xero-tenant-id`）；`go test ./...` 不得需要真實憑證，需要者 `t.Skip()`；無 DB 時整合測試 `t.Skip()`。
- DB 整合測試用拋棄式測試 MySQL（`docker-compose.test.yml`，host port 13315），DSN 以 `TEST_MYSQL_DSN` 傳入，未設定或連不上即 `t.Skip()`：

  ```bash
  docker compose -f docker-compose.test.yml up -d
  TEST_MYSQL_DSN="root:root@tcp(127.0.0.1:13315)/xero_mirror_test?parseTime=true&loc=UTC" \
    go test ./... -count=1
  docker compose -f docker-compose.test.yml down
  ```
- 每次變更最多 3–5 個案例，既有測試檔只追加；改模組前讀 `doc/modules/<module>.md`，行為／資料表／環境變數變更時同批更新本文件與模組文件，並同步 `doc/plans/2026-11-16-bootstrap.md` 狀態（阻塞標 🔴 並寫原因）。
