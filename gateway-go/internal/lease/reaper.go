package lease

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/queue"
)

const (
	staleMessage   = "worker 失联，任务租约过期（已达最大重试上限）"
	MaxTaskRetries = 2
)

// ReapStaleTasks 扫描 RUNNING 但租约已消失的任务：
// - 未超最大重试次数（MaxTaskRetries）时重置为 PENDING 并重新入队，触发 Python Checkpoint 断点续跑；
// - 达到上限后标记为终态 FAILED，防止坏任务无限循环。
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
		if t.RetryCount < MaxTaskRetries {
			nextRetry := t.RetryCount + 1
			res := db.WithContext(ctx).
				Model(&model.ReviewTask{}).
				Where("id = ? AND status = ? AND retry_count = ?", t.ID, model.TaskRunning, t.RetryCount).
				Updates(map[string]any{
					"status":        model.TaskPending,
					"retry_count":   nextRetry,
					"error_message": fmt.Sprintf("worker 失联，已重置待断点续跑（重试 %d/%d）", nextRetry, MaxTaskRetries),
				})
			if res.Error != nil {
				slog.Warn("重置僵尸任务为 PENDING 失败", "task_id", t.ID, "error", res.Error)
				continue
			}
			if res.RowsAffected > 0 {
				if err := queue.Enqueue(ctx, rdb, t.ID); err != nil {
					slog.Warn("僵尸任务重新入队失败，等待 XAutoClaim 兜底", "task_id", t.ID, "error", err)
				}
				reaped += int(res.RowsAffected)
			}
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
			slog.Warn("标记僵尸任务失败", "task_id", t.ID, "error", res.Error)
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
					slog.Warn("扫描僵尸任务失败", "error", err)
				} else if n > 0 {
					slog.Info("已回收僵尸任务", "count", n)
				}
			}
		}
	}()
}
