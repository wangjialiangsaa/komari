package models

import "time"

// TrafficBillingCycle records an immutable billing-period boundary. Times are
// stored in UTC; ResetDay and Timezone preserve the policy used to create it.
type TrafficBillingCycle struct {
	CycleKey    string     `json:"cycle_key" gorm:"type:varchar(96);primaryKey"`
	PeriodStart time.Time  `json:"period_start" gorm:"not null;index"`
	PeriodEnd   time.Time  `json:"period_end" gorm:"not null;index"`
	ResetDay    int        `json:"reset_day" gorm:"not null"`
	Timezone    string     `json:"timezone" gorm:"type:varchar(64);not null"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// TrafficBillingState points at the single active billing cycle.
type TrafficBillingState struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	CycleKey  string    `json:"cycle_key" gorm:"type:varchar(96);not null;index"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CurrentTrafficUsage is the authoritative, resettable usage counter for one
// client. Agent counters are retained across cycle switches as the next delta
// baseline, so a monthly reset never causes a negative value or a spike.
type CurrentTrafficUsage struct {
	ClientUUID    string    `json:"client_uuid" gorm:"type:varchar(36);primaryKey"`
	CycleKey      string    `json:"cycle_key" gorm:"type:varchar(96);not null;index"`
	UploadBytes   int64     `json:"upload_bytes" gorm:"type:bigint;not null;default:0"`
	DownloadBytes int64     `json:"download_bytes" gorm:"type:bigint;not null;default:0"`
	LastTotalUp   int64     `json:"-" gorm:"type:bigint;not null;default:0"`
	LastTotalDown int64     `json:"-" gorm:"type:bigint;not null;default:0"`
	LastUptime    int64     `json:"-" gorm:"type:bigint;not null;default:0"`
	HasBaseline   bool      `json:"-" gorm:"not null;default:false"`
	ClientName    string    `json:"client_name" gorm:"type:varchar(100)"`
	TrafficLimit  int64     `json:"traffic_limit" gorm:"type:bigint;not null;default:0"`
	LimitType     string    `json:"limit_type" gorm:"type:varchar(10);not null;default:'max'"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// MonthlyTrafficArchive is an immutable per-client billing snapshot. The
// composite unique index makes repeated reset attempts idempotent.
type MonthlyTrafficArchive struct {
	ID            uint      `json:"id" gorm:"primaryKey"`
	ClientUUID    string    `json:"client_uuid" gorm:"type:varchar(36);not null;uniqueIndex:idx_billing_archive_client_cycle"`
	ClientName    string    `json:"client_name" gorm:"type:varchar(100)"`
	CycleKey      string    `json:"cycle_key" gorm:"type:varchar(96);not null;uniqueIndex:idx_billing_archive_client_cycle;index"`
	PeriodStart   time.Time `json:"period_start" gorm:"not null;index"`
	PeriodEnd     time.Time `json:"period_end" gorm:"not null;index"`
	Timezone      string    `json:"timezone" gorm:"type:varchar(64);not null"`
	ResetDay      int       `json:"reset_day" gorm:"not null"`
	UploadBytes   int64     `json:"upload_bytes" gorm:"type:bigint;not null;default:0"`
	DownloadBytes int64     `json:"download_bytes" gorm:"type:bigint;not null;default:0"`
	TrafficLimit  int64     `json:"traffic_limit" gorm:"type:bigint;not null;default:0"`
	LimitType     string    `json:"limit_type" gorm:"type:varchar(10);not null;default:'max'"`
	BillableBytes int64     `json:"billable_bytes" gorm:"type:bigint;not null;default:0"`
	Exceeded      bool      `json:"exceeded" gorm:"not null;default:false"`
	ArchivedAt    time.Time `json:"archived_at" gorm:"not null;index"`
}
