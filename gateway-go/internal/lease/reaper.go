package lease

import (
	"context"
	"log"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

const staleMessage = "worker 失联，任务租约过期"

// ReapStaleTasks 扫描 RUNNING 但租约已消失的任务，标记为 FAILED。
func ReapStaleTasks(ctx context.Context, db *gorm.DB, rdb *redis.Client) (int, error) {
	var tasks []model.ReviewTask
	if err := db.WithContext(ctx).
		Where("status = ?", model.TaskRunning).
		Find(&tasks).Error; err != nil {
		return 0, err
	}

	reaped := 0
	for _, t := range tasks {
		if IsAlive(ctx, rdb, t.ID) {
			continue
		}
		res := db.WithContext(ctx).
			Model(&model.ReviewTask{}).
			Where("id = ? AND status = ?", t.ID, model.TaskRunning).
			Updates(map[string]any{
				"status":        model.TaskFailed,
				"error_message": staleMessage,
				"finished_at":   time.Now(),
			})
		if res.Error != nil {
			log.Printf("[reaper] 标记任务 %d 失败出错: %v", t.ID, res.Error)
			continue
		}
		reaped += int(res.RowsAffected)
	}
	return reaped, nil
}

// StartReaper 启动周期性僵尸任务回收协程。
func StartReaper(ctx context.Context, db *gorm.DB, rdb *redis.Client, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n, err := ReapStaleTasks(ctx, db, rdb); err != nil {
					log.Printf("[reaper] 扫描僵尸任务失败: %v", err)
				} else if n > 0 {
					log.Printf("[reaper] 已回收 %d 个僵尸任务", n)
				}
			}
		}
	}()
}
