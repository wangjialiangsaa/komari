package billing

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
	v1 "github.com/komari-monitor/komari/protocol/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestCycleAtDefaultBoundary(t *testing.T) {
	policy := Policy{ResetDay: 1, Timezone: "Asia/Shanghai"}
	cycle, err := CycleAt(time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), policy)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 7, 31, 16, 0, 0, 0, time.UTC), cycle.Start)
	assert.Equal(t, time.Date(2026, 8, 31, 16, 0, 0, 0, time.UTC), cycle.End)
}

func TestCycleAtCustomDayBeforeBoundary(t *testing.T) {
	policy := Policy{ResetDay: 15, Timezone: "UTC"}
	cycle, err := CycleAt(time.Date(2026, 8, 14, 23, 59, 0, 0, time.UTC), policy)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC), cycle.Start)
	assert.Equal(t, time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC), cycle.End)
}

func TestCycleAtClampsShortMonthsWithoutDrift(t *testing.T) {
	policy := Policy{ResetDay: 31, Timezone: "UTC"}
	cycle, err := CycleAt(time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC), policy)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC), cycle.Start)
	assert.Equal(t, time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC), cycle.End)
}

func TestCycleAtHandlesDST(t *testing.T) {
	if _, err := time.LoadLocation("America/New_York"); err != nil {
		t.Skipf("timezone database unavailable: %v", err)
	}
	policy := Policy{ResetDay: 1, Timezone: "America/New_York"}
	cycle, err := CycleAt(time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC), policy)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 3, 1, 5, 0, 0, 0, time.UTC), cycle.Start)
	assert.Equal(t, time.Date(2026, 4, 1, 4, 0, 0, 0, time.UTC), cycle.End)
}

func TestValidatePolicy(t *testing.T) {
	_, err := ValidatePolicy(0, "UTC")
	require.Error(t, err)
	_, err = ValidatePolicy(32, "UTC")
	require.Error(t, err)
	_, err = ValidatePolicy(1, "not/a-zone")
	require.Error(t, err)
	_, err = ValidatePolicy(31, "UTC")
	require.NoError(t, err)
}

func TestBillableBytes(t *testing.T) {
	assert.Equal(t, int64(30), BillableBytes("up", 30, 70))
	assert.Equal(t, int64(70), BillableBytes("down", 30, 70))
	assert.Equal(t, int64(100), BillableBytes("sum", 30, 70))
	assert.Equal(t, int64(30), BillableBytes("min", 30, 70))
	assert.Equal(t, int64(70), BillableBytes("max", 30, 70))
	assert.Equal(t, int64(70), BillableBytes("unknown", 30, 70))
	assert.Equal(t, int64(0), BillableBytes("sum", -10, -20))
	assert.Equal(t, int64(math.MaxInt64), BillableBytes("sum", math.MaxInt64, 1))
}

func TestUpdateUsageContinuesAcrossCycleReset(t *testing.T) {
	db := newBillingTestDB(t)
	client := models.Client{UUID: "node-a", Name: "Node A", TrafficLimit: 1_000, TrafficLimitType: "sum"}
	require.NoError(t, db.Create(&client).Error)
	usage := models.CurrentTrafficUsage{
		ClientUUID: "node-a", CycleKey: "previous", UploadBytes: 400, DownloadBytes: 500,
		LastTotalUp: 10_000, LastTotalDown: 20_000, LastUptime: 1_000, HasBaseline: true,
	}
	require.NoError(t, db.Create(&usage).Error)

	cycle := Cycle{Key: "current"}
	report := trafficReport("node-a", 10_120, 20_080, 1_060)
	require.NoError(t, updateUsage(db, cycle, report))

	var got models.CurrentTrafficUsage
	require.NoError(t, db.First(&got, "client_uuid = ?", "node-a").Error)
	assert.Equal(t, "current", got.CycleKey)
	assert.Equal(t, int64(520), got.UploadBytes)
	assert.Equal(t, int64(580), got.DownloadBytes)
}

