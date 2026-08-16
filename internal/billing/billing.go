package billing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/metricstore"
	v1 "github.com/komari-monitor/komari/protocol/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	DefaultResetDay = 1
	DefaultTimezone = "Asia/Shanghai"
)

var cycleGate sync.RWMutex

// Policy describes the configured monthly boundary.
type Policy struct {
	ResetDay int    `json:"reset_day"`
	Timezone string `json:"timezone"`
}

// Cycle is a half-open [Start, End) monthly billing period.
type Cycle struct {
	Key      string    `json:"cycle_key"`
	Start    time.Time `json:"period_start"`
	End      time.Time `json:"period_end"`
	ResetDay int       `json:"reset_day"`
	Timezone string    `json:"timezone"`
}

// Usage is returned to notifications and management APIs.
type Usage struct {
	CycleKey      string `json:"cycle_key"`
	UploadBytes   int64  `json:"upload_bytes"`
	DownloadBytes int64  `json:"download_bytes"`
}

func LoadPolicy() (Policy, error) {
	day, err := config.GetAs[int](config.BillingResetDayKey, DefaultResetDay)
	if err != nil {
		return Policy{}, err
	}
	zone, err := config.GetAs[string](config.BillingTimezoneKey, DefaultTimezone)
	if err != nil {
		return Policy{}, err
	}
	return ValidatePolicy(day, zone)
}

func ValidatePolicy(day int, timezone string) (Policy, error) {
	if day < 1 || day > 31 {
		return Policy{}, fmt.Errorf("billing_reset_day must be between 1 and 31")
	}
	timezone = strings.TrimSpace(timezone)
	if timezone == "" {
		return Policy{}, fmt.Errorf("billing_timezone is required")
	}
	if _, err := time.LoadLocation(timezone); err != nil {
		return Policy{}, fmt.Errorf("billing_timezone must be a valid IANA timezone: %w", err)
	}
	return Policy{ResetDay: day, Timezone: timezone}, nil
}

func CycleAt(now time.Time, policy Policy) (Cycle, error) {
	loc, err := time.LoadLocation(policy.Timezone)
	if err != nil {
		return Cycle{}, err
	}
	localNow := now.In(loc)
	startYear, startMonth := localNow.Year(), localNow.Month()
	start := boundary(startYear, startMonth, policy.ResetDay, loc)
	if localNow.Before(start) {
		startYear, startMonth = adjacentMonth(startYear, startMonth, -1)
		start = boundary(startYear, startMonth, policy.ResetDay, loc)
	}
	nextYear, nextMonth := adjacentMonth(startYear, startMonth, 1)
	next := boundary(nextYear, nextMonth, policy.ResetDay, loc)
	return Cycle{
		Key:      cycleKey(start, policy),
		Start:    start.UTC(),
		End:      next.UTC(),
		ResetDay: policy.ResetDay,
		Timezone: policy.Timezone,
	}, nil
}

func boundary(year int, month time.Month, day int, loc *time.Location) time.Time {
	lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, loc).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(year, month, day, 0, 0, 0, 0, loc)
}

func adjacentMonth(year int, month time.Month, delta int) (int, time.Month) {
	anchor := time.Date(year, month, 15, 12, 0, 0, 0, time.UTC).AddDate(0, delta, 0)
	return anchor.Year(), anchor.Month()
}

func cycleKey(start time.Time, policy Policy) string {
	return start.In(start.Location()).Format("20060102T150405Z0700") + "-d" + strconv.Itoa(policy.ResetDay) + "-" + policy.Timezone
}

func BillableBytes(limitType string, up, down int64) int64 {
	if up < 0 {
		up = 0
	}
	if down < 0 {
		down = 0
	}
	switch strings.ToLower(strings.TrimSpace(limitType)) {
	case "up":
		return up
	case "down":
		return down
	case "sum":
		if up > math.MaxInt64-down {
			return math.MaxInt64
		}
		return up + down
	case "min":
		if up < down {
			return up
		}
		return down
	default:
		if up > down {
			return up
		}
		return down
	}
}

