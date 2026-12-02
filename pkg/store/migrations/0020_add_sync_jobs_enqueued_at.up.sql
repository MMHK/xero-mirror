-- enqueued_at 由應用端以 UTC 讀取並與 received_at（UTC）比較，因此預設值必須是 UTC，
-- 不可用 CURRENT_TIMESTAMP(6)（會跟隨 session time_zone）。
-- MySQL 8.0.13+ 支援運算式預設值，已於本機 MySQL 8.4.13 實測 DEFAULT (UTC_TIMESTAMP(6)) 可用。
ALTER TABLE sync_jobs ADD COLUMN enqueued_at datetime(6) NOT NULL DEFAULT (UTC_TIMESTAMP(6)) AFTER created_at;