func TestUpdateUsageDoesNotDoubleChargeRetry(t *testing.T) {
	db := newBillingTestDB(t)
	require.NoError(t, db.Create(&models.Client{UUID: "node-a", TrafficLimitType: "max"}).Error)
	require.NoError(t, db.Create(&models.CurrentTrafficUsage{
		ClientUUID: "node-a", CycleKey: "current", UploadBytes: 50, DownloadBytes: 70,
		LastTotalUp: 1_000, LastTotalDown: 2_000, LastUptime: 100, HasBaseline: true,
	}).Error)

	report := trafficReport("node-a", 1_100, 2_200, 110)
	require.NoError(t, updateUsage(db, Cycle{Key: "current"}, report))
	require.NoError(t, updateUsage(db, Cycle{Key: "current"}, report))

	var got models.CurrentTrafficUsage
	require.NoError(t, db.First(&got, "client_uuid = ?", "node-a").Error)
	assert.Equal(t, int64(150), got.UploadBytes)
	assert.Equal(t, int64(270), got.DownloadBytes)
}

func TestUpdateUsageRebaselinesAgentRestartAndCounterReset(t *testing.T) {
	tests := []struct {
		name   string
		report v1.Report
	}{
		{name: "agent restart", report: trafficReport("node-a", 100, 200, 10)},
		{name: "counter reset with monotonic uptime", report: trafficReport("node-a", 100, 200, 1_100)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newBillingTestDB(t)
			require.NoError(t, db.Create(&models.Client{UUID: "node-a", TrafficLimitType: "max"}).Error)
			require.NoError(t, db.Create(&models.CurrentTrafficUsage{
				ClientUUID: "node-a", CycleKey: "current", UploadBytes: 400, DownloadBytes: 500,
				LastTotalUp: 10_000, LastTotalDown: 20_000, LastUptime: 1_000, HasBaseline: true,
			}).Error)

			require.NoError(t, updateUsage(db, Cycle{Key: "current"}, tt.report))
			var got models.CurrentTrafficUsage
			require.NoError(t, db.First(&got, "client_uuid = ?", "node-a").Error)
			assert.Equal(t, int64(400), got.UploadBytes)
			assert.Equal(t, int64(500), got.DownloadBytes)
			assert.Equal(t, tt.report.Network.TotalUp, got.LastTotalUp)
			assert.Equal(t, tt.report.Network.TotalDown, got.LastTotalDown)
		})
	}
}

func TestEnsureActiveCycleArchivesExactlyOnceAndKeepsBaselines(t *testing.T) {
	db := newBillingTestDB(t)
	oldCycle := Cycle{
		Key: "old", Start: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		End: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), ResetDay: 1, Timezone: "UTC",
	}
	newCycle := Cycle{
		Key: "new", Start: oldCycle.End, End: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		ResetDay: 1, Timezone: "UTC",
	}
	require.NoError(t, ensureCycleRow(db, oldCycle))
	require.NoError(t, db.Create(&models.TrafficBillingState{ID: 1, CycleKey: oldCycle.Key}).Error)
	require.NoError(t, db.Create(&models.CurrentTrafficUsage{
		ClientUUID: "node-a", ClientName: "Node A", CycleKey: oldCycle.Key,
		UploadBytes: 400, DownloadBytes: 700, LastTotalUp: 10_000, LastTotalDown: 20_000,
		LastUptime: 900, HasBaseline: true, TrafficLimit: 1_000, LimitType: "sum",
	}).Error)

	now := newCycle.Start.Add(time.Minute)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return ensureActiveCycle(tx, newCycle, now)
	}))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return ensureActiveCycle(tx, newCycle, now.Add(time.Minute))
	}))

	var archives []models.MonthlyTrafficArchive
	require.NoError(t, db.Find(&archives).Error)
	require.Len(t, archives, 1)
	assert.Equal(t, int64(1_100), archives[0].BillableBytes)
	assert.True(t, archives[0].Exceeded)

	var got models.CurrentTrafficUsage
	require.NoError(t, db.First(&got, "client_uuid = ?", "node-a").Error)
	assert.Equal(t, newCycle.Key, got.CycleKey)
	assert.Zero(t, got.UploadBytes)
	assert.Zero(t, got.DownloadBytes)
	assert.Equal(t, int64(10_000), got.LastTotalUp)
	assert.Equal(t, int64(20_000), got.LastTotalDown)
	assert.Equal(t, int64(900), got.LastUptime)
}

