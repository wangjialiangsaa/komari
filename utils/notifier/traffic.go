package notifier

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/database/models"
	messageevent "github.com/komari-monitor/komari/database/models/messageEvent"
	"github.com/komari-monitor/komari/internal/billing"
	"github.com/komari-monitor/komari/internal/config"
	logger "github.com/komari-monitor/komari/utils/log"
	"github.com/komari-monitor/komari/utils/messageSender"
	cache "github.com/patrickmn/go-cache"
)

// trafficCache 用于记录每个客户端已触发的阈值步进，避免重复提醒
// key: "traffic:"+clientUUID, value: int 步进百分比（例如 80, 85, 90 ... 100）
var trafficCache = cache.New(30*24*time.Hour, time.Hour) // 30天缓存，1小时清理

// CheckTraffic 检查各客户端流量使用情况，并在达到阈值和每+5%时提醒一次；100%时额外提醒一次
// 由外部协程每分钟调用一次
func CheckTraffic() {
	cfg, err := config.GetAs[float64](config.TrafficLimitPercentageKey, 80.0)
	if err != nil {
		logger.Error("notifier", "failed to get traffic limit percentage", "error", err)
	}

	if cfg <= 0 {
		return
	}

	// 起始阈值：例如 80%，非5的倍数则从上取整到最近的5的倍数，例如 83->85
	startThreshold := cfg
	if startThreshold < 0 {
		startThreshold = 0
	}
	baseStep := int(math.Ceil(startThreshold/5.0) * 5.0)
	if baseStep > 100 {
		baseStep = 100
	}

	allClients, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return
	}

	for _, c := range allClients {
		if c.TrafficLimit <= 0 {
			continue
		}

		usage, err := billing.GetCurrentUsage(context.Background(), c.UUID)
		if err != nil {
			logger.Error("notifier", "failed to get current billing usage", "client", c.UUID, "error", err)
			continue
		}

		used := billing.BillableBytes(c.TrafficLimitType, usage.UploadBytes, usage.DownloadBytes)
		if used <= 0 {
			continue
		}

		pct := float64(used) / float64(c.TrafficLimit) * 100.0
		if pct < startThreshold {
			continue
		}

		// 当前所在阈值步进（5%的倍数）
		curStep := int(math.Floor(pct/5.0) * 5.0)
		if curStep < baseStep {
			curStep = baseStep
		}
		// if curStep > 100 {
		// 	curStep = 100
		// }

		key := "traffic:" + c.UUID + ":" + usage.CycleKey
		last, _ := trafficCache.Get(key)
		lastStep, _ := last.(int)

		// 修复：当检测到当前进度小于历史记录时，说明流量已重置，将基准归零
		if curStep < lastStep {
			lastStep = 0
		}

		if curStep > lastStep { // 只在进入新步进时提醒一次
			trafficCache.SetDefault(key, curStep)

			msg := fmt.Sprintf("used %d%% (%s / %s), type=%s", curStep, humanBytes(used), humanBytes(c.TrafficLimit), strings.ToLower(c.TrafficLimitType))
			// 发送通知（内部会检查 NotificationEnabled）
			_ = messageSender.SendNotification(models.EventMessage{
				Event:   messageevent.Traffic,
				Clients: []models.Client{c},
				Time:    time.Now().UTC(),
				Emoji:   "⚠️",
				Message: msg,
			})
		}
	}
}

func computeUsedByType(t string, up, down int64) int64 {
	return billing.BillableBytes(t, up, down)
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	// KMGTPE
	prefixes := []string{"K", "M", "G", "T", "P", "E"}
	if exp >= len(prefixes) {
		exp = len(prefixes) - 1
	}
	return fmt.Sprintf("%.2f %sB", float64(b)/float64(div), prefixes[exp])
}