// RecordReport updates the authoritative billing counter and then persists the
// monitoring sample while holding the shared cycle gate. If metric persistence
// fails, retrying the same agent totals produces a zero billing delta.
func RecordReport(ctx context.Context, report v1.Report) (v1.Report, error) {
	cycleGate.RLock()
	defer cycleGate.RUnlock()

	policy, err := LoadPolicy()
	if err != nil {
		return v1.Report{}, err
	}
	cycle, err := CycleAt(report.UpdatedAt, policy)
	if err != nil {
		return v1.Report{}, err
	}
	db := dbcore.GetDBInstance()
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := ensureActiveCycle(tx, cycle, report.UpdatedAt.UTC()); err != nil {
			return err
		}
		return updateUsage(tx, cycle, report)
	})
	if err != nil {
		return v1.Report{}, err
	}
	saved, err := metricstore.WriteReport(ctx, report)
	if err != nil {
		return v1.Report{}, err
	}
	return saved, nil
}

// CheckAndReset catches up after restarts and switches the active cycle exactly
// once. The metric batch is flushed before acquiring the exclusive gate so all
// reports accepted before the handoff are durable.
func CheckAndReset(ctx context.Context) error {
	if err := metricstore.FlushReportBatch(ctx); err != nil {
		return fmt.Errorf("flush report batch before billing rollover: %w", err)
	}
	cycleGate.Lock()
	defer cycleGate.Unlock()

	policy, err := LoadPolicy()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	cycle, err := CycleAt(now, policy)
	if err != nil {
		return err
	}
	return dbcore.GetDBInstance().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return ensureActiveCycle(tx, cycle, now)
	})
}

func ensureActiveCycle(tx *gorm.DB, desired Cycle, now time.Time) error {
	var state models.TrafficBillingState
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&state, 1).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return initializeCycle(tx, desired, now)
	}
	if err != nil {
		return err
	}
	if state.CycleKey == desired.Key {
		return ensureCycleRow(tx, desired)
	}
	if err := archiveCurrentCycle(tx, state.CycleKey, now); err != nil {
		return err
	}
	if err := ensureCycleRow(tx, desired); err != nil {
		return err
	}
	if err := tx.Model(&models.CurrentTrafficUsage{}).
		Where("cycle_key = ?", state.CycleKey).
		Updates(map[string]any{
			"cycle_key": desired.Key, "upload_bytes": 0, "download_bytes": 0,
		}).Error; err != nil {
		return err
	}
	return tx.Model(&state).Updates(map[string]any{"cycle_key": desired.Key, "updated_at": now}).Error
}

func initializeCycle(tx *gorm.DB, cycle Cycle, now time.Time) error {
	if err := ensureCycleRow(tx, cycle); err != nil {
		return err
	}
	return tx.Create(&models.TrafficBillingState{ID: 1, CycleKey: cycle.Key, UpdatedAt: now}).Error
}

func ensureCycleRow(tx *gorm.DB, cycle Cycle) error {
	row := models.TrafficBillingCycle{
		CycleKey: cycle.Key, PeriodStart: cycle.Start, PeriodEnd: cycle.End,
		ResetDay: cycle.ResetDay, Timezone: cycle.Timezone,
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
}

func archiveCurrentCycle(tx *gorm.DB, cycleKey string, now time.Time) error {
	var cycle models.TrafficBillingCycle
	if err := tx.First(&cycle, "cycle_key = ?", cycleKey).Error; err != nil {
		return err
	}
	var usages []models.CurrentTrafficUsage
	if err := tx.Where("cycle_key = ?", cycleKey).Find(&usages).Error; err != nil {
		return err
	}
	archives := make([]models.MonthlyTrafficArchive, 0, len(usages))
	for _, usage := range usages {
		billable := BillableBytes(usage.LimitType, usage.UploadBytes, usage.DownloadBytes)
		archives = append(archives, models.MonthlyTrafficArchive{
			ClientUUID: usage.ClientUUID, ClientName: usage.ClientName, CycleKey: cycleKey,
			PeriodStart: cycle.PeriodStart, PeriodEnd: cycle.PeriodEnd,
			Timezone: cycle.Timezone, ResetDay: cycle.ResetDay,
			UploadBytes: usage.UploadBytes, DownloadBytes: usage.DownloadBytes,
			TrafficLimit: usage.TrafficLimit, LimitType: usage.LimitType,
			BillableBytes: billable, Exceeded: usage.TrafficLimit > 0 && billable >= usage.TrafficLimit,
			ArchivedAt: now,
		})
	}
	if len(archives) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&archives).Error; err != nil {
			return err
		}
	}
	return tx.Model(&cycle).Where("completed_at IS NULL").Update("completed_at", now).Error
}

