// pkg/handler/sync_queue.go：背景 poll sync_jobs 的佇列處理器。
// 持續撈 pending records，按 (tenant_id, entity) 分組後呼叫 Runner 同步，
// 完成刪除 job、失敗移入 failed_sync_jobs。佇列為空時等待 pollInterval 再重試。
package handler

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mmhk/xero-mirror/pkg/store"
	pkgsync "github.com/mmhk/xero-mirror/pkg/sync"
)

// SyncJobQueue 背景 poll sync_jobs pending records 並處理。
type SyncJobQueue struct {
	runner       *pkgsync.Runner
	store        *store.Store
	batchSize    int
	pollInterval time.Duration
	baseCtx      context.Context
	done         chan struct{}
	closeOnce    sync.Once
	mu           sync.Mutex
	closed       bool
}

// NewSyncJobQueue 建立並啟動 queue；ctx 作為背景 goroutine 的基底 context。
func NewSyncJobQueue(ctx context.Context, runner *pkgsync.Runner, store *store.Store, batchSize int, pollInterval time.Duration) *SyncJobQueue {
	q := &SyncJobQueue{
		runner:       runner,
		store:        store,
		batchSize:    batchSize,
		pollInterval: pollInterval,
		baseCtx:      ctx,
		done:         make(chan struct{}),
	}
	go q.loop()
	return q
}

// Shutdown 關閉 queue，等待當前處理完成；ctx 僅用於等待逾時控制。
func (q *SyncJobQueue) Shutdown(ctx context.Context) error {
	q.closeOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		q.mu.Unlock()
	})
	select {
	case <-q.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// loop 是唯一的背景 goroutine：持續 poll 並處理 pending jobs。
func (q *SyncJobQueue) loop() {
	defer close(q.done)
	for {
		if q.isClosed() {
			return
		}
		jobs, err := q.store.GetPendingSyncJobs(q.baseCtx, q.batchSize)
		if err != nil {
			slog.Warn("query pending sync_jobs failed", "err", err)
			if !q.sleep(q.baseCtx, q.pollInterval) {
				return
			}
			continue
		}
		if len(jobs) == 0 {
			if !q.sleep(q.baseCtx, q.pollInterval) {
				return
			}
			continue
		}
		q.processBatch(jobs)
	}
}

// isClosed 檢查 queue 是否已關閉。
func (q *SyncJobQueue) isClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

// sleep 等待指定時間或 context 取消；回傳 true 表示正常醒來，false 表示應結束。
func (q *SyncJobQueue) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// processBatch 把 jobs 按 (tenant_id, entity) 分組後逐組處理。
func (q *SyncJobQueue) processBatch(jobs []store.SyncJob) {
	groups := q.groupJobs(jobs)
	for key, group := range groups {
		if q.isClosed() {
			return
		}
		q.processGroup(key.tenantID, key.entity, group)
	}
}

// groupKey 是分組鍵。
type groupKey struct {
	tenantID string
	entity   string
}

// groupJobs 把 jobs 按 (tenant_id, entity) 分組，維持原順序。
func (q *SyncJobQueue) groupJobs(jobs []store.SyncJob) map[groupKey][]store.SyncJob {
	groups := make(map[groupKey][]store.SyncJob)
	for _, j := range jobs {
		k := groupKey{tenantID: j.TenantID, entity: j.Entity}
		groups[k] = append(groups[k], j)
	}
	return groups
}

// processGroup 處理單一 (tenant_id, entity) 群組；webhook 帶狀態的 job 直接標記，
// 其餘依實體能力分派到批量或逐筆重抓。
func (q *SyncJobQueue) processGroup(tenantID, entity string, jobs []store.SyncJob) {
	remaining := make([]store.SyncJob, 0, len(jobs))
	// 只有支援 MarkStatus 的實體才走狀態分流；其他 reason（即使前綴像 status）落回一般重抓。
	for _, j := range jobs {
		if q.isClosed() {
			return
		}
		if status, ok := statusFromReason(entity, j.Reason); ok {
			q.applyStatus(j, status)
			continue
		}
		remaining = append(remaining, j)
	}
	if len(remaining) == 0 {
		return
	}
	e := pkgsync.Entity(entity)
	if pkgsync.SupportsBatchIDs(e) {
		q.processBatchIDs(tenantID, e, remaining)
		return
	}
	q.processSingles(tenantID, e, remaining)
}

// statusFromReason 解析 "webhook:status:<STATUS>"；依 entity 決定合法狀態：
// CREDIT_NOTES 接受 DELETED / VOIDED，PAYMENTS 只接受 DELETED，其他 entity 一律不支援。
func statusFromReason(entity, reason string) (string, bool) {
	const prefix = "webhook:status:"
	if !strings.HasPrefix(reason, prefix) {
		return "", false
	}
	status := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(reason, prefix)))
	switch entity {
	case string(pkgsync.EntityCreditNotes):
		if status == "DELETED" || status == "VOIDED" {
			return status, true
		}
	case string(pkgsync.EntityPayments):
		if status == "DELETED" {
			return status, true
		}
	}
	return "", false
}