func TestEnsureActiveCycleRollsBackArchiveOnFailure(t *testing.T) {
	db := newBillingTestDB(t)
	oldCycle := Cycle{
		Key: "old", Start: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		End: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), ResetDay: 1, Timezone: "UTC",
	}
	newCycle := Cycle{Key: "new", Start: oldCycle.End, End: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), ResetDay: 1, Timezone: "UTC"}
	require.NoError(t, ensureCycleRow(db, oldCycle))
	require.NoError(t, db.Create(&models.TrafficBillingState{ID: 1, CycleKey: oldCycle.Key}).Error)
	require.NoError(t, db.Create(&models.CurrentTrafficUsage{ClientUUID: "node-a", CycleKey: oldCycle.Key, UploadBytes: 10}).Error)
	injected := errors.New("injected failure")
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("billing_test:fail_state_update", func(tx *gorm.DB) {
		if tx.Statement.Table == "traffic_billing_states" {
			tx.AddError(injected)
		}
	}))

	err := db.Transaction(func(tx *gorm.DB) error {
		return ensureActiveCycle(tx, newCycle, newCycle.Start)
	})
	require.ErrorIs(t, err, injected)

	var count int64
	require.NoError(t, db.Model(&models.MonthlyTrafficArchive{}).Count(&count).Error)
	assert.Zero(t, count)
	var state models.TrafficBillingState
	require.NoError(t, db.First(&state, 1).Error)
	assert.Equal(t, oldCycle.Key, state.CycleKey)
	var usage models.CurrentTrafficUsage
	require.NoError(t, db.First(&usage, "client_uuid = ?", "node-a").Error)
	assert.Equal(t, oldCycle.Key, usage.CycleKey)
	assert.Equal(t, int64(10), usage.UploadBytes)
}

func TestListArchivesPaginationAndFilters(t *testing.T) {
	db := newBillingTestDB(t)
	rows := []models.MonthlyTrafficArchive{
		{ClientUUID: "node-a", CycleKey: "c1", PeriodStart: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)},
		{ClientUUID: "node-a", CycleKey: "c2", PeriodStart: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)},
		{ClientUUID: "node-b", CycleKey: "c2", PeriodStart: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)},
	}
	require.NoError(t, db.Create(&rows).Error)

	query := db.Model(&models.MonthlyTrafficArchive{}).Where("client_uuid = ?", "node-a")
	var total int64
	require.NoError(t, query.Count(&total).Error)
	var got []models.MonthlyTrafficArchive
	require.NoError(t, query.Order("period_start DESC").Limit(1).Find(&got).Error)
	assert.Equal(t, int64(2), total)
	require.Len(t, got, 1)
	assert.Equal(t, "c2", got[0].CycleKey)
}

func newBillingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + t.Name() + "?mode=memory&cache=shared&_foreign_keys=1"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&models.Client{},
		&models.TrafficBillingCycle{},
		&models.TrafficBillingState{},
		&models.CurrentTrafficUsage{},
		&models.MonthlyTrafficArchive{},
	))
	return db
}

func trafficReport(uuid string, up, down, uptime int64) v1.Report {
	return v1.Report{
		UUID: uuid, Uptime: uptime,
		Network:   v1.NetworkReport{TotalUp: up, TotalDown: down},
		UpdatedAt: time.Now().UTC(),
	}
}