func updateUsage(tx *gorm.DB, cycle Cycle, report v1.Report) error {
	var client models.Client
	if err := tx.Select("uuid", "name", "traffic_limit", "traffic_limit_type").First(&client, "uuid = ?", report.UUID).Error; err != nil {
		return err
	}
	var usage models.CurrentTrafficUsage
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&usage, "client_uuid = ?", report.UUID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		usage = models.CurrentTrafficUsage{
			ClientUUID: report.UUID, CycleKey: cycle.Key,
			ClientName: client.Name, TrafficLimit: client.TrafficLimit, LimitType: client.TrafficLimitType,
		}
		baseline, baselineErr := metricstore.GetLatestTrafficBefore(tx.Statement.Context, []string{report.UUID}, cycle.Start)
		if baselineErr == nil {
			if previous, ok := baseline[report.UUID]; ok {
				usage.UploadBytes = metricstore.TrafficCounterDelta(report.Network.TotalUp, previous.NetTotalUp)
				usage.DownloadBytes = metricstore.TrafficCounterDelta(report.Network.TotalDown, previous.NetTotalDown)
			}
		}
		usage.LastTotalUp = report.Network.TotalUp
		usage.LastTotalDown = report.Network.TotalDown
		usage.LastUptime = report.Uptime
		usage.HasBaseline = true
		return tx.Create(&usage).Error
	}
	if err != nil {
		return err
	}

	upDelta, downDelta := int64(0), int64(0)
	if usage.HasBaseline && report.Uptime >= usage.LastUptime {
		// A lower cumulative counter without a lower uptime is a counter reset or
		// an out-of-order retry. Treat that direction as a new baseline rather
		// than charging the post-reset absolute value as fresh traffic.
		if report.Network.TotalUp >= usage.LastTotalUp {
			upDelta = metricstore.TrafficCounterDelta(report.Network.TotalUp, usage.LastTotalUp)
		}
		if report.Network.TotalDown >= usage.LastTotalDown {
			downDelta = metricstore.TrafficCounterDelta(report.Network.TotalDown, usage.LastTotalDown)
		}
	}
	return tx.Model(&usage).Updates(map[string]any{
		"cycle_key":      cycle.Key,
		"upload_bytes":   gorm.Expr("upload_bytes + ?", upDelta),
		"download_bytes": gorm.Expr("download_bytes + ?", downDelta),
		"last_total_up":  report.Network.TotalUp, "last_total_down": report.Network.TotalDown,
		"last_uptime": report.Uptime, "has_baseline": true,
		"client_name": client.Name, "traffic_limit": client.TrafficLimit, "limit_type": client.TrafficLimitType,
	}).Error
}

func GetCurrentUsage(ctx context.Context, clientUUID string) (Usage, error) {
	var usage models.CurrentTrafficUsage
	err := dbcore.GetDBInstance().WithContext(ctx).First(&usage, "client_uuid = ?", clientUUID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Usage{}, nil
	}
	return Usage{CycleKey: usage.CycleKey, UploadBytes: usage.UploadBytes, DownloadBytes: usage.DownloadBytes}, err
}

func ListArchives(ctx context.Context, clientUUID, cycleKey string, page, limit int) ([]models.MonthlyTrafficArchive, int64, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	query := dbcore.GetDBInstance().WithContext(ctx).Model(&models.MonthlyTrafficArchive{})
	if strings.TrimSpace(clientUUID) != "" {
		query = query.Where("client_uuid = ?", strings.TrimSpace(clientUUID))
	}
	if strings.TrimSpace(cycleKey) != "" {
		query = query.Where("cycle_key = ?", strings.TrimSpace(cycleKey))
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var archives []models.MonthlyTrafficArchive
	err := query.Order("period_start DESC, client_uuid ASC").Offset((page - 1) * limit).Limit(limit).Find(&archives).Error
	return archives, total, err
}