// finishJob 在同一交易內補 processed_at 並以 compare-and-delete 刪除 job。
// 以 job 的 enqueuedAt 為上界，避免把處理期間新到的 webhook 事件一起標記；
// 刪除失敗時不視為錯誤：快照已過期，可能是處理期間被新事件復活，或已被其他 worker 刪除（多實例），
// 一律保留現狀讓下一輪 poll 重新判定。
func (q *SyncJobQueue) finishJob(ctx context.Context, tx *sql.Tx, j store.SyncJob) error {
	if err := q.store.MarkWebhookEventsProcessed(ctx, tx, j.TenantID, j.Entity, j.XeroID, time.Now().UTC(), j.EnqueuedAt); err != nil {
		return err
	}
	deleted, err := q.store.DeleteSyncJob(ctx, tx, j.ID, j.EnqueuedAt)
	if err != nil {
		return err
	}
	if !deleted {
		slog.Info("sync_job snapshot stale; left pending",
			"job_id", j.ID, "tenant", j.TenantID, "entity", j.Entity, "id", j.XeroID)
	}
	return nil
}

// applyStatus 在同一個交易內更新實體狀態、補 processed_at 並刪除 job；不呼叫 Xero。
func (q *SyncJobQueue) applyStatus(j store.SyncJob, status string) {
	err := q.store.WithTx(q.baseCtx, func(tx *sql.Tx) error {
		if err := q.store.MarkStatus(q.baseCtx, tx, j.TenantID, j.Entity, j.XeroID, status, time.Now().UTC()); err != nil {
			return err
		}
		return q.finishJob(q.baseCtx, tx, j)
	})
	if err != nil {
		slog.Warn("apply webhook status failed", "tenant", j.TenantID, "entity", j.Entity, "id", j.XeroID, "err", err)
		q.markJobFailed(j, err.Error())
		return
	}
	slog.Info("webhook status applied", "tenant", j.TenantID, "entity", j.Entity, "id", j.XeroID, "status", status)
}

// processBatchIDs 收集全部 xero_ids 呼叫 RunBatch；成功全部標記 done，失敗全部標記 failed。
func (q *SyncJobQueue) processBatchIDs(tenantID string, entity pkgsync.Entity, jobs []store.SyncJob) {
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.XeroID)
	}
	err := q.runner.RunBatch(q.baseCtx, tenantID, entity, ids)
	if err != nil {
		slog.Warn("batch sync failed", "tenant", tenantID, "entity", entity, "ids", len(ids), "err", err)
		q.markJobsFailed(jobs, err.Error())
		return
	}
	q.markJobsDone(jobs)
}

// processSingles 逐筆呼叫 RunSingle；單一失敗只標記該筆 failed，不中斷其餘。
func (q *SyncJobQueue) processSingles(tenantID string, entity pkgsync.Entity, jobs []store.SyncJob) {
	for _, j := range jobs {
		if q.isClosed() {
			return
		}
		err := q.runner.RunSingle(q.baseCtx, tenantID, entity, j.XeroID)
		if err != nil {
			slog.Warn("single sync failed", "tenant", tenantID, "entity", entity, "id", j.XeroID, "err", err)
			q.markJobFailed(j, err.Error())
			continue
		}
		q.markJobDone(j)
	}
}

// markJobsDone 把整批 jobs 標記為 done。
func (q *SyncJobQueue) markJobsDone(jobs []store.SyncJob) {
	for _, j := range jobs {
		q.markJobDone(j)
	}
}

// markJobDone 補 processed_at 並刪除單一 job（成功處理後不再保留，避免 UNIQUE KEY 擋住新的 INSERT）。
func (q *SyncJobQueue) markJobDone(j store.SyncJob) {
	err := q.store.WithTx(q.baseCtx, func(tx *sql.Tx) error {
		return q.finishJob(q.baseCtx, tx, j)
	})
	if err != nil {
		slog.Warn("finish sync_job failed", "id", j.ID, "err", err)
	}
}

// markJobsFailed 把整批 jobs 標記為 failed。
func (q *SyncJobQueue) markJobsFailed(jobs []store.SyncJob, errMsg string) {
	for _, j := range jobs {
		q.markJobFailed(j, errMsg)
	}
}

// markJobFailed 以 compare-and-delete 刪除單一 job，並插入 failed_sync_jobs 供除錯。
// 若快照已過期（enqueued_at 已變），保留 pending、不寫 failed_sync_jobs：
// 可能是處理期間被新事件復活，或已被其他 worker 刪除（多實例），兩者都不是失敗，下一輪會自然重做。
func (q *SyncJobQueue) markJobFailed(j store.SyncJob, errMsg string) {
	err := q.store.WithTx(q.baseCtx, func(tx *sql.Tx) error {
		deleted, err := q.store.DeleteSyncJob(q.baseCtx, tx, j.ID, j.EnqueuedAt)
		if err != nil {
			return err
		}
		if !deleted {
			slog.Warn("sync_job snapshot stale; left pending",
				"job_id", j.ID, "tenant", j.TenantID, "entity", j.Entity, "id", j.XeroID, "err", errMsg)
			return nil
		}
		return q.store.InsertFailedSyncJob(q.baseCtx, tx, store.FailedSyncJob{
			TenantID:  j.TenantID,
			Entity:    j.Entity,
			XeroID:    j.XeroID,
			Reason:    j.Reason,
			LastError: &errMsg,
			FailedAt:  time.Now().UTC(),
		})
	})
	if err != nil {
		slog.Warn("move to failed_sync_jobs failed", "job_id", j.ID, "err", err)
	}
}
