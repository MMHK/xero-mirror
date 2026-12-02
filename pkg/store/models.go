package store

import "time"

// DB row: xero_tenants；token 只存 AES-256-GCM 密文。
type Tenant struct {
	TenantID        string
	TenantName      string
	AccessTokenEnc  *string
	RefreshTokenEnc *string
	TokenExpiry     *time.Time
	Scopes          *string
	AuthStatus      string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	// Rate limit 快照；舊 tenant 可能還沒有這些資料，故用 pointer。
	DayLimitRemaining       *int
	MinuteLimitRemaining    *int
	AppMinuteLimitRemaining *int
	RateLimitSnapshotAt     *time.Time
}

// RateLimitInfo 是 Xero API 的 rate limit 剩餘配額。
type RateLimitInfo struct {
	DayLimitRemaining       int
	MinuteLimitRemaining    int
	AppMinuteLimitRemaining int
}

// DB row: sync_state；cursor_time 是增量水位，與資料 upsert 同交易提交。
type SyncState struct {
	TenantID   string
	Entity     string
	CursorTime *time.Time
	LastRunAt  *time.Time
	Status     string
	LastError  *string
}

// DB row: webhook_events；event_id 為主鍵，用來去重。
type WebhookEvent struct {
	EventID     string
	TenantID    string
	Entity      string
	XeroID      string
	EventDate   *time.Time
	ReceivedAt  time.Time
	ProcessedAt *time.Time
}

// DB row: sync_jobs；唯一鍵是 (tenant_id, entity, xero_id)。
type SyncJob struct {
	ID         int64
	TenantID   string
	Entity     string
	XeroID     string
	Reason     string
	Status     string
	LastError  *string
	CreatedAt  time.Time
	EnqueuedAt time.Time
	FinishedAt *time.Time
}

// DB row: failed_sync_jobs；儲存失敗的同步任務，供除錯與重試。
type FailedSyncJob struct {
	ID        int64
	TenantID  string
	Entity    string
	XeroID    string
	Reason    string
	LastError *string
	FailedAt  time.Time
}

// DB row: xero_contacts。
type Contact struct {
	TenantID      string
	ContactID     string
	Name          *string
	Status        *string
	AccountNumber *string
	XeroUpdatedAt *time.Time
	SyncedAt      time.Time
}

// DB row: xero_accounts。
type Account struct {
	TenantID      string
	AccountID     string
	Code          *string
	Name          *string
	Type          *string
	Status        *string
	Description   *string
	XeroUpdatedAt *time.Time
	SyncedAt      time.Time
}

// DB row: xero_invoices；金額以字串進出 DECIMAL(18,4)。
type Invoice struct {
	TenantID       string
	InvoiceID      string
	Type           *string
	Number         *string
	Reference      *string
	ContactID      *string
	Status         *string
	Date           *time.Time
	DueDate        *time.Time
	Total          string
	AmountPaid     string
	AmountCredited string
	AmountDue      string
	Currency       *string
	LineItems      []byte
	XeroUpdatedAt  *time.Time
	SyncedAt       time.Time
}

// DB row: xero_credit_notes；結構同 invoice 另加 remaining_credit。
type CreditNote struct {
	TenantID        string
	CreditNoteID    string
	Type            *string
	Number          *string
	Reference       *string
	ContactID       *string
	Status          *string
	Date            *time.Time
	DueDate         *time.Time
	Total           string
	AmountDue       string
	RemainingCredit string
	Currency        *string
	LineItems       []byte
	XeroUpdatedAt   *time.Time
	SyncedAt        time.Time
}

// DB row: xero_payments；金額以字串進出 DECIMAL(18,4)。
type Payment struct {
	TenantID      string
	PaymentID     string
	InvoiceID     *string
	InvoiceNumber *string
	ContactID     *string
	Amount        string
	Date          *time.Time
	Status        *string
	XeroUpdatedAt *time.Time
	SyncedAt      time.Time
}
