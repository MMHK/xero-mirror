# 修正 sync_jobs revive／delete-by-id 競態（任務 12a）

> **⚠️ AI 生成聲明**：本文件由 AI 輔助生成，僅供參考。所有內容必須經過**人類 Review + 確認**後才能進入實施階段。未經確認前，不得開始任何開發工作。

**建立日期**: 2026-12-02
**狀態**: 🟢 完成（2026-12-02，review 通過）
**優先級**: High

## 背景與目標

`sync_jobs` 以 `(tenant_id, entity, xero_id)` 唯一鍵去重。目前 `EnqueueSyncJob` 的 upsert 會把重複列復活成 `pending`，但**不更新任何時間戳**；而 `finishJob`／`markJobFailed` 用 `DELETE FROM sync_jobs WHERE id = ?` 無條件刪除。因此若 job 在處理中（已撈出、正在呼叫 Xero）又收到同資源的新 webhook，事件會被 upsert 併回同一列，處理完成後卻被一并刪除 → **遺失一次更新**；`webhook_events.processed_at` 也可能停在 pending，直到下一次事件。

目標：以 `enqueued_at` 做 compare-and-delete，讓「處理期間被復活」的 job 保留在佇列，下一輪重做（同步本身冪等），不遺失事件。

## 任務列表

| # | 任務 | 狀態 | Sub Agent | 備註 |
|---|------|------|-----------|------|
| 1 | migration `0020_add_sync_jobs_enqueued_at`：`sync_jobs` 加 `enqueued_at datetime(6)`（`DEFAULT (UTC_TIMESTAMP(6))`，既有列自動補值） | ✅ 完成 | — | 成對 `.down.sql` 移除欄位 |
| 2 | `pkg/store`：upsert 時寫入／更新 `enqueued_at = UTC_TIMESTAMP(6)`；`selectPendingSyncJobs*` 讀出 `enqueued_at`；`models.SyncJob` 加 `EnqueuedAt` | ✅ 完成 | — | 用 DB `UTC_TIMESTAMP(6)` 避免 session `time_zone` 偏移 |
| 3 | `DeleteSyncJob` 改 compare-and-delete：`WHERE id = ? AND enqueued_at = ?`，回傳是否真的刪除 | ✅ 完成 | — | 簽章改為 `(id int64, enqueuedAt time.Time) (bool, error)` |
| 4 | `pkg/handler/sync_queue.go`：`finishJob`／`markJobFailed` 用 `j.EnqueuedAt` 比對；未刪除（被復活）時保留 pending、不寫 `failed_sync_jobs`，只記 log | ✅ 完成 | — | `MarkWebhookEventsProcessed` 的 `upTo` 改用 `j.EnqueuedAt` |
| 5 | 測試：upsert 復活會更新 `enqueued_at`；DeleteSyncJob 在 `enqueued_at` 已變時回 false 且列仍在；未變時回 true 且列被刪 | ✅ 完成 | — | DB 測試，無 DSN 時 skip |
| 6 | 文件：移除 spec／sync.md／sync-queue.md 的「已知競態（12a，未修）」，改述 compare-and-delete 行為 | ✅ 完成 | — | 三份文件同步 |

## 設計重點

- **時間來源**：`enqueued_at` 一律由 DB `UTC_TIMESTAMP(6)` 產生（insert 與 ON DUPLICATE 皆同），避免 session `time_zone` 與應用端時鐘差異造成比對失準。
- **比對精度**：`EnqueuedAt` 由 `selectPendingSyncJobs` 讀回，值即 DB 內的 `datetime(6)`，以等值比對安全。
- **復活後的處理**：`DELETE` 影響列數為 0 → 代表處理期間有新事件，job 仍在 `pending`；不寫入 `failed_sync_jobs`（不是失敗），下一輪自然重做。
- **事件標記上界**：`MarkWebhookEventsProcessed` 以快照的 `EnqueuedAt` 為 `upTo`，處理期間新到的事件（`received_at` 更晚）不會被誤標。
- **`created_at` 不動**：保留原值，維持佇列以最早事件優先的排序。

## 人類 Review 記錄

| 日期 | 動作 | 備註 |
|------|------|------|
| 2026-12-02 | ✅ 已批准 | 使用者回覆「繼續」，承接先前「需要我接著處理 12a 或 9a」的詢問，執行 12a |

## Review 日誌

| 日期 | Reviewer | 發現 | 處理方式 |
|------|----------|------|----------|
| 2026-12-02 | code-reviewer（第一輪） | 通過；Medium：`enqueued_at`（DB 時鐘）與 `received_at`（應用端時鐘）跨時鐘域比較；Low：log 措辭、`markJobFailed` 缺 `err`、文件需同步三處 | `NOW(6)`／`CURRENT_TIMESTAMP(6)` 全改 `UTC_TIMESTAMP(6)`（migration 用 `DEFAULT (UTC_TIMESTAMP(6))`，MySQL 8.4.13 實測）；log 統一 `sync_job snapshot stale; left pending`；文件已同步 |
| 2026-12-02 | code-reviewer（終檢） | 通過；中（非阻擋）：CAS 隱性依賴 `MYSQL_DSN` 的 `parseTime=true`、`loc=UTC`；低：死碼 `markSyncJobFailedSQL` | `validateMySQLDSN` 增列兩項啟動期檢查與 2 個測試案例；刪除死碼；文件／`.env.example` 補警語 |

## 參考來源

| 主題 | 來源 | 連結 |
|------|------|------|
| 競態描述 | 專案內文件 | `doc/spec.md` §7.0、`doc/modules/sync-queue.md` §4.2 |
| 既有 schema | 專案內 migration | `pkg/store/migrations/0004_create_sync_jobs.up.sql`、`0005_add_sync_jobs_last_error.up.sql` |
| MySQL ON DUPLICATE KEY UPDATE | MySQL 8.4 Reference Manual | https://dev.mysql.com/doc/refman/8.4/en/insert-on-duplicate.html |
| MySQL UTC_TIMESTAMP(6) 與 datetime(6) 精度 | MySQL 8.4 Reference Manual | https://dev.mysql.com/doc/refman/8.4/en/date-and-time-functions.html#function_utc-timestamp |

## 備註

- 任務 9a（void 後 `UpdatedDateUTC` 是否變動）需 dev tenant 實測，未包含在本計畫。
